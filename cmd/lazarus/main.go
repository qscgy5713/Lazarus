// Lazarus verifies that database backups can actually be restored, by
// restoring them into a throwaway container and asserting the data is really
// there. Exit code 0 means every target restored and passed its checks.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"lazarus/internal/backup"
	"lazarus/internal/config"
	"lazarus/internal/inspect"
	"lazarus/internal/notify"
	"lazarus/internal/report"
	"lazarus/internal/schedule"
	"lazarus/internal/state"
	"lazarus/internal/ui"
	"lazarus/internal/verify"
)

// version is set at build time via -ldflags "-X main.version=...". goreleaser
// does this for every released binary; a `go build` run by hand leaves it at
// "dev", which is the right answer for a binary that isn't a tagged release.
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "inspect":
			inspectCommand(os.Args[2:])
			return
		case "init":
			initCommand(os.Args[2:])
			return
		case "export":
			exportCommand(os.Args[2:])
			return
		}
	}
	configPath := flag.String("config", "lazarus.yml", "path to the config file")
	targetName := flag.String("target", "", "verify only this target (default: all)")
	tagFilter := flag.String("tag", "", "verify only targets matching this tag")
	asJSON := flag.Bool("json", false, "machine-readable output")
	quiet := flag.Bool("quiet", false, "only print failing targets and the final tally (ignored with --json, which is already machine-readable)")
	liveProgress := flag.Bool("live", true, "display real-time multi-target progress in terminal (auto-disabled if non-TTY or with --json/--quiet)")
	keepOnFailure := flag.Bool("keep-on-failure", false, "keep a failing target's sandbox container (or SQLite temp file) instead of tearing it down, for manual inspection")
	checkConfig := flag.Bool("check-config", false, "validate the config file and exit, without fetching, restoring, or touching Docker")
	dryRun := flag.Bool("dry-run", false, "alias for --check-config")
	chaos := flag.Bool("chaos", false, "run chaos engineering drill: deliberately corrupt primary backup to verify fallback recovery resilience")
	outputHTML := flag.String("output-html", "", "path to write standalone HTML disaster recovery audit report")
	daemon := flag.Bool("daemon", false, "run continuously as a daemon periodic runner")
	interval := flag.Duration("interval", 0, "interval between verification runs in daemon mode (e.g. 1h, 30m)")
	workerMode := flag.Bool("worker", false, "run as a distributed worker polling drill tasks from control plane")
	controlPlaneURL := flag.String("control-plane", "", "control plane base URL for worker registration (e.g. http://localhost:8080)")
	workerID := flag.String("worker-id", "", "unique identifier for this worker (defaults to runner-<hostname>-<pid>)")
	workerToken := flag.String("worker-token", "", "authentication bearer token for control plane API")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("lazarus", version)
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lazarus: %v\n", err)
		os.Exit(2)
	}

	targets := cfg.Targets
	if *targetName != "" {
		targets, err = filterTarget(cfg.Targets, *targetName)
		if err != nil {
			fmt.Fprintf(os.Stderr, "lazarus: %v\n", err)
			os.Exit(2)
		}
	}
	if *tagFilter != "" {
		targets, err = filterByTag(targets, *tagFilter)
		if err != nil {
			fmt.Fprintf(os.Stderr, "lazarus: %v\n", err)
			os.Exit(2)
		}
	}

	if *chaos {
		for i := range targets {
			targets[i].Chaos.Enabled = true
			if targets[i].Chaos.CorruptBytes <= 0 {
				targets[i].Chaos.CorruptBytes = 64
			}
		}
	}

	if *checkConfig || *dryRun {
		// config.Load already ran every syntax/logic check it has (unique
		// names, valid engine, exactly-one check expectation, and so on) —
		// getting this far at all means the config is valid. What's left is
		// showing the defaults it resolved, since those are otherwise only
		// visible once something actually runs.
		if *asJSON {
			printConfigSummaryJSON(os.Stdout, cfg, targets)
		} else {
			printConfigSummary(os.Stdout, cfg, targets)
		}
		return
	}

	// Ctrl-C has to reach the verify run so its deferred sandbox teardown
	// gets a chance to run — otherwise an interrupted check leaves a
	// container behind.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := state.Load(cfg.StateFile)
	if err != nil {
		// The state file only backs the size-drift check, an overlay on top
		// of the actual restore-and-check verdict — losing it shouldn't stop
		// a run, just its ability to compare against history this time.
		fmt.Fprintf(os.Stderr, "lazarus: WARNING: could not load state file %q, size-drift baselines reset: %v\n", cfg.StateFile, err)
		st = state.New()
	}

	if *daemon && *workerMode {
		fmt.Fprintln(os.Stderr, "lazarus: --daemon and --worker are mutually exclusive")
		os.Exit(2)
	}

	if *daemon {
		runDaemon(ctx, cfg, targets, st, *keepOnFailure, *asJSON, *quiet, *liveProgress, *outputHTML, *interval)
		return
	}

	if *workerMode {
		cpURL := *controlPlaneURL
		if cpURL == "" && cfg.Notify.DashboardURL != "" {
			cpURL = cfg.Notify.DashboardURL
		}
		if cpURL == "" {
			fmt.Fprintf(os.Stderr, "lazarus: --worker mode requires --control-plane=<URL> (or notify.dashboard_url in config)\n")
			os.Exit(2)
		}
		runWorker(ctx, cfg, targets, st, *keepOnFailure, *asJSON, *quiet, *liveProgress, *outputHTML, cpURL, *workerID, *workerToken, *interval)
		return
	}

	allPassed := runOnce(ctx, cfg, targets, st, *keepOnFailure, *asJSON, *quiet, *liveProgress, *outputHTML)
	if !allPassed {
		os.Exit(1)
	}
}

