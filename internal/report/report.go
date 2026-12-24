// Package report turns verification results into something a human reads in
// a terminal, or a machine reads from cron/CI.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"lazarus/internal/backup"
	"lazarus/internal/verify"
)

// Text writes a human-readable summary and reports whether everything passed.
func Text(w io.Writer, results []verify.Result, quiet bool) bool {
	allPassed := true
	printedAny := false

	for _, r := range results {
		if r.Passed {
			if quiet {
				continue
			}
			statusSuffix := ""
			if r.FallbackUsed {
				statusSuffix = fmt.Sprintf(" (FALLBACK RECOVERY - RPO: %s)", r.FallbackRPO.Round(time.Second))
			}
			fmt.Fprintf(w, "PASS  %s (%s)%s\n", r.Target, r.Duration.Round(time.Millisecond), statusSuffix)
		} else {
			allPassed = false
			fmt.Fprintf(w, "FAIL  %s [%s] %v\n", r.Target, r.Stage, r.Err)
		}
		printedAny = true

		if r.FallbackUsed {
			fb := r.FallbackBackup
			if fb == nil {
				fb = r.Backup
			}
			if fb != nil {
				fmt.Fprintf(w, "      fallback: recovered using %s (RPO: %s)\n",
					filepath.Base(fb.Path), r.FallbackRPO.Round(time.Second))
			} else if r.FallbackMessage != "" {
				fmt.Fprintf(w, "      fallback: %s\n", r.FallbackMessage)
			}
		}

		if r.Backup != nil {
			fmt.Fprintf(w, "      backup: %s (%s, %s old)\n",
				r.Backup.Path,
				backup.HumanSize(r.Backup.Size),
				r.Backup.Age(time.Now()).Round(time.Minute),
			)
		}
		if r.RestoreDuration > 0 {
			fmt.Fprintf(w, "      restore took: %s\n", r.RestoreDuration.Round(time.Millisecond))
		}
		if len(r.IncrementalPatchesApplied) > 0 {
			fmt.Fprintf(w, "      incremental patches: applied %d patch(es) %v\n", len(r.IncrementalPatchesApplied), r.IncrementalPatchesApplied)
		}
		if len(r.IncrementalPatchesSkipped) > 0 {
			fmt.Fprintf(w, "      incremental patches: skipped %d older than the base backup %v\n", len(r.IncrementalPatchesSkipped), r.IncrementalPatchesSkipped)
		}
		if r.PeakMemoryBytes > 0 || r.DiskFootprintBytes > 0 {
			ramStr := "-"
			if r.PeakMemoryBytes > 0 {
				ramStr = backup.HumanSize(r.PeakMemoryBytes)
			}
			diskStr := "-"
			if r.DiskFootprintBytes > 0 {
				diskStr = backup.HumanSize(r.DiskFootprintBytes)
			}
			fmt.Fprintf(w, "      sandbox resources: RAM Peak: %s | Disk Footprint: %s\n", ramStr, diskStr)
		}
		if r.Remediation != nil && r.Remediation.Triggered {
			status := "SUCCESS"
			if !r.Remediation.Success {
				status = "FAILED"
			}
			fmt.Fprintf(w, "      remediation playbook: %s (status: %s, duration: %s)\n",
				r.Remediation.Command, status, r.Remediation.Duration.Round(time.Millisecond))
		}
		if r.FallbackUsed && r.FallbackMessage != "" && (r.FallbackBackup != nil || r.Backup != nil) {
			fmt.Fprintf(w, "      fallback detail: %s\n", r.FallbackMessage)
		}
		if r.ChaosInjected {
			if r.ChaosPassed {
				fmt.Fprintf(w, "      chaos drill: PASS (%s)\n", r.ChaosMessage)
			} else {
				fmt.Fprintf(w, "      chaos drill: FAILED (%s)\n", r.ChaosMessage)
			}
		}
		if r.SchemaDrift != nil {
			fmt.Fprintf(w, "      schema: %d tables verified\n", r.SchemaDrift.TotalTables)
			if len(r.SchemaDrift.MissingTables) > 0 {
				fmt.Fprintf(w, "      schema WARNING: missing tables %v\n", r.SchemaDrift.MissingTables)
			}
			if len(r.SchemaDrift.EmptyTables) > 0 {
				fmt.Fprintf(w, "      schema WARNING: empty tables %v\n", r.SchemaDrift.EmptyTables)
			}
		}
		if r.HasRPOCheck {
			rpoStatus := "PASS"
			if r.RPOViolated {
				rpoStatus = "VIOLATED"
			}
			fmt.Fprintf(w, "      data freshness (RPO): lag %s (status: %s)\n", r.MaxRPOLag.Round(time.Second), rpoStatus)
		}
		for _, warning := range r.Warnings {
			fmt.Fprintf(w, "      WARNING: %s\n", warning)
		}
		for _, c := range r.Checks {
			status := "ok"
			detail := c.Summary()
			if !c.Passed {
				status, detail = "FAILED", c.Reason
			}
			fmt.Fprintf(w, "      check %-6s %s (%s)\n", status, c.Name, detail)
		}
		if r.DebugHint != "" {
			fmt.Fprintf(w, "      kept for inspection: %s\n", r.DebugHint)
			fmt.Fprintf(w, "      (remember to clean it up yourself when done: docker rm -f, or delete the temp file)\n")
		}
	}

	passed, failed := tally(results)
	if printedAny {
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "%d passed, %d failed\n", passed, failed)

	return allPassed
}

