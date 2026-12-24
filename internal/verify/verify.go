// Package verify runs the full proof for one backup: find it, restore it
// into a throwaway database, assert it carries real data, then throw the
// sandbox away.
package verify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lazarus/internal/azurefetch"
	"lazarus/internal/backup"
	"lazarus/internal/check"
	"lazarus/internal/config"
	"lazarus/internal/decrypt"
	"lazarus/internal/fetch"
	"lazarus/internal/gcsfetch"
	"lazarus/internal/owned"
	"lazarus/internal/redischeck"
	"lazarus/internal/restore"
	"lazarus/internal/s3fetch"
	"lazarus/internal/sandbox"
	"lazarus/internal/schema"
	"lazarus/internal/sqlitecheck"
	"lazarus/internal/state"
)

// Stage names the step a target reached, so a failure says where it broke.
type Stage string

const (
	StagePreHook   Stage = "pre_hook"
	StageFetch     Stage = "fetch"
	StageLocate    Stage = "locate"
	StageAge       Stage = "age"
	StageSizeDrift Stage = "size_drift"
	StageSandbox   Stage = "sandbox"
	StageRestore   Stage = "restore"
	StageRTO       Stage = "rto"
	StageSchema    Stage = "schema"
	StageChecks    Stage = "checks"
	StageChaos     Stage = "chaos"
	StagePostHook  Stage = "post_hook"
	StageDone      Stage = "done"
)

// Result is the verdict for one target.
type Result struct {
	Target          string
	Tags            []string
	Passed          bool
	Stage           Stage
	Err             error
	Backup          *backup.File
	Checks          []check.Result
	Duration        time.Duration
	RestoreDuration time.Duration

	// SLARTO is the target's configured recovery-time objective, carried on
	// the result so downstream reports can judge SLA compliance without the
	// original config. Zero means no SLA was configured.
	SLARTO time.Duration

	// LogsTail contains the trailing logs from the container if failure occurred.
	LogsTail string

	// DebugHint is a ready-to-run command for connecting to this target's
	// sandbox (or SQLite temp file) after a failure, set only when
	// keepOnFailure asked for it to be kept instead of torn down. Empty
	// otherwise.
	DebugHint string

	// Fallback drill results
	FallbackUsed    bool
	FallbackBackup  *backup.File
	FallbackRPO     time.Duration
	FallbackMessage string

	// Schema drift analysis
	SchemaDrift *schema.DriftReport

	// Chaos testing result
	ChaosInjected bool
	ChaosPassed   bool
	ChaosMessage  string

	// Sandbox resource usage profiling
	PeakMemoryBytes    int64
	DiskFootprintBytes int64

	// Incremental/Differential backup replay chain
	IncrementalPatchesApplied []string
	// IncrementalPatchesSkipped are matches older than the base backup, whose
	// changes the base already contains.
	IncrementalPatchesSkipped []string

	// Warnings are weaknesses of the drill itself that a pass would hide.
	Warnings []string

	// VerifiedAt is set by `lazarus export`, whose results come from an
	// earlier run. Zero means the result is from this run.
	VerifiedAt time.Time

	// Incident remediation playbook execution result
	Remediation *RemediationResult

	// RPO data lag evaluation
	HasRPOCheck bool
	MaxRPOLag   time.Duration
	RPOViolated bool
}

// RemediationResult captures the execution details and outcome of an incident remediation playbook.
type RemediationResult struct {
	Triggered bool          `json:"triggered"`
	Command   string        `json:"command"`
	Success   bool          `json:"success"`
	Output    string        `json:"output,omitempty"`
	Error     string        `json:"error,omitempty"`
	Duration  time.Duration `json:"duration"`
}

// ProgressCallback is invoked as a target transitions between drill stages.
type ProgressCallback func(target string, stage Stage, detail string, done bool, passed bool)

// Run verifies a single target end to end.
func Run(ctx context.Context, target config.Target, baseline int64, hasBaseline bool, keepOnFailure bool, gpgPassphrase string) Result {
	return RunWithProgress(ctx, target, baseline, hasBaseline, keepOnFailure, gpgPassphrase, nil)
}

// RunWithProgress verifies a single target with live stage progress reporting.
func RunWithProgress(ctx context.Context, target config.Target, baseline int64, hasBaseline bool, keepOnFailure bool, gpgPassphrase string, onProgress ProgressCallback) Result {
	return runWithSchemaBaseline(ctx, target, baseline, hasBaseline, nil, keepOnFailure, gpgPassphrase, onProgress)
}