func runWorker(ctx context.Context, cfg *config.Config, targets []config.Target, st *state.State, keepOnFailure, asJSON, quiet, live bool, outputHTML, cpURL, wID, token string, pollInterval time.Duration) {
	if pollInterval <= 0 {
		pollInterval = 3 * time.Second
	}
	if token == "" {
		// The worker usually talks to the same control plane it reports to.
		token = cfg.Notify.APIKey
	}

	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "runner-host"
	}
	if wID == "" {
		wID = fmt.Sprintf("runner-%s-%d", hostname, os.Getpid())
	}

	// Collect unique tags and the exact target names this worker can run.
	tagMap := make(map[string]bool)
	targetNames := make([]string, 0, len(targets))
	for _, t := range targets {
		targetNames = append(targetNames, t.Name)
		for _, tag := range t.Tags {
			tagMap[tag] = true
		}
	}
	var tags []string
	for tag := range tagMap {
		tags = append(tags, tag)
	}

	wc := &workerClient{
		baseURL: strings.TrimRight(cpURL, "/"),
		token:   token,
		client:  &http.Client{Timeout: 10 * time.Second},
		register: map[string]any{
			"id":       wID,
			"hostname": hostname,
			"version":  version,
			"tags":     tags,
		},
		id: wID,
	}

	if err := wc.registerWorker(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "lazarus worker: WARNING: failed to register with control plane (will retry on heartbeat): %v\n", err)
	} else {
		fmt.Printf("lazarus worker: registered as %q (host: %s, tags: %v)\n", wID, hostname, tags)
	}
	fmt.Printf("lazarus worker: polling control plane %s every %s (Ctrl+C to stop)\n", wc.baseURL, pollInterval)

	// Heartbeats run exclusively on one goroutine (with hbWake for immediate
	// state transitions) so concurrent heartbeats can never arrive out of order.
	hbWake := make(chan struct{}, 1)
	triggerHB := func() {
		select {
		case hbWake <- struct{}{}:
		default:
		}
	}
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		hbTicker := time.NewTicker(10 * time.Second)
		defer hbTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-hbTicker.C:
				wc.heartbeat(ctx)
			case <-hbWake:
				wc.heartbeat(ctx)
			}
		}
	}()

	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()

	cpReportURL := wc.baseURL + "/api/v1/reports"
	// Check whether cfg.Notify already targets this exact control plane.
	notifyTargetsCP := strings.EqualFold(cfg.Notify.Format, "lazarus") &&
		strings.TrimRight(cfg.Notify.WebhookURL, "/") == cpReportURL
	cpNotifier := notify.New(cfg.Notify.WebhookURL, notify.Format(cfg.Notify.Format), notify.When(cfg.Notify.When))

	reportToCP := func(results []verify.Result) {
		rCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		n := notify.New(cpReportURL, notify.FormatLazarus, notify.WhenAlways).WithAPIKey(wc.token)
		if err := n.Send(rCtx, results); err != nil {
			fmt.Fprintf(os.Stderr, "lazarus worker: WARNING: failed to report drill result to control plane: %v\n", err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			<-hbDone
			fmt.Println("\nlazarus worker: shutting down, unregistering...")
			wc.setTask("offline", "")
			unregCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			wc.heartbeat(unregCtx)
			cancel()
			return

		case <-pollTicker.C:
			name, err := wc.poll(ctx, tags, targetNames)
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "lazarus worker: poll failed: %v\n", err)
				}
				continue
			}
			if name == "" {
				continue
			}

			var matched *config.Target
			for i := range targets {
				if targets[i].Name == name {
					matched = &targets[i]
					break
				}
			}
			if matched == nil {
				fmt.Fprintf(os.Stderr, "lazarus worker: claimed target %q but not found in local config\n", name)
				reportToCP([]verify.Result{{
					Target: name,
					Passed: false,
					Stage:  verify.StageLocate,
					Err:    fmt.Errorf("target %q claimed by worker %q but not found in local config", name, wID),
				}})
				continue
			}

			fmt.Printf("[%s] lazarus worker: claimed task -> executing drill for %q\n", time.Now().Format("15:04:05"), matched.Name)
			wc.setTask("busy", matched.Name)
			triggerHB()

			_, results := runOnceWithResults(ctx, cfg, []config.Target{*matched}, st, keepOnFailure, asJSON, quiet, live, outputHTML)
			// Skip reporting if the worker is shutting down (let the control
			// plane requeue the lease to another worker instead of marking the
			// backup FAILED), and don't double-report when cfg.Notify already
			// delivered this exact result to the same control plane.
			if ctx.Err() == nil && !(notifyTargetsCP && cpNotifier.ShouldSend(results)) {
				reportToCP(results)
			}

			wc.setTask("online", "")
			triggerHB()
		}
	}
}