type jsonResult struct {
	Target                    string                    `json:"target"`
	Passed                    bool                      `json:"passed"`
	Stage                     string                    `json:"stage"`
	Error                     string                    `json:"error,omitempty"`
	BackupPath                string                    `json:"backup_path,omitempty"`
	BackupAge                 string                    `json:"backup_age,omitempty"`
	DurationMs                int64                     `json:"duration_ms"`
	RestoreDurationMs         int64                     `json:"restore_duration_ms,omitempty"`
	Checks                    []jsonCheck               `json:"checks,omitempty"`
	DebugHint                 string                    `json:"debug_hint,omitempty"`
	FallbackUsed              bool                      `json:"fallback_used,omitempty"`
	FallbackBackup            string                    `json:"fallback_backup,omitempty"`
	FallbackRPOSec            float64                   `json:"fallback_rpo_seconds,omitempty"`
	FallbackMessage           string                    `json:"fallback_message,omitempty"`
	ChaosInjected             bool                      `json:"chaos_injected,omitempty"`
	ChaosPassed               bool                      `json:"chaos_passed,omitempty"`
	ChaosMessage              string                    `json:"chaos_message,omitempty"`
	SchemaTotalTables         int                       `json:"schema_total_tables,omitempty"`
	SchemaMissingTables       []string                  `json:"schema_missing_tables,omitempty"`
	SchemaEmptyTables         []string                  `json:"schema_empty_tables,omitempty"`
	PeakMemoryBytes           int64                     `json:"peak_memory_bytes,omitempty"`
	DiskFootprintBytes        int64                     `json:"disk_footprint_bytes,omitempty"`
	IncrementalPatchesApplied []string                  `json:"incremental_patches_applied,omitempty"`
	IncrementalPatchesSkipped []string                  `json:"incremental_patches_skipped,omitempty"`
	Remediation               *verify.RemediationResult `json:"remediation,omitempty"`
	HasRPOCheck               bool                      `json:"has_rpo_check,omitempty"`
	MaxRPOLagSec              float64                   `json:"max_rpo_lag_seconds,omitempty"`
	RPOViolated               bool                      `json:"rpo_violated,omitempty"`
	Warnings                  []string                  `json:"warnings,omitempty"`
}