func runWithSchemaBaseline(ctx context.Context, target config.Target, baseline int64, hasBaseline bool, schemaBaseline map[string]int64, keepOnFailure bool, gpgPassphrase string, onProgress ProgressCallback) (result Result) {
	started := time.Now()
	result = Result{Target: target.Name, Tags: target.Tags, Stage: StagePreHook, SLARTO: target.SLARTO}
	var primaryBackupPath string

	reportStage := func(s Stage) {
		result.Stage = s
		if onProgress != nil {
			onProgress(target.Name, s, "", false, false)
		}
	}
	reportStage(StagePreHook)

	// CleanupBackup is registered BEFORE the post-hook/remediation defer so
	// Go's LIFO defer order runs it LAST: post_drill_command still sees the
	// backup file, and a fallback recovery never deletes the only good older backup.
	if target.CleanupBackup {
		defer func() {
			if !result.Passed || result.Err != nil || result.FallbackUsed {
				return
			}
			if primaryBackupPath != "" {
				_ = os.Remove(primaryBackupPath)
			} else if result.Backup != nil && result.Backup.Path != "" {
				_ = os.Remove(result.Backup.Path)
			} else if target.Path != "" {
				_ = os.Remove(target.Path)
			}
		}()
	}

	defer func() {
		// Run post_drill_command if configured (skip if caller cancelled ctx).
		if target.PostDrillCommand != "" && ctx.Err() == nil {
			hookErr := runHook(ctx, target.PostDrillCommand, target.HooksTimeout, map[string]string{
				"LAZARUS_TARGET":               target.Name,
				"LAZARUS_ENGINE":               string(target.Engine),
				"LAZARUS_STATUS":               hookStatus(result.Passed),
				"LAZARUS_STAGE":                string(result.Stage),
				"LAZARUS_ERROR":                errString(result.Err),
				"LAZARUS_DURATION_MS":          fmt.Sprintf("%d", time.Since(started).Milliseconds()),
				"LAZARUS_RESTORE_DURATION_MS":  fmt.Sprintf("%d", result.RestoreDuration.Milliseconds()),
				"LAZARUS_BACKUP_PATH":          backupPath(result.Backup),
				"LAZARUS_FALLBACK_USED":        fmt.Sprintf("%t", result.FallbackUsed),
				"LAZARUS_FALLBACK_RPO_SECONDS": fmt.Sprintf("%.0f", result.FallbackRPO.Seconds()),
			})
			if hookErr != nil {
				if result.Err == nil {
					result.Passed = false
					result.Stage = StagePostHook
					result.Err = fmt.Errorf("post_drill_command failed: %w", hookErr)
				}
			}
		}

		// Trigger automated incident remediation playbook if configured and criteria met.
		// Never trigger incident remediation just because the operator sent SIGINT/SIGTERM.
		if target.Remediation != nil && target.Remediation.Command != "" && ctx.Err() == nil {
			shouldTrigger := false
			triggerOn := target.Remediation.TriggerOn
			if triggerOn == "" || triggerOn == "failure" {
				shouldTrigger = !result.Passed || result.Err != nil
			} else if triggerOn == "critical_drift" {
				shouldTrigger = result.Stage == StageSizeDrift || (result.SchemaDrift != nil && result.SchemaDrift.HasCriticalDrift)
			}
			if shouldTrigger {
				remRes := runRemediation(ctx, target.Remediation.Command, target.Remediation.Timeout, map[string]string{
					"LAZARUS_TARGET":              target.Name,
					"LAZARUS_ENGINE":              string(target.Engine),
					"LAZARUS_STATUS":              hookStatus(result.Passed),
					"LAZARUS_STAGE":               string(result.Stage),
					"LAZARUS_ERROR":               errString(result.Err),
					"LAZARUS_BACKUP_PATH":         backupPath(result.Backup),
					"LAZARUS_REMEDIATION_TRIGGER": triggerOn,
				})
				result.Remediation = &remRes
			}
		}

		result.Duration = time.Since(started)
		if onProgress != nil {
			onProgress(target.Name, result.Stage, "", true, result.Passed)
		}
	}()

	// 1. Pre-drill hook
	if target.PreDrillCommand != "" {
		reportStage(StagePreHook)
		if err := runHook(ctx, target.PreDrillCommand, target.HooksTimeout, map[string]string{
			"LAZARUS_TARGET": target.Name,
			"LAZARUS_ENGINE": string(target.Engine),
			"LAZARUS_STAGE":  string(StagePreHook),
		}); err != nil {
			result.Err = fmt.Errorf("pre_drill_command failed: %w", err)
			return
		}
	}

	// 2. Fetch
	reportStage(StageFetch)
	if target.FetchCommand != "" {
		if err := fetch.Run(ctx, target.FetchCommand, target.FetchTimeout); err != nil {
			result.Err = err
			return
		}
	}

	if target.S3 != nil {
		fetchCtx, cancel := withOptionalTimeout(ctx, target.FetchTimeout)
		defer cancel()
		downloader := s3fetch.New()
		if isTerminal(os.Stderr) {
			downloader.ProgressWriter = os.Stderr
		}
		if err := downloader.Download(fetchCtx, target.S3, target.Path); err != nil {
			result.Err = fmt.Errorf("s3 download: %w", err)
			return
		}
	}

	if target.GCS != nil {
		fetchCtx, cancel := withOptionalTimeout(ctx, target.FetchTimeout)
		defer cancel()
		downloader := gcsfetch.New()
		if target.GCS.Endpoint != "" {
			downloader.WithBaseURL(target.GCS.Endpoint)
		}
		if isTerminal(os.Stderr) {
			downloader.ProgressWriter = os.Stderr
		}
		if err := downloader.Download(fetchCtx, target.GCS, target.Path); err != nil {
			result.Err = fmt.Errorf("gcs download: %w", err)
			return
		}
	}

	if target.Azure != nil {
		fetchCtx, cancel := withOptionalTimeout(ctx, target.FetchTimeout)
		defer cancel()
		downloader := azurefetch.New()
		if target.Azure.Endpoint != "" {
			downloader.WithBaseURL(target.Azure.Endpoint)
		}
		if isTerminal(os.Stderr) {
			downloader.ProgressWriter = os.Stderr
		}
		if err := downloader.Download(fetchCtx, target.Azure, target.Path); err != nil {
			result.Err = fmt.Errorf("azure download: %w", err)
			return
		}
	}

	if len(target.Checks) == 0 && !target.AutoSchemaCheck {
		result.Warnings = append(result.Warnings, "no checks configured: this only proves the backup restores and isn't empty, not that its data is complete")
	}

	// 3. Locate
	reportStage(StageLocate)
	allFiles, err := backup.LocateAll(target.Path)
	if err != nil {
		result.Err = err
		return
	}
	file := allFiles[0]
	primaryBackupPath = file.Path
	result.Backup = file

	targetWarnings := slices.Clone(result.Warnings) // each attempt adds its own
	var primaryErr error
	var primaryStage Stage

	// Only retain the failed primary container when fallback won't immediately
	// run and supersede it (avoiding orphaned containers when fallback succeeds).
	primaryKeep := keepOnFailure && (!target.FallbackOnFailure || len(allFiles) <= 1)

	// Check if chaos testing is enabled for primary backup
	if target.Chaos.Enabled {
		corruptPath, cleanupChaos, cErr := createCorruptedBackupCopy(file.Path, target.Chaos.CorruptBytes, corruptMiddle(target.Engine, file))
		if cErr != nil {
			result.Stage = StageLocate
			result.Err = fmt.Errorf("chaos drill setup failed: could not create corrupted copy: %w", cErr)
			result.ChaosPassed = false
			result.ChaosMessage = result.Err.Error()
			return
		}
		defer cleanupChaos()
		result.ChaosInjected = true
		chaosCopy := *file
		chaosCopy.Path = corruptPath
		primaryErr, primaryStage = executeSingleDrill(ctx, target, &chaosCopy, baseline, hasBaseline, schemaBaseline, primaryKeep, gpgPassphrase, &result, onProgress)
		if primaryErr == nil {
			// The drill's whole question is whether corruption gets caught.
			result.ChaosPassed = false
			result.ChaosMessage = fmt.Sprintf("Chaos drill failed: corrupted copy of %s passed restore and every check, so real corruption would go unnoticed", filepath.Base(file.Path))
			result.Stage = StageChaos
			result.Err = errors.New(result.ChaosMessage)
			return
		}
	} else {
		// Run drill against primary (newest) backup normally
		primaryErr, primaryStage = executeSingleDrill(ctx, target, file, baseline, hasBaseline, schemaBaseline, primaryKeep, gpgPassphrase, &result, onProgress)
	}

	if primaryErr == nil {
		result.Stage = StageDone
		result.Passed = true
		return
	}

	// Primary drill failed. Do not enter fallback loop on cancellation.
	if ctx.Err() != nil || !target.FallbackOnFailure || len(allFiles) <= 1 {
		result.Stage = primaryStage
		result.Err = primaryErr
		if target.Chaos.Enabled && result.ChaosInjected {
			result.ChaosPassed = false
			result.ChaosMessage = "Chaos drill failed: primary corrupted backup failed, but fallback is disabled or no older backups exist"
		}
		return
	}

	// Attempt fallback drills on older backups
	maxDepth := target.MaxFallbackDepth
	if maxDepth <= 0 {
		maxDepth = 3
	}

	var fallbackFound bool
	lastIdx := min(len(allFiles)-1, maxDepth)
	for i := 1; i <= lastIdx; i++ {
		if ctx.Err() != nil {
			break
		}
		fallbackFile := allFiles[i]
		fbResult := Result{Target: target.Name, Tags: target.Tags, SLARTO: target.SLARTO, Backup: fallbackFile, Warnings: slices.Clone(targetWarnings)}
		fbKeep := keepOnFailure && i == lastIdx
		fbErr, _ := executeSingleDrill(ctx, target, fallbackFile, baseline, hasBaseline, schemaBaseline, fbKeep, gpgPassphrase, &fbResult, onProgress)
		if fbErr == nil {
			// Fallback succeeded!
			fallbackFound = true
			result.Passed = true
			result.Stage = StageDone
			result.Err = nil
			result.LogsTail = ""
			result.DebugHint = ""
			result.Backup = fallbackFile
			result.RestoreDuration = fbResult.RestoreDuration
			result.Checks = fbResult.Checks
			result.SchemaDrift = fbResult.SchemaDrift
			result.Warnings = fbResult.Warnings
			result.PeakMemoryBytes = fbResult.PeakMemoryBytes
			result.DiskFootprintBytes = fbResult.DiskFootprintBytes
			result.IncrementalPatchesApplied = fbResult.IncrementalPatchesApplied
			result.IncrementalPatchesSkipped = fbResult.IncrementalPatchesSkipped
			// The primary attempt may have set these before failing; the
			// verdict now belongs to the fallback backup.
			result.HasRPOCheck = fbResult.HasRPOCheck
			result.MaxRPOLag = fbResult.MaxRPOLag
			result.RPOViolated = fbResult.RPOViolated
			result.FallbackUsed = true
			result.FallbackBackup = fallbackFile
			result.FallbackRPO = file.ModTime.Sub(fallbackFile.ModTime)
			result.FallbackMessage = fmt.Sprintf("Primary backup %s failed (%v); successfully fell back to %s (RPO: %s)",
				filepath.Base(file.Path), primaryErr, filepath.Base(fallbackFile.Path), result.FallbackRPO.Round(time.Second))
			if target.Chaos.Enabled && result.ChaosInjected {
				result.ChaosPassed = true
				result.ChaosMessage = fmt.Sprintf("Chaos drill passed: simulated corruption on %s was resisted; fallback safely restored database from %s (RPO: %s)",
					filepath.Base(file.Path), filepath.Base(fallbackFile.Path), result.FallbackRPO.Round(time.Second))
			}
			break
		}
		if fbKeep && fbResult.DebugHint != "" {
			result.DebugHint = fbResult.DebugHint
			result.LogsTail = fbResult.LogsTail
		}
	}

	if !fallbackFound {
		result.Stage = primaryStage
		result.Err = fmt.Errorf("%w (fallback drill tried %d older backup(s), all failed)", primaryErr, lastIdx)
		if target.Chaos.Enabled && result.ChaosInjected {
			result.ChaosPassed = false
			result.ChaosMessage = fmt.Sprintf("Chaos drill failed: simulated corruption on %s caused failure, and fallback drills on %d older backup(s) all failed",
				filepath.Base(file.Path), lastIdx)
		}
	}
	return
}

func withOptionalTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, func() {}
}

func executeSingleDrill(
	ctx context.Context,
	target config.Target,
	file *backup.File,
	baseline int64,
	hasBaseline bool,
	schemaBaseline map[string]int64,
	keepOnFailure bool,
	gpgPassphrase string,
	result *Result,
	onProgress ProgressCallback,
) (drillErr error, drillStage Stage) {
	// Age check
	if target.MaxAge > 0 {
		if age := file.Age(time.Now()); age > target.MaxAge {
			return fmt.Errorf("backup is %s old, older than the %s limit", age.Round(time.Minute), target.MaxAge), StageAge
		}
	}

	// Size drift check
	if target.SizeDrift != nil && hasBaseline {
		if exceedsSizeDrift(file.Size, baseline, target.SizeDrift.MaxDecreasePct) {
			return sizeDriftError(file.Size, baseline, target.SizeDrift.MaxDecreasePct), StageSizeDrift
		}
	}

	var runChecks func(context.Context) []check.Result
	var inspectSchema func(context.Context) ([]schema.TableInfo, error)

	sbOpts := sandbox.Options{
		MemoryLimit:    target.MemoryLimit,
		CPUs:           target.CPUs,
		Network:        target.Network,
		ReadOnlyRootfs: target.ReadOnlyRootfs,
		ReadyTimeout:   target.ReadyTimeout,
	}

	if target.Engine == config.EngineSQLite {
		if onProgress != nil {
			onProgress(target.Name, StageRestore, "", false, false)
		}
		restoreStarted := time.Now()
		path, cleanup, err := sqlitecheck.PrepareWithOptions(ctx, file, gpgPassphrase, target.AgeIdentity)
		if err != nil {
			return err, StageRestore
		}
		defer func() {
			if keepOnFailure && (drillErr != nil || result.Err != nil) {
				result.DebugHint = fmt.Sprintf("sqlite3 %s", filepath.Join(owned.Keep(filepath.Dir(path)), filepath.Base(path)))
				return
			}
			cleanup()
		}()

		if err := sqlitecheck.IntegrityCheck(ctx, path); err != nil {
			return err, StageRestore
		}
		if out, err := sqlitecheck.QueryReadOnly(ctx, path, "SELECT count(*) FROM sqlite_master WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%'"); err != nil {
			return fmt.Errorf("inspect restored data: %w", err), StageRestore
		} else if strings.TrimSpace(out) == "0" {
			return restore.ErrEmpty, StageRestore
		}

		if err := applyIncrementalPatches(ctx, target, file, nil, path, gpgPassphrase, result); err != nil {
			return err, StageRestore
		}

		result.RestoreDuration = time.Since(restoreStarted)
		if fi, err := os.Stat(path); err == nil {
			result.DiskFootprintBytes = fi.Size()
		}

		runChecks = func(ctx context.Context) []check.Result {
			return sqlitecheck.RunChecks(ctx, path, target.Checks)
		}
		inspectSchema = func(ctx context.Context) ([]schema.TableInfo, error) {
			return schema.Inspect(ctx, target.Engine, func(ctx context.Context, query string) (string, error) {
				return sqlitecheck.QueryReadOnly(ctx, path, query)
			})
		}
	} else if target.Engine == config.EngineRedis && file.Format == backup.FormatRedisRDB {
		if onProgress != nil {
			onProgress(target.Name, StageSandbox, "", false, false)
		}
		restoreStarted := time.Now()
		rdbDir, cleanupRDB, err := redischeck.PrepareWithOptions(ctx, file, gpgPassphrase, target.AgeIdentity)
		if err != nil {
			return err, StageRestore
		}
		// Redis holds the dataset in memory once loaded, so the plaintext copy
		// goes away even when the container is kept for debugging.
		defer cleanupRDB()

		sbOpts.DataDir = rdbDir
		sb, err := sandbox.StartWithOptions(ctx, target.Engine, target.Image, sbOpts)
		if err != nil {
			// Redis loads the RDB on startup, so exiting there means the backup
			// itself was rejected.
			var exited *sandbox.ExitedError
			if errors.As(err, &exited) {
				result.LogsTail = exited.Logs
				return fmt.Errorf("redis could not load the RDB backup: %w", err), StageRestore
			}
			return err, StageSandbox
		}
		defer func() {
			if (drillErr != nil || result.Err != nil) && sb != nil {
				logsCtx, logsCancel := context.WithTimeout(context.Background(), 10*time.Second)
				result.LogsTail = sb.LogsTail(logsCtx, 50)
				logsCancel()
			}
			if keepOnFailure && (drillErr != nil || result.Err != nil) {
				result.DebugHint = debugHint(sb)
				return
			}
			sb.Stop()
		}()

		if _, err := selectDatabase(ctx, sb, target, &restoreStarted); err != nil {
			return err, StageRestore
		}

		if err := applyIncrementalPatches(ctx, target, file, sb, "", gpgPassphrase, result); err != nil {
			return err, StageRestore
		}

		result.RestoreDuration = time.Since(restoreStarted)
		if fp, err := sb.Footprint(ctx); err == nil {
			result.PeakMemoryBytes = fp.PeakMemoryBytes
			result.DiskFootprintBytes = fp.DiskFootprintBytes
		}

		runChecks = func(ctx context.Context) []check.Result {
			return check.RunAll(ctx, sb, target.Engine, target.Checks)
		}
		inspectSchema = func(ctx context.Context) ([]schema.TableInfo, error) {
			return nil, nil // Redis has no relational table schema
		}
	} else {
		if onProgress != nil {
			onProgress(target.Name, StageSandbox, "", false, false)
		}
		sb, err := sandbox.StartWithOptions(ctx, target.Engine, target.Image, sbOpts)
		if err != nil {
			return err, StageSandbox
		}
		defer func() {
			if (drillErr != nil || result.Err != nil) && sb != nil {
				logsCtx, logsCancel := context.WithTimeout(context.Background(), 10*time.Second)
				result.LogsTail = sb.LogsTail(logsCtx, 50)
				logsCancel()
			}
			if keepOnFailure && (drillErr != nil || result.Err != nil) {
				result.DebugHint = debugHint(sb)
				return
			}
			sb.Stop()
		}()

		if onProgress != nil {
			onProgress(target.Name, StageRestore, "", false, false)
		}
		restoreStarted := time.Now()
		restoreOpts := restore.Options{
			GPGPassphrase: gpgPassphrase,
			AgeIdentity:   target.AgeIdentity,
		}
		if _, err := restore.RunWithOptions(ctx, sb, target.Engine, file, restoreOpts); err != nil {
			return err, StageRestore
		}
		dbHint, err := selectDatabase(ctx, sb, target, &restoreStarted)
		if err != nil {
			return err, StageRestore
		}
		if dbHint != "" {
			if target.AutoSchemaCheck {
				// It would inspect the sandbox's own, empty database and pass.
				return fmt.Errorf("auto_schema_check needs one database: %s", dbHint), StageSchema
			}
			result.Warnings = append(result.Warnings, dbHint)
		}

		if err := applyIncrementalPatches(ctx, target, file, sb, "", gpgPassphrase, result); err != nil {
			return err, StageRestore
		}

		result.RestoreDuration = time.Since(restoreStarted)
		if fp, err := sb.Footprint(ctx); err == nil {
			result.PeakMemoryBytes = fp.PeakMemoryBytes
			result.DiskFootprintBytes = fp.DiskFootprintBytes
		}
		runChecks = func(ctx context.Context) []check.Result {
			results := check.RunAll(ctx, sb, target.Engine, target.Checks)
			for i := range results {
				if results[i].Err != nil && dbHint != "" {
					results[i].Reason += " (" + dbHint + ")"
				}
			}
			return results
		}
		inspectSchema = func(ctx context.Context) ([]schema.TableInfo, error) {
			return schema.Inspect(ctx, target.Engine, func(ctx context.Context, q string) (string, error) {
				return check.Query(ctx, sb, target.Engine, q)
			})
		}
	}

	if exceedsRTO(result.RestoreDuration, target.MaxRestoreDuration) {
		return rtoError(result.RestoreDuration, target.MaxRestoreDuration), StageRTO
	}

	// Schema drift inspection
	if target.AutoSchemaCheck && inspectSchema != nil {
		if onProgress != nil {
			onProgress(target.Name, StageSchema, "", false, false)
		}
		tables, err := inspectSchema(ctx)
		if err != nil {
			return fmt.Errorf("schema inspection failed: %w", err), StageSchema
		}
		var drift schema.DriftReport
		if len(target.SchemaBaseline) > 0 {
			drift = schema.CompareWithNames(tables, target.SchemaBaseline)
		} else if len(schemaBaseline) > 0 {
			prev := make([]schema.TableInfo, 0, len(schemaBaseline))
			for name, count := range schemaBaseline {
				prev = append(prev, schema.TableInfo{Name: name, RowCount: count})
			}
			drift = schema.Compare(tables, prev)
		} else {
			drift = schema.Compare(tables, nil)
		}
		result.SchemaDrift = &drift
		if drift.HasCriticalDrift {
			var parts []string
			if len(drift.MissingTables) > 0 {
				parts = append(parts, fmt.Sprintf("missing tables %v", drift.MissingTables))
			}
			if len(drift.EmptyTables) > 0 {
				parts = append(parts, fmt.Sprintf("empty tables %v", drift.EmptyTables))
			}
			return fmt.Errorf("schema validation failed: %s", strings.Join(parts, "; ")), StageSchema
		}
	}

	// Checks: evaluate all checks first so RPO metrics are always aggregated
	// even if an earlier non-RPO check fails.
	if onProgress != nil {
		onProgress(target.Name, StageChecks, "", false, false)
	}
	result.Checks = runChecks(ctx)
	var firstFail error
	for _, c := range result.Checks {
		if c.IsRPOCheck {
			result.HasRPOCheck = true
			if c.RPOLag > result.MaxRPOLag {
				result.MaxRPOLag = c.RPOLag
			}
			if !c.Passed {
				result.RPOViolated = true
			}
		}
		if !c.Passed && firstFail == nil {
			firstFail = fmt.Errorf("check %q failed: %s", c.Name, c.Reason)
		}
	}
	if firstFail != nil {
		return firstFail, StageChecks
	}

	return nil, StageDone
}