// workerClient talks to the control plane's worker API.
type workerClient struct {
	baseURL  string
	token    string
	client   *http.Client
	register map[string]any
	id       string

	mu     sync.Mutex
	status string
	task   string
}

func (wc *workerClient) setTask(status, task string) {
	wc.mu.Lock()
	wc.status, wc.task = status, task
	wc.mu.Unlock()
}

func (wc *workerClient) post(ctx context.Context, path string, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wc.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if wc.token != "" {
		req.Header.Set("Authorization", "Bearer "+wc.token)
	}
	return wc.client.Do(req)
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64*1024))
	_ = body.Close()
}

func (wc *workerClient) registerWorker(ctx context.Context) error {
	resp, err := wc.post(ctx, "/api/v1/workers/register", wc.register)
	if err != nil {
		return err
	}
	drainAndClose(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("control plane returned status %d", resp.StatusCode)
	}
	return nil
}

// heartbeat reports the current state, re-registering when the control
// plane no longer knows this worker (its registry is in-memory, so a
// control plane restart forgets every worker).
func (wc *workerClient) heartbeat(ctx context.Context) {
	wc.mu.Lock()
	status, task := wc.status, wc.task
	wc.mu.Unlock()
	if status == "" {
		status = "online"
	}
	payload := map[string]string{"id": wc.id, "status": status, "current_task": task}

	resp, err := wc.post(ctx, "/api/v1/workers/heartbeat", payload)
	if err != nil {
		return
	}
	drainAndClose(resp.Body)
	if resp.StatusCode == http.StatusNotFound && status != "offline" {
		if err := wc.registerWorker(ctx); err == nil {
			if resp, err := wc.post(ctx, "/api/v1/workers/heartbeat", payload); err == nil {
				drainAndClose(resp.Body)
			}
		}
	}
}