type jsonCheck struct {
	Name       string  `json:"name"`
	Passed     bool    `json:"passed"`
	Value      int64   `json:"value"`
	Detail     string  `json:"detail,omitempty"` // readable result of a passing check
	Reason     string  `json:"reason,omitempty"`
	IsRPOCheck bool    `json:"is_rpo_check,omitempty"`
	RPOLagSec  float64 `json:"rpo_lag_seconds,omitempty"`
}

// JSON writes machine-readable output and reports whether everything passed.
func JSON(w io.Writer, results []verify.Result) bool {
	out := make([]jsonResult, 0, len(results))
	allPassed := true

	for _, r := range results {
		if !r.Passed {
			allPassed = false
		}

		jr := jsonResult{
			Target:                    r.Target,
			Passed:                    r.Passed,
			Stage:                     string(r.Stage),
			DurationMs:                r.Duration.Milliseconds(),
			RestoreDurationMs:         r.RestoreDuration.Milliseconds(),
			DebugHint:                 r.DebugHint,
			PeakMemoryBytes:           r.PeakMemoryBytes,
			DiskFootprintBytes:        r.DiskFootprintBytes,
			IncrementalPatchesApplied: r.IncrementalPatchesApplied,
			IncrementalPatchesSkipped: r.IncrementalPatchesSkipped,
			Remediation:               r.Remediation,
			HasRPOCheck:               r.HasRPOCheck,
			MaxRPOLagSec:              r.MaxRPOLag.Seconds(),
			RPOViolated:               r.RPOViolated,
			Warnings:                  r.Warnings,
		}
		if r.Err != nil {
			jr.Error = r.Err.Error()
		}
		if r.Backup != nil {
			jr.BackupPath = r.Backup.Path
			jr.BackupAge = r.Backup.Age(time.Now()).Round(time.Second).String()
		}
		if r.FallbackUsed {
			jr.FallbackUsed = true
			if r.FallbackBackup != nil {
				jr.FallbackBackup = r.FallbackBackup.Path
			}
			jr.FallbackRPOSec = r.FallbackRPO.Seconds()
			jr.FallbackMessage = r.FallbackMessage
		}
		if r.ChaosInjected {
			jr.ChaosInjected = true
			jr.ChaosPassed = r.ChaosPassed
			jr.ChaosMessage = r.ChaosMessage
		}
		if r.SchemaDrift != nil {
			jr.SchemaTotalTables = r.SchemaDrift.TotalTables
			jr.SchemaMissingTables = r.SchemaDrift.MissingTables
			jr.SchemaEmptyTables = r.SchemaDrift.EmptyTables
		}
		for _, c := range r.Checks {
			jc := jsonCheck{
				Name:       c.Name,
				Passed:     c.Passed,
				Value:      c.Value,
				Reason:     c.Reason,
				IsRPOCheck: c.IsRPOCheck,
			}
			if c.Passed {
				jc.Detail = c.Summary()
			}
			if c.IsRPOCheck {
				jc.RPOLagSec = c.RPOLag.Seconds()
			}
			jr.Checks = append(jr.Checks, jc)
		}
		out = append(out, jr)
	}

	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(out)

	return allPassed
}

func tally(results []verify.Result) (passed, failed int) {
	for _, r := range results {
		if r.Passed {
			passed++
		} else {
			failed++
		}
	}
	return passed, failed
}

type stickyWriter struct {
	w   io.Writer
	err error
}

func (sw *stickyWriter) Write(p []byte) (int, error) {
	if sw.err != nil {
		return 0, sw.err
	}
	n, err := sw.w.Write(p)
	if err != nil {
		sw.err = err
	}
	return n, err
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	s = strings.ReplaceAll(s, "`", "'")
	return s
}

func safeCodeFence(content string) string {
	fence := "```"
	for strings.Contains(content, fence) {
		fence += "`"
	}
	return fence
}

var detailsCloseRe = regexp.MustCompile(`(?i)</details\s*>`)

func sanitizeDetailsContent(s string) string {
	return detailsCloseRe.ReplaceAllString(s, "&lt;/details&gt;")
}