var sensitiveEnvVars = map[string]bool{
	"LAZARUS_GPG_PASSPHRASE": true,
	"LAZARUS_AGE_IDENTITY":   true,
	"LAZARUS_AGE_KEY_FILE":   true,
	"LAZARUS_API_KEY":        true,
	"LAZARUS_SMTP_PASSWORD":  true,
	"AWS_SECRET_ACCESS_KEY":  true,
	"AWS_SESSION_TOKEN":      true,
	"AZURE_STORAGE_KEY":      true,
}

func sanitizedHookEnv(extra map[string]string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			if sensitiveEnvVars[kv[:idx]] {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, fmt.Sprintf("%s=%s", k, v))
	}
	return out
}

func runHook(ctx context.Context, cmdStr string, timeout time.Duration, env map[string]string) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	prepareSubprocess(cmd)
	cmd.Env = sanitizedHookEnv(env)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("command timed out after %s: %s", timeout, string(out))
		}
		return fmt.Errorf("%v: %s", err, string(out))
	}
	return nil
}

func hookStatus(passed bool) string {
	if passed {
		return "PASSED"
	}
	return "FAILED"
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func backupPath(f *backup.File) string {
	if f == nil {
		return ""
	}
	return f.Path
}

// debugHint marks a sandbox as kept and builds a ready-to-paste command for
// connecting to it.
func debugHint(sb *sandbox.Sandbox) string {
	keepCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sb.Keep(keepCtx)
	switch sb.Engine {
	case config.EngineMySQL:
		return fmt.Sprintf("docker exec -it %s mysql --default-character-set=utf8mb4 --user=root --password=%s %s",
			sb.Name, sandbox.Password(), shellQuote("--database="+sb.Database()))
	case config.EngineRedis:
		return fmt.Sprintf("docker exec -it %s redis-cli", sb.Name)
	case config.EngineMongoDB:
		return fmt.Sprintf("docker exec -it %s mongosh --username %s --password=%s --authenticationDatabase admin",
			sb.Name, sandbox.User(), sandbox.Password())
	default: // Postgres
		return fmt.Sprintf("docker exec -it %s psql --username %s --dbname %s",
			sb.Name, sandbox.User(), shellQuote(pgDatabaseArg(sb.Database())))
	}
}

// pgDatabaseArg keeps the common case readable: only unusual names need
// sandbox.PostgresConn's quoting.
func pgDatabaseArg(name string) string {
	if strings.ContainsAny(name, "=:/") {
		return sandbox.PostgresConn(name)
	}
	return name
}

// shellQuote leaves plain words alone so hints stay readable.
func shellQuote(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-=./:", r)
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// exceedsRTO reports whether a restore blew through its configured time budget.
func exceedsRTO(actual, limit time.Duration) bool {
	return limit > 0 && actual > limit
}

func rtoError(actual, limit time.Duration) error {
	return fmt.Errorf("restore took %s, longer than the %s RTO limit",
		actual.Round(time.Millisecond), limit)
}

// exceedsSizeDrift reports whether current is a suspicious shrink from baseline.
func exceedsSizeDrift(current, baseline int64, maxDecreasePct float64) bool {
	if baseline <= 0 || current >= baseline {
		return false
	}
	decreasePct := float64(baseline-current) / float64(baseline) * 100
	return decreasePct > maxDecreasePct
}

func sizeDriftError(current, baseline int64, maxDecreasePct float64) error {
	decreasePct := float64(baseline-current) / float64(baseline) * 100
	return fmt.Errorf("backup shrank %.0f%% since the last verified run (%s -> %s), exceeding the %.0f%% limit",
		decreasePct, backup.HumanSize(baseline), backup.HumanSize(current), maxDecreasePct)
}

// RunAll verifies every target, continuing past failures.
func RunAll(ctx context.Context, targets []config.Target, st *state.State, parallelism int, keepOnFailure bool, gpgPassphrase string) []Result {
	return RunAllWithProgress(ctx, targets, st, parallelism, keepOnFailure, gpgPassphrase, nil)
}

var orphanReapRunning atomic.Bool

// RunAllWithProgress verifies every target while reporting stage transitions to onProgress.
func RunAllWithProgress(ctx context.Context, targets []config.Target, st *state.State, parallelism int, keepOnFailure bool, gpgPassphrase string, onProgress ProgressCallback) []Result {
	// Proactively sweep leftover orphan sandboxes in the background, guarded so
	// daemon/worker loops never pile up concurrent docker ps calls.
	if orphanReapRunning.CompareAndSwap(false, true) {
		go func() {
			defer orphanReapRunning.Store(false)
			reapCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = sandbox.ReapOrphans(reapCtx, 2*time.Hour)
		}()
	}

	if parallelism <= 0 {
		parallelism = 1
	}

	results := make([]Result, len(targets))
	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup

	for i, target := range targets {
		select {
		case <-ctx.Done():
			results[i] = Result{Target: target.Name, Tags: target.Tags, Stage: StagePreHook, Err: ctx.Err(), SLARTO: target.SLARTO}
			continue
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(i int, target config.Target) {
			defer wg.Done()
			defer func() { <-sem }()

			var baseline int64
			var hasBaseline bool
			var schemaBaseline map[string]int64
			if st != nil {
				if ts, ok := st.Get(target.Name); ok {
					baseline, hasBaseline = ts.LastSizeBytes, ts.LastSizeBytes > 0
					schemaBaseline = ts.SchemaRowCounts
				}
			}

			result := runWithSchemaBaseline(ctx, target, baseline, hasBaseline, schemaBaseline, keepOnFailure, gpgPassphrase, onProgress)
			results[i] = result

			// A fallback pass verified an older backup; recording its size
			// would lower the drift baseline below the real newest backup.
			if st != nil && result.Passed && result.Backup != nil && !result.FallbackUsed {
				nextState := state.TargetState{
					LastSizeBytes: result.Backup.Size,
					UpdatedAt:     time.Now(),
				}
				if result.SchemaDrift != nil && len(result.SchemaDrift.Tables) > 0 {
					counts := make(map[string]int64, len(result.SchemaDrift.Tables))
					for _, tbl := range result.SchemaDrift.Tables {
						counts[tbl.Name] = tbl.RowCount
					}
					nextState.SchemaRowCounts = counts
				} else if len(schemaBaseline) > 0 {
					nextState.SchemaRowCounts = schemaBaseline
				}
				st.Set(target.Name, nextState)
			}
			// A failure caused by interrupting the run says nothing about the
			// backup.
			if st != nil && (result.Passed || ctx.Err() == nil) {
				st.SetLastRun(target.Name, runRecord(result))
			}
		}(i, target)
	}

	wg.Wait()
	return results
}

func runRecord(r Result) state.RunRecord {
	rec := state.RunRecord{
		At:         time.Now(),
		Passed:     r.Passed,
		Stage:      string(r.Stage),
		Error:      errString(r.Err),
		DurationMs: r.Duration.Milliseconds(),
		Warnings:   r.Warnings,
		RestoreMs:  r.RestoreDuration.Milliseconds(),
	}
	if r.Backup != nil {
		rec.BackupPath, rec.BackupSize, rec.BackupModTime = r.Backup.Path, r.Backup.Size, r.Backup.ModTime
	}
	if r.FallbackUsed && !r.ChaosInjected { // chaos falls back by design
		rec.FallbackMessage = r.FallbackMessage
	}
	return rec
}

// corruptMiddle reports whether chaos should damage the middle of file rather
// than its header: an uncompressed SQL dump opens with comments, where flipped
// bytes change nothing.
func corruptMiddle(engine config.Engine, file *backup.File) bool {
	return engine != config.EngineSQLite && file.Format == backup.FormatPlainSQL && !file.Compressed && !file.Encrypted
}

// createCorruptedBackupCopy creates a disposable temporary copy of srcPath in
// its own temp directory (never inside the production backup directory where a
// glob/rsync could pick it up) with deliberate byte flips for chaos testing.
func createCorruptedBackupCopy(srcPath string, corruptBytes int, middle bool) (path string, cleanup func(), err error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", nil, err
	}
	defer src.Close()

	tmpDir, err := owned.MkdirTemp("chaos")
	if err != nil {
		return "", nil, err
	}
	cleanupDir := func() { _ = os.RemoveAll(tmpDir) }

	// Preserve base filename inside the private temp dir so .age/.gz extension
	// detection still matches the original backup without polluting srcPath's dir.
	tmpPath := filepath.Join(tmpDir, filepath.Base(srcPath))
	tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		cleanupDir()
		return "", nil, err
	}
	defer func() {
		if cerr := tmpFile.Close(); err == nil && cerr != nil {
			err = cerr
		}
		if err != nil {
			cleanupDir()
			path = ""
			cleanup = nil
		}
	}()

	size, err := io.Copy(tmpFile, src)
	if err != nil {
		return "", nil, err
	}
	if size == 0 {
		return "", nil, fmt.Errorf("backup file is empty")
	}

	if corruptBytes <= 0 {
		corruptBytes = 64
	}
	var offset int64
	if size > 32 {
		offset = 16
	}
	n := min(int64(corruptBytes), size-offset)
	if middle {
		offset = max(offset, (size-n)/2)
		n = min(n, size-offset)
	}
	window := make([]byte, n)
	if _, err := tmpFile.ReadAt(window, offset); err != nil {
		return "", nil, err
	}
	for i := range window {
		window[i] ^= 0xFF
	}
	if _, err := tmpFile.WriteAt(window, offset); err != nil {
		return "", nil, err
	}
	return tmpPath, cleanupDir, nil
}

func isTerminal(f *os.File) bool {
	stat, err := f.Stat()
	if err != nil {
		return false
	}
	return (stat.Mode() & os.ModeCharDevice) != 0
}

// selectDatabase wraps restore.SelectDatabase, moving started forward so the
// inspection doesn't count towards the restore time.
func selectDatabase(ctx context.Context, sb *sandbox.Sandbox, target config.Target, started *time.Time) (string, error) {
	began := time.Now()
	defer func() { *started = started.Add(time.Since(began)) }()
	return restore.SelectDatabase(ctx, sb, target.Engine, target.Database)
}

func applyIncrementalPatches(
	ctx context.Context,
	target config.Target,
	base *backup.File,
	sb *sandbox.Sandbox,
	sqlitePath string,
	gpgPassphrase string,
	result *Result,
) error {
	if len(target.IncrementalPatches) == 0 {
		return nil
	}

	seen := make(map[string]bool)
	var patchFiles []*backup.File

	for _, pattern := range target.IncrementalPatches {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return fmt.Errorf("invalid incremental patch pattern %q: %w", pattern, err)
		}
		for _, m := range matches {
			if seen[m] {
				continue
			}
			seen[m] = true
			f, err := backup.Identify(m)
			if err != nil {
				return fmt.Errorf("identify incremental patch %q: %w", m, err)
			}
			patchFiles = append(patchFiles, f)
		}
	}

	// Oldest first; equal timestamps fall back to the name so the order (and
	// with it the restored data) is the same on every run.
	sort.Slice(patchFiles, func(i, j int) bool {
		a, b := patchFiles[i], patchFiles[j]
		if !a.ModTime.Equal(b.ModTime) {
			return a.ModTime.Before(b.ModTime)
		}
		return a.Path < b.Path
	})
	// The base already contains anything older than itself. A fetched
	// base is exempt: its time is that of the upload or download, so a patch
	// taken after the backup but before the upload would be dropped.
	if target.FetchCommand == "" && target.S3 == nil && target.GCS == nil && target.Azure == nil {
		first := 0
		for first < len(patchFiles) && patchFiles[first].ModTime.Before(base.ModTime) {
			result.IncrementalPatchesSkipped = append(result.IncrementalPatchesSkipped, filepath.Base(patchFiles[first].Path))
			first++
		}
		patchFiles = patchFiles[first:]
	}

	restoreOpts := restore.Options{
		GPGPassphrase: gpgPassphrase,
		AgeIdentity:   target.AgeIdentity,
	}

	for _, patch := range patchFiles {
		patchBase := filepath.Base(patch.Path)
		if target.Engine == config.EngineSQLite {
			if err := applySQLitePatch(ctx, sqlitePath, patch, restoreOpts); err != nil {
				return fmt.Errorf("incremental patch %s failed: %w", patchBase, err)
			}
		} else {
			if _, err := restore.ApplyPatch(ctx, sb, target.Engine, patch, restoreOpts); err != nil {
				return fmt.Errorf("incremental patch %s failed: %w", patchBase, err)
			}
		}
		result.IncrementalPatchesApplied = append(result.IncrementalPatchesApplied, patchBase)
	}
	if target.Engine == config.EngineSQLite {
		return sqlitecheck.DisableWAL(sqlitePath) // a patch may have switched it on
	}

	return nil
}