// poll asks for a pending drill and returns the claimed target name, or ""
// when there is nothing to do.
func (wc *workerClient) poll(ctx context.Context, tags, targetNames []string) (string, error) {
	resp, err := wc.post(ctx, "/api/v1/workers/poll", map[string]any{
		"worker_id": wc.id,
		"tags":      tags,
		"targets":   targetNames,
	})
	if err != nil {
		return "", err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("control plane returned status %d", resp.StatusCode)
	}
	var pollRes struct {
		HasTask    bool   `json:"has_task"`
		TargetName string `json:"target_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&pollRes); err != nil {
		return "", fmt.Errorf("decode poll response: %w", err)
	}
	if !pollRes.HasTask {
		return "", nil
	}
	return pollRes.TargetName, nil
}

func runOnce(ctx context.Context, cfg *config.Config, targets []config.Target, st *state.State, keepOnFailure, asJSON, quiet, live bool, outputHTML string) bool {
	ok, _ := runOnceWithResults(ctx, cfg, targets, st, keepOnFailure, asJSON, quiet, live, outputHTML)
	return ok
}

func runOnceWithResults(ctx context.Context, cfg *config.Config, targets []config.Target, st *state.State, keepOnFailure, asJSON, quiet, live bool, outputHTML string) (bool, []verify.Result) {
	enableLive := live && !asJSON && !quiet && ui.IsTerminal(os.Stdout)
	tracker := ui.NewTracker(os.Stdout, targets, enableLive)
	tracker.Start()

	results := verify.RunAllWithProgress(ctx, targets, st, cfg.Parallelism, keepOnFailure, cfg.GPGPassphrase, tracker.Update)
	tracker.Stop()

	if err := st.Save(cfg.StateFile); err != nil {
		fmt.Fprintf(os.Stderr, "lazarus: WARNING: could not save state file %q: %v\n", cfg.StateFile, err)
	}

	var allPassed bool
	if asJSON {
		allPassed = report.JSON(os.Stdout, results)
	} else {
		allPassed = report.Text(os.Stdout, results, quiet)
	}

	if outputHTML != "" {
		if f, err := os.Create(outputHTML); err == nil {
			htmlErr := report.HTML(f, results, "Lazarus Disaster Recovery Audit Report")
			closeErr := f.Close()
			if htmlErr != nil {
				fmt.Fprintf(os.Stderr, "lazarus: WARNING: failed to write HTML report %q: %v\n", outputHTML, htmlErr)
			} else if closeErr != nil {
				fmt.Fprintf(os.Stderr, "lazarus: WARNING: failed to close HTML report %q: %v\n", outputHTML, closeErr)
			} else if !asJSON && !quiet {
				fmt.Fprintf(os.Stderr, "lazarus: generated HTML audit report at %s\n", outputHTML)
			}
		} else {
			fmt.Fprintf(os.Stderr, "lazarus: WARNING: could not write HTML report %q: %v\n", outputHTML, err)
		}
	}

	sendNotification(ctx, cfg.Notify, results)
	_ = report.WriteGitHubStepSummaryIfPresent(results)
	return allPassed, results
}

func runDaemon(ctx context.Context, cfg *config.Config, targets []config.Target, st *state.State, keepOnFailure, asJSON, quiet, live bool, outputHTML string, overrideInterval time.Duration) {
	plans, defaultInterval := planDaemon(targets, overrideInterval, time.Now())

	fmt.Printf("lazarus: daemon mode active — %d target(s) (Ctrl+C to stop)\n", len(targets))
	for _, p := range plans {
		nextDesc := "never (no future match)"
		if !p.next.IsZero() {
			nextDesc = p.next.Format("2006-01-02 15:04")
		}
		fmt.Printf("  - %s: %s, next run %s\n", p.target.Name, p.describe(defaultInterval), nextDesc)
	}

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		wait := time.Until(earliest(plans))
		if wait < 0 {
			wait = 0
		}
		timer.Reset(wait)

		select {
		case <-ctx.Done():
			fmt.Println("\nlazarus: daemon received shutdown signal, gracefully exiting...")
			return
		case now := <-timer.C:
			var due []config.Target
			for i := range plans {
				if !plans[i].next.IsZero() && !plans[i].next.After(now) {
					due = append(due, plans[i].target)
					plans[i].advance(now, defaultInterval)
				}
			}
			if len(due) == 0 {
				continue
			}
			fmt.Printf("\n[%s] lazarus: starting drill verification for %d target(s)...\n", now.Format("2006-01-02 15:04:05"), len(due))
			runOnce(ctx, cfg, due, st, keepOnFailure, asJSON, quiet, live, outputHTML)
		}
	}
}

// daemonPlan tracks when one target runs next. A target with a cron
// schedule waits for its first slot; interval-driven targets run right away
// and then every interval.
type daemonPlan struct {
	target   config.Target
	cron     *schedule.Schedule
	interval time.Duration
	next     time.Time
}

func planDaemon(targets []config.Target, overrideInterval time.Duration, now time.Time) ([]daemonPlan, time.Duration) {
	defaultInterval := overrideInterval
	if defaultInterval <= 0 {
		defaultInterval = time.Hour
	}
	plans := make([]daemonPlan, 0, len(targets))
	for _, t := range targets {
		p := daemonPlan{target: t, next: now}
		switch {
		case t.Schedule != "":
			// Already validated by config.Load.
			p.cron, _ = schedule.Parse(t.Schedule)
			p.next = p.cron.Next(now)
		case overrideInterval > 0:
			p.interval = overrideInterval
		case t.Interval > 0:
			p.interval = t.Interval
		}
		plans = append(plans, p)
	}
	return plans, defaultInterval
}

func (p *daemonPlan) advance(now time.Time, defaultInterval time.Duration) {
	switch {
	case p.cron != nil:
		p.next = p.cron.Next(now)
	case p.interval > 0:
		p.next = now.Add(p.interval)
	default:
		p.next = now.Add(defaultInterval)
	}
}

func (p *daemonPlan) describe(defaultInterval time.Duration) string {
	switch {
	case p.cron != nil:
		return "schedule " + p.target.Schedule
	case p.interval > 0:
		return "every " + p.interval.String()
	default:
		return "every " + defaultInterval.String()
	}
}

// earliest returns the soonest next run; a schedule that can never fire
// (zero time) is ignored.
func earliest(plans []daemonPlan) time.Time {
	var soonest time.Time
	for _, p := range plans {
		if p.next.IsZero() {
			continue
		}
		if soonest.IsZero() || p.next.Before(soonest) {
			soonest = p.next
		}
	}
	if soonest.IsZero() {
		return time.Now().Add(24 * time.Hour)
	}
	return soonest
}

func sendNotification(ctx context.Context, cfg config.Notify, results []verify.Result) {
	notifier := notify.New(cfg.WebhookURL, notify.Format(cfg.Format), notify.When(cfg.When)).
		WithAPIKey(cfg.APIKey).
		WithDashboardURL(cfg.DashboardURL).
		WithSMTP(cfg.SMTP)
	if !notifier.ShouldSend(results) {
		return
	}

	// A failed notification doesn't change the verification verdict, but it
	// must be loud: silently losing the alert would leave the same blind
	// spot this tool exists to close.
	if err := notifier.Send(ctx, results); err != nil {
		fmt.Fprintf(os.Stderr, "lazarus: WARNING: could not deliver notification: %v\n", err)
	}
}

// printConfigSummary reports what --check-config actually confirmed: not
// just "no error", but the values (including resolved defaults like a
// per-engine sandbox image or the 5-minute fetch timeout) that a real run
// would otherwise only reveal once something started fetching or restoring.
func printConfigSummary(w io.Writer, cfg *config.Config, targets []config.Target) {
	fmt.Fprintf(w, "lazarus: config OK — %d target(s), parallelism %d, state file %q\n",
		len(targets), cfg.Parallelism, cfg.StateFile)

	webhook := "not set"
	if cfg.Notify.WebhookURL != "" {
		webhook = "set"
	}
	fmt.Fprintf(w, "notify: format=%s when=%s webhook=%s\n", cfg.Notify.Format, cfg.Notify.When, webhook)

	for _, t := range targets {
		fmt.Fprintf(w, "\n- %s (%s)\n", t.Name, t.Engine)
		fmt.Fprintf(w, "    path: %s\n", t.Path)
		if t.FetchCommand != "" {
			fmt.Fprintf(w, "    fetch_command: %s (timeout %s)\n", t.FetchCommand, t.FetchTimeout)
		}
		if t.S3 != nil {
			fmt.Fprintf(w, "    s3: bucket=%s key=%s (region %s)\n", t.S3.Bucket, t.S3.Key, t.S3.Region)
		}
		if t.CleanupBackup {
			fmt.Fprintf(w, "    cleanup_backup: true\n")
		}
		if t.Image != "" {
			fmt.Fprintf(w, "    image: %s\n", t.Image)
		}
		if t.MaxAge > 0 {
			fmt.Fprintf(w, "    max_age: %s\n", t.MaxAge)
		}
		if t.MaxRestoreDuration > 0 {
			fmt.Fprintf(w, "    max_restore_duration: %s\n", t.MaxRestoreDuration)
		}
		if t.SizeDrift != nil {
			fmt.Fprintf(w, "    size_drift: max_decrease_pct=%.0f%%\n", t.SizeDrift.MaxDecreasePct)
		}
		if len(t.Tags) > 0 {
			fmt.Fprintf(w, "    tags: %s\n", strings.Join(t.Tags, ", "))
		}
		if t.Schedule != "" {
			fmt.Fprintf(w, "    schedule: %s (daemon mode, local time)\n", t.Schedule)
			if t.Interval > 0 {
				fmt.Fprintf(w, "    interval: %s (ignored: schedule takes precedence)\n", t.Interval)
			}
		} else if t.Interval > 0 {
			fmt.Fprintf(w, "    interval: %s\n", t.Interval)
		}
		fmt.Fprintf(w, "    checks: %d\n", len(t.Checks))
	}
}

type configSummaryJSON struct {
	Parallelism int                       `json:"parallelism"`
	StateFile   string                    `json:"state_file"`
	Notify      configSummaryNotifyJSON   `json:"notify"`
	Targets     []configSummaryTargetJSON `json:"targets"`
}

type configSummaryNotifyJSON struct {
	Format     string `json:"format"`
	When       string `json:"when"`
	WebhookSet bool   `json:"webhook_set"`
}

type configSummaryTargetJSON struct {
	Name                    string   `json:"name"`
	Tags                    []string `json:"tags,omitempty"`
	Engine                  string   `json:"engine"`
	Path                    string   `json:"path"`
	FetchCommand            string   `json:"fetch_command,omitempty"`
	FetchTimeoutMs          int64    `json:"fetch_timeout_ms,omitempty"`
	S3Bucket                string   `json:"s3_bucket,omitempty"`
	S3Key                   string   `json:"s3_key,omitempty"`
	CleanupBackup           bool     `json:"cleanup_backup,omitempty"`
	Image                   string   `json:"image,omitempty"`
	MaxAgeMs                int64    `json:"max_age_ms,omitempty"`
	MaxRestoreDurationMs    int64    `json:"max_restore_duration_ms,omitempty"`
	IntervalMs              int64    `json:"interval_ms,omitempty"`
	Schedule                string   `json:"schedule,omitempty"`
	SizeDriftMaxDecreasePct float64  `json:"size_drift_max_decrease_pct,omitempty"`
	Checks                  int      `json:"checks"`
}

// printConfigSummaryJSON is --check-config's machine-readable counterpart to
// printConfigSummary — --json is documented as "machine-readable output,
// for CI/scripts", and silently falling back to the human-readable text
// whenever it's combined with --check-config would quietly break exactly
// the CI pipelines --check-config is for.
func printConfigSummaryJSON(w io.Writer, cfg *config.Config, targets []config.Target) {
	out := configSummaryJSON{
		Parallelism: cfg.Parallelism,
		StateFile:   cfg.StateFile,
		Notify: configSummaryNotifyJSON{
			Format:     cfg.Notify.Format,
			When:       cfg.Notify.When,
			WebhookSet: cfg.Notify.WebhookURL != "",
		},
		Targets: make([]configSummaryTargetJSON, 0, len(targets)),
	}

	for _, t := range targets {
		jt := configSummaryTargetJSON{
			Name:                 t.Name,
			Tags:                 t.Tags,
			Engine:               string(t.Engine),
			Path:                 t.Path,
			FetchCommand:         t.FetchCommand,
			FetchTimeoutMs:       t.FetchTimeout.Milliseconds(),
			CleanupBackup:        t.CleanupBackup,
			Image:                t.Image,
			MaxAgeMs:             t.MaxAge.Milliseconds(),
			MaxRestoreDurationMs: t.MaxRestoreDuration.Milliseconds(),
			IntervalMs:           t.Interval.Milliseconds(),
			Schedule:             t.Schedule,
			Checks:               len(t.Checks),
		}
		if t.S3 != nil {
			jt.S3Bucket = t.S3.Bucket
			jt.S3Key = t.S3.Key
		}
		if t.SizeDrift != nil {
			jt.SizeDriftMaxDecreasePct = t.SizeDrift.MaxDecreasePct
		}
		out.Targets = append(out.Targets, jt)
	}

	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(out)
}

func filterTarget(targets []config.Target, name string) ([]config.Target, error) {
	for _, t := range targets {
		if t.Name == name {
			return []config.Target{t}, nil
		}
	}
	return nil, fmt.Errorf("no target named %q in config", name)
}

func filterByTag(targets []config.Target, tag string) ([]config.Target, error) {
	tag = strings.ToLower(strings.TrimSpace(tag))
	var matched []config.Target
	for _, t := range targets {
		for _, tg := range t.Tags {
			if strings.ToLower(strings.TrimSpace(tg)) == tag {
				matched = append(matched, t)
				break
			}
		}
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("no targets matched tag %q", tag)
	}
	return matched, nil
}

func inspectCommand(args []string) {
	var path string
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json", "-json":
			asJSON = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "lazarus inspect: unknown flag %q\nUsage: lazarus inspect [--json] <backup-path-or-glob>\n", a)
				os.Exit(2)
			}
			if path == "" {
				path = a
			}
		}
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, "Usage: lazarus inspect [--json] <backup-path-or-glob>")
		os.Exit(2)
	}

	rep, err := inspect.InspectFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lazarus inspect: %v\n", err)
		os.Exit(1)
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return
	}

	fmt.Printf("File:        %s\n", rep.Path)
	fmt.Printf("Size:        %s (%d bytes)\n", rep.HumanSize, rep.Size)
	fmt.Printf("Age:         %s (modified %s)\n", rep.Age.Round(time.Minute), rep.ModTime.Format(time.RFC3339))
	fmt.Printf("Format:      %s\n", rep.Format)
	fmt.Printf("Compression: %s (compressed=%t)\n", rep.Compression, rep.Compressed)
	fmt.Printf("Encrypted:   %t\n", rep.Encrypted)
	fmt.Printf("Magic Bytes: %s\n", rep.MagicBytes)
	fmt.Printf("SHA-256:     %s\n", rep.SHA256)
}

func initCommand(args []string) {
	targetFile := "lazarus.yml"
	if len(args) > 0 {
		targetFile = args[0]
	}
	if _, err := os.Stat(targetFile); err == nil {
		fmt.Fprintf(os.Stderr, "lazarus init: file %q already exists. Aborting to prevent overwrite.\n", targetFile)
		os.Exit(1)
	}

	content := `# Lazarus verification configuration
state_file: lazarus-state.json
parallelism: 4

notify:
  webhook_url: "" # or set LAZARUS_WEBHOOK_URL env var
  format: slack
  when: on_failure

targets:
  - name: production-db
    engine: postgres
    path: /backups/postgres/*.sql.gz
    max_age: 26h
    max_restore_duration: 30m
    sla_rto: 15m
    fallback_on_failure: true
    auto_schema_check: true
    checks:
      - name: database has tables
        sql: "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'"
        expect_min: 1
`
	if err := os.WriteFile(targetFile, []byte(content), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "lazarus init: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("✓ Created %s successfully! Run `lazarus --config %s` to start disaster recovery drill.\n", targetFile, targetFile)
}

func applyRunRecord(r *verify.Result, run state.RunRecord) {
	r.VerifiedAt = run.At
	r.Warnings = run.Warnings
	r.Passed = run.Passed
	r.Stage = verify.Stage(run.Stage)
	r.Duration = time.Duration(run.DurationMs) * time.Millisecond
	r.RestoreDuration = time.Duration(run.RestoreMs) * time.Millisecond
	if run.Error != "" {
		r.Err = errors.New(run.Error)
	}
	if run.BackupPath != "" {
		r.Backup = &backup.File{Path: run.BackupPath, Size: run.BackupSize, ModTime: run.BackupModTime}
	}
	if run.FallbackMessage != "" {
		r.FallbackUsed = true
		r.FallbackMessage = run.FallbackMessage
	}
}

func exportCommand(args []string) {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	configPath := fs.String("config", "lazarus.yml", "path to lazarus config file")
	format := fs.String("format", "html", "export format: html or md")
	outputPath := fs.String("output", "dr-audit-report.html", "output file path")
	title := fs.String("title", "Lazarus Disaster Recovery Audit Report", "audit report title")
	_ = fs.Parse(args)

	fmtLower := strings.ToLower(*format)
	if fmtLower != "html" && fmtLower != "md" {
		fmt.Fprintf(os.Stderr, "lazarus export: unsupported format %q (expected html or md)\n", *format)
		os.Exit(2)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lazarus export: %v\n", err)
		os.Exit(2)
	}

	st, err := state.Load(cfg.StateFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lazarus export: WARNING: could not load state file %q: %v\n", cfg.StateFile, err)
		st = state.New()
	}
	if st == nil {
		st = state.New()
	}

	var results []verify.Result
	for _, t := range cfg.Targets {
		r := verify.Result{
			Target: t.Name,
			Tags:   t.Tags,
			SLARTO: t.SLARTO,
			Stage:  verify.StageLocate,
		}
		// An audit report must reflect the latest run: a past success says
		// nothing once the target has started failing.
		ts, ok := st.Get(t.Name)
		switch {
		case ok && ts.LastRun != nil:
			applyRunRecord(&r, *ts.LastRun)
		case ok:
			r.Err = fmt.Errorf("state file %q predates run outcomes; run a drill again before exporting", cfg.StateFile)
		default:
			r.Err = fmt.Errorf("no verification recorded in state file %q", cfg.StateFile)
		}
		results = append(results, r)
	}

	f, err := os.Create(*outputPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lazarus export: failed to create file %q: %v\n", *outputPath, err)
		os.Exit(1)
	}

	var writeErr error
	if fmtLower == "html" {
		writeErr = report.HTML(f, results, *title)
	} else {
		writeErr = report.StepSummary(f, results)
	}
	closeErr := f.Close()
	if writeErr != nil {
		fmt.Fprintf(os.Stderr, "lazarus export: %v\n", writeErr)
		os.Exit(1)
	}
	if closeErr != nil {
		fmt.Fprintf(os.Stderr, "lazarus export: close %q: %v\n", *outputPath, closeErr)
		os.Exit(1)
	}

	fmt.Printf("✓ Lazarus: successfully exported %s disaster recovery audit report to %s\n", *format, *outputPath)
}