// StepSummary writes a GitHub Flavored Markdown summary suitable for GITHUB_STEP_SUMMARY.
func StepSummary(w io.Writer, results []verify.Result) error {
	sw := &stickyWriter{w: w}
	w = sw

	passed, failed := tally(results)
	total := passed + failed

	fmt.Fprintf(w, "## 🛡️ Lazarus Disaster Recovery Drill Summary\n\n")

	if failed == 0 {
		fmt.Fprintf(w, "> **Result**: :white_check_mark: **ALL DRILLS PASSED** (%d/%d targets verified successfully)\n\n", passed, total)
	} else {
		fmt.Fprintf(w, "> **Result**: :x: **DRILLS FAILED** (%d passed, %d failed out of %d targets)\n\n", passed, failed, total)
	}

	fmt.Fprintf(w, "| Target | Status | Stage | Duration | Restore Time | Backup Size | RAM / Disk | Checks |\n")
	fmt.Fprintf(w, "| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |\n")

	for _, r := range results {
		status := "✅ PASS"
		if !r.Passed {
			status = "❌ FAIL"
		} else if r.FallbackUsed {
			status = "🔄 FALLBACK PASS"
		}
		duration := r.Duration.Round(time.Millisecond).String()
		restoreDuration := "-"
		if r.RestoreDuration > 0 {
			restoreDuration = r.RestoreDuration.Round(time.Millisecond).String()
		}
		backupSize := "-"
		if r.Backup != nil {
			backupSize = backup.HumanSize(r.Backup.Size)
		}
		resourceStr := "-"
		if r.PeakMemoryBytes > 0 || r.DiskFootprintBytes > 0 {
			ram := "-"
			if r.PeakMemoryBytes > 0 {
				ram = backup.HumanSize(r.PeakMemoryBytes)
			}
			disk := "-"
			if r.DiskFootprintBytes > 0 {
				disk = backup.HumanSize(r.DiskFootprintBytes)
			}
			resourceStr = fmt.Sprintf("%s / %s", ram, disk)
		}
		checksPassed := 0
		for _, c := range r.Checks {
			if c.Passed {
				checksPassed++
			}
		}
		checksStr := fmt.Sprintf("%d/%d", checksPassed, len(r.Checks))
		if len(r.Checks) == 0 {
			checksStr = "none"
		}

		fmt.Fprintf(w, "| `%s` | %s | `%s` | %s | %s | %s | %s | %s |\n",
			escapeMDCell(r.Target), status, escapeMDCell(string(r.Stage)), duration, restoreDuration, backupSize, resourceStr, checksStr)
	}
	fmt.Fprintln(w)

	for _, r := range results {
		if !r.VerifiedAt.IsZero() {
			fmt.Fprintf(w, "- `%s`: last drill at %s\n\n", escapeMDCell(r.Target), r.VerifiedAt.UTC().Format(time.RFC3339))
		}
		for _, warning := range r.Warnings {
			fmt.Fprintf(w, "- :warning: `%s`: %s\n\n", escapeMDCell(r.Target), warning)
		}
		if r.ChaosInjected {
			if r.ChaosPassed {
				fmt.Fprintf(w, "### 🧪 Chaos Resilience Verified: `%s`\n\n", r.Target)
				fmt.Fprintf(w, "> [!TIP]\n")
				fmt.Fprintf(w, "> %s\n\n", r.ChaosMessage)
			} else {
				fmt.Fprintf(w, "### 🧪 Chaos Drill Failure: `%s`\n\n", r.Target)
				fmt.Fprintf(w, "> [!WARNING]\n")
				fmt.Fprintf(w, "> %s\n\n", r.ChaosMessage)
			}
		}

		if r.FallbackUsed {
			fmt.Fprintf(w, "### 🔄 Fallback Recovery: `%s`\n\n", r.Target)
			fmt.Fprintf(w, "> [!IMPORTANT]\n")
			fmt.Fprintf(w, "> %s\n\n", r.FallbackMessage)
		}

		if len(r.IncrementalPatchesApplied) > 0 {
			fmt.Fprintf(w, "### 🧩 Incremental Patches Chain Replayed: `%s`\n\n", r.Target)
			fmt.Fprintf(w, "> Replayed **%d** patch(es) in chronological order: `%s`\n\n",
				len(r.IncrementalPatchesApplied), strings.Join(r.IncrementalPatchesApplied, ", "))
		}

		if r.Remediation != nil && r.Remediation.Triggered {
			remStatus := "✅ SUCCESS"
			if !r.Remediation.Success {
				remStatus = "❌ FAILED"
			}
			fmt.Fprintf(w, "### 🚨 Automated Incident Remediation Playbook: `%s`\n\n", r.Target)
			fmt.Fprintf(w, "- **Command**: `%s`\n", r.Remediation.Command)
			fmt.Fprintf(w, "- **Status**: %s (Duration: %s)\n", remStatus, r.Remediation.Duration.Round(time.Millisecond))
			if r.Remediation.Output != "" {
				out := sanitizeDetailsContent(r.Remediation.Output)
				fence := safeCodeFence(out)
				fmt.Fprintf(w, "- **Output**:\n%stext\n%s\n%s\n", fence, out, fence)
			}
			if r.Remediation.Error != "" {
				fmt.Fprintf(w, "- **Error**: `%s`\n", r.Remediation.Error)
			}
			fmt.Fprintln(w)
		}

		if r.SchemaDrift != nil && r.SchemaDrift.HasCriticalDrift {
			fmt.Fprintf(w, "### ⚠️ Schema Drift Warning: `%s`\n\n", r.Target)
			if len(r.SchemaDrift.MissingTables) > 0 {
				fmt.Fprintf(w, "- **Missing Expected Tables**: `%v`\n", r.SchemaDrift.MissingTables)
			}
			if len(r.SchemaDrift.EmptyTables) > 0 {
				fmt.Fprintf(w, "- **Empty Tables (Zero Rows)**: `%v`\n", r.SchemaDrift.EmptyTables)
			}
			fmt.Fprintln(w)
		}

		if !r.Passed {
			fmt.Fprintf(w, "### ⚠️ Failure Details: `%s`\n\n", r.Target)
			if r.Err != nil {
				fmt.Fprintf(w, "**Error**: `%s`\n\n", r.Err.Error())
			}
			if len(r.Checks) > 0 {
				fmt.Fprintf(w, "**Failed Assertions:**\n")
				for _, c := range r.Checks {
					if !c.Passed {
						fmt.Fprintf(w, "- Check `%s`: %s\n", c.Name, c.Reason)
					}
				}
				fmt.Fprintln(w)
			}
			if r.LogsTail != "" {
				tail := sanitizeDetailsContent(strings.TrimSpace(r.LogsTail))
				fence := safeCodeFence(tail)
				fmt.Fprintf(w, "<details><summary><b>Container Stderr / Logs Tail (Last 50 lines)</b></summary>\n\n%stext\n%s\n%s\n</details>\n\n", fence, tail, fence)
			}
			if r.DebugHint != "" {
				fmt.Fprintf(w, "> **Debug Command**: `%s`\n\n", r.DebugHint)
			}
		}
	}

	fmt.Fprintf(w, "---\n*Drill verified by [Lazarus](https://github.com/qscgy5713/Lazarus) at %s*\n", time.Now().UTC().Format(time.RFC3339))
	return sw.err
}

// WriteGitHubStepSummaryIfPresent checks if GITHUB_STEP_SUMMARY environment variable
// is set and writes the Markdown summary to that file path.
func WriteGitHubStepSummaryIfPresent(results []verify.Result) error {
	summaryPath := os.Getenv("GITHUB_STEP_SUMMARY")
	if summaryPath == "" {
		return nil
	}

	f, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open GITHUB_STEP_SUMMARY: %w", err)
	}
	writeErr := StepSummary(f, results)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}