// applySQLitePatch decrypts and decompresses patch (if needed) and streams its
// SQL into sqlite3 via stdin, avoiding sqlite3's `.read` command which executes
// shell pipelines on paths starting with `|`.
func applySQLitePatch(ctx context.Context, sqlitePath string, patch *backup.File, opts restore.Options) error {
	srcPath := patch.Path
	if patch.Encrypted {
		decryptedPath, cleanup, err := decrypt.DecryptWithOptions(ctx, srcPath, opts.GPGPassphrase, opts.AgeIdentity)
		if err != nil {
			return err
		}
		defer cleanup()
		srcPath = decryptedPath
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open patch %q: %w", srcPath, err)
	}
	defer f.Close()

	decomp, err := patch.OpenDecompressor(f)
	if err != nil {
		return err
	}
	defer decomp.Close()

	args := []string{"-bail", "-batch", "-init", os.DevNull}
	if sqlitecheck.SupportsSafeFlag() {
		args = append(args, "-safe")
	}
	args = append(args, "--", sqlitePath)
	cmd := exec.CommandContext(ctx, "sqlite3", args...)
	cmd.Stdin = decomp
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runRemediation(ctx context.Context, cmdStr string, timeout time.Duration, env map[string]string) RemediationResult {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	res := RemediationResult{
		Triggered: true,
		Command:   cmdStr,
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	prepareSubprocess(cmd)
	cmd.Env = sanitizedHookEnv(env)

	out, err := cmd.CombinedOutput()
	res.Duration = time.Since(started)
	res.Output = strings.TrimSpace(string(out))

	if err != nil {
		res.Success = false
		if ctx.Err() == context.DeadlineExceeded {
			res.Error = fmt.Sprintf("remediation timed out after %s", timeout)
		} else {
			res.Error = err.Error()
		}
	} else {
		res.Success = true
	}

	return res
}
