// Package notify sends the outcome of a verification run to a webhook.
//
// Without this, Lazarus only reports through its exit code and stdout — which
// means an unattended cron run that finds a broken backup tells nobody. The
// tool that exists to catch silent failures shouldn't have one of its own.
package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"lazarus/internal/backup"
	"lazarus/internal/config"
	"lazarus/internal/verify"
)

// Format shapes the webhook body.
type Format string

const (
	FormatSlack     Format = "slack"
	FormatDiscord   Format = "discord"
	FormatTelegram  Format = "telegram"
	FormatTeams     Format = "teams"
	FormatGeneric   Format = "generic"
	FormatLazarus   Format = "lazarus"
	FormatPagerDuty Format = "pagerduty"
	FormatEmail     Format = "email"
)

// When decides which runs are worth a message.
type When string

const (
	// WhenOnFailure notifies only when something is wrong.
	WhenOnFailure When = "on_failure"
	// WhenAlways notifies on every run. Useful as a heartbeat: if Lazarus
	// itself stops running, silence would otherwise look exactly like
	// "all backups are fine".
	WhenAlways When = "always"
	WhenNever  When = "never"
)

const maxMessageLen = 2000

type Notifier struct {
	url          string
	format       Format
	when         When
	apiKey       string
	dashboardURL string
	client       *http.Client
	smtp         *config.SMTPConfig
	smtpSender   func(addr string, a smtp.Auth, from string, to []string, msg []byte) error
}

func New(rawURL string, format Format, when When) *Notifier {
	return &Notifier{
		url:    rawURL,
		format: format,
		when:   when,
		client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				if len(via) > 0 {
					if strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
						return fmt.Errorf("refusing insecure redirect downgrade from https to %s", req.URL.Scheme)
					}
					if !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
						req.Header.Del("Authorization")
						req.Header.Del("X-Lazarus-Key")
					}
				}
				return nil
			},
		},
	}
}

// WithAPIKey attaches an authentication token/key to outgoing webhook requests.
func (n *Notifier) WithAPIKey(key string) *Notifier {
	if n != nil {
		n.apiKey = key
	}
	return n
}

// WithDashboardURL sets the Control Plane link shown as a button in Slack and
// Teams alerts. Empty means no button.
func (n *Notifier) WithDashboardURL(u string) *Notifier {
	if n != nil {
		n.dashboardURL = strings.TrimSpace(u)
	}
	return n
}

// WithSMTP configures SMTP settings for email notifications.
func (n *Notifier) WithSMTP(cfg *config.SMTPConfig) *Notifier {
	if n != nil {
		n.smtp = cfg
	}
	return n
}

// ShouldSend reports whether this run's outcome warrants a message.
func (n *Notifier) ShouldSend(results []verify.Result) bool {
	if n == nil || n.when == WhenNever {
		return false
	}
	if n.format == FormatEmail {
		if n.smtp == nil {
			return false
		}
	} else if n.url == "" {
		return false
	}

	if n.when == WhenAlways {
		return true
	}
	// A fallback recovery passes, but it means the newest backup is broken —
	// exactly what on_failure exists to surface.
	return anyFailed(results) || len(fallbackResults(results)) > 0
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<redacted-url>"
	}
	return fmt.Sprintf("%s://%s/...", u.Scheme, u.Host)
}

// Send delivers the summary. A delivery failure is returned rather than
// swallowed so the caller can surface it — a notifier that quietly stops
// working recreates the exact blind spot this package exists to close.
// Network glitches or 5xx server errors trigger up to 3 attempts with exponential backoff.
func (n *Notifier) Send(ctx context.Context, results []verify.Result) error {
	if n == nil {
		return nil
	}
	if n.format == FormatEmail {
		return n.sendEmail(ctx, results)
	}

	if n.format == FormatPagerDuty {
		// One event per target, so each incident opens and resolves on its own
		// no matter which targets happen to share a run.
		var errs []error
		for _, r := range results {
			payload, err := json.Marshal(n.buildPagerDuty([]verify.Result{r}))
			if err == nil {
				err = n.post(ctx, payload)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("target %q: %w", r.Target, err))
			}
		}
		return errors.Join(errs...)
	}

	payload, err := n.buildPayload(results)
	if err != nil {
		return err
	}
	return n.post(ctx, payload)
}

// post delivers one payload, retrying transient failures.
func (n *Notifier) post(ctx context.Context, payload []byte) error {
	maxAttempts := 3
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(payload))
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				return fmt.Errorf("build webhook request for %s: %w", redactURL(n.url), ue.Err)
			}
			return fmt.Errorf("build webhook request for %s: invalid request URL", redactURL(n.url))
		}
		req.Header.Set("Content-Type", "application/json")
		if n.apiKey != "" && n.format != FormatPagerDuty {
			req.Header.Set("Authorization", "Bearer "+n.apiKey)
			req.Header.Set("X-Lazarus-Key", n.apiKey)
		}

		resp, err := n.client.Do(req)
		if err == nil {
			status := resp.StatusCode
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if status < 300 {
				return nil
			}
			bodySummary := strings.TrimSpace(string(errBody))
			if bodySummary != "" {
				lastErr = fmt.Errorf("webhook returned status %d: %s", status, bodySummary)
			} else {
				lastErr = fmt.Errorf("webhook returned status %d", status)
			}
			// Do not retry 4xx errors other than 429 Too Many Requests
			if status >= 400 && status < 500 && status != http.StatusTooManyRequests {
				return lastErr
			}
		} else {
			// Avoid leaking secret tokens embedded in webhook URLs (e.g. Telegram bot token).
			var ue *url.Error
			if errors.As(err, &ue) {
				lastErr = fmt.Errorf("send webhook to %s: %w", redactURL(n.url), ue.Err)
			} else {
				lastErr = fmt.Errorf("send webhook to %s: %w", redactURL(n.url), err)
			}
		}

		if attempt < maxAttempts {
			backoff := time.Duration(100*(1<<(attempt-1))) * time.Millisecond
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
	}
	return lastErr
}

func (n *Notifier) buildPayload(results []verify.Result) ([]byte, error) {
	switch n.format {
	case FormatDiscord:
		return json.Marshal(buildDiscord(results))
	case FormatTelegram:
		return json.Marshal(n.buildTelegram(results))
	case FormatTeams:
		return json.Marshal(buildTeams(results, n.dashboardURL))
	case FormatGeneric, FormatLazarus:
		return json.Marshal(buildGeneric(results))
	default: // Slack, and anything Slack-compatible (Mattermost, etc.)
		return json.Marshal(buildSlack(results, n.dashboardURL))
	}
}

type pagerDutyPayload struct {
	RoutingKey  string           `json:"routing_key"`
	DedupKey    string           `json:"dedup_key,omitempty"`
	EventAction string           `json:"event_action"`
	Payload     pagerDutyDetails `json:"payload"`
}

type pagerDutyDetails struct {
	Summary       string         `json:"summary"`
	Severity      string         `json:"severity"`
	Source        string         `json:"source"`
	Timestamp     string         `json:"timestamp"`
	CustomDetails map[string]any `json:"custom_details,omitempty"`
}

func (n *Notifier) buildPagerDuty(results []verify.Result) pagerDutyPayload {
	hasFailure := anyFailed(results)
	failedCount := 0
	for _, r := range results {
		if !r.Passed {
			failedCount++
		}
	}

	action := "trigger"
	severity := "critical"
	summary := fmt.Sprintf("Lazarus backup drill: %d target(s) failed", failedCount)
	if !hasFailure {
		if fb := len(fallbackResults(results)); fb > 0 {
			severity = "warning"
			summary = fmt.Sprintf("Lazarus backup drill: latest backup broken for %d target(s), restored from older fallback", fb)
		} else {
			action = "resolve"
			severity = "info"
			summary = fmt.Sprintf("Lazarus backup drill: all %d target(s) passed", len(results))
		}
	}

	routingKey := n.apiKey
	if routingKey == "" {
		parts := strings.Split(strings.TrimRight(n.url, "/"), "/")
		last := parts[len(parts)-1]
		if last != "enqueue" {
			routingKey = last
		}
	}

	host, _ := os.Hostname()
	if host == "" {
		host = "lazarus"
	}

	// The key leaves out the hostname: it changes with every Kubernetes pod,
	// and a new key could never resolve the incident the old one opened.
	targetNames := make([]string, 0, len(results))
	for _, r := range results {
		targetNames = append(targetNames, r.Target)
	}
	sort.Strings(targetNames)
	sum := sha256.Sum256([]byte(strings.Join(targetNames, "\x00")))
	dedupKey := "lazarus-" + hex.EncodeToString(sum[:12])

	return pagerDutyPayload{
		RoutingKey:  routingKey,
		DedupKey:    dedupKey,
		EventAction: action,
		Payload: pagerDutyDetails{
			Summary:   summary,
			Severity:  severity,
			Source:    host,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			CustomDetails: map[string]any{
				"total_targets": len(results),
				"failed":        failedCount,
				"results":       buildGeneric(results),
			},
		},
	}
}

type slackPayload struct {
	Text   string       `json:"text"`
	Blocks []slackBlock `json:"blocks,omitempty"`
}

type slackBlock struct {
	Type     string         `json:"type"`
	Text     *slackTextObj  `json:"text,omitempty"`
	Fields   []slackTextObj `json:"fields,omitempty"`
	Elements []slackElement `json:"elements,omitempty"`
}

type slackElement struct {
	Type  string        `json:"type"`
	Text  *slackTextObj `json:"text,omitempty"`
	URL   string        `json:"url,omitempty"`
	Value string        `json:"value,omitempty"`
	Style string        `json:"style,omitempty"`
}

type slackTextObj struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func sanitizeCodeBlock(s string) string {
	return strings.ReplaceAll(s, "```", "` ` `")
}

func escapeSlackMrkdwn(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func buildSlack(results []verify.Result, dashboardURL string) slackPayload {
	summaryText := FormatMessage(results)
	failed := anyFailed(results)

	headerText := "✅ Lazarus: All Database Restorations Passed"
	if failed {
		headerText = "🚨 Lazarus: Database Restoration Verification Failed"
	} else if len(fallbackResults(results)) > 0 {
		headerText = "⚠️ Lazarus: Latest Backup Broken, Restored From Fallback"
	}

	blocks := []slackBlock{
		{
			Type: "header",
			Text: &slackTextObj{Type: "plain_text", Text: headerText},
		},
		{
			Type: "section",
			Text: &slackTextObj{Type: "mrkdwn", Text: fmt.Sprintf("*Status Summary:*\n```\n%s\n```", truncate(sanitizeCodeBlock(summaryText)))},
		},
	}

	for _, r := range results {
		if !r.Passed && r.LogsTail != "" && len(blocks) < 48 {
			blocks = append(blocks, slackBlock{
				Type: "section",
				Text: &slackTextObj{
					Type: "mrkdwn",
					Text: fmt.Sprintf("*Container Logs Tail (%s):*\n```\n%s\n```", escapeSlackMrkdwn(r.Target), truncate(sanitizeCodeBlock(r.LogsTail))),
				},
			})
		}
	}

	if link := validDashboardURL(dashboardURL); link != "" {
		blocks = append(blocks, slackBlock{
			Type: "actions",
			Elements: []slackElement{
				{
					Type:  "button",
					Text:  &slackTextObj{Type: "plain_text", Text: "🌐 View Dashboard"},
					URL:   link,
					Style: "primary",
				},
			},
		})
	}

	return slackPayload{
		Text:   summaryText,
		Blocks: blocks,
	}
}

// validDashboardURL returns u when it is an absolute http(s) URL, else "".
// Slack rejects an entire message over a malformed button URL, so a bad
// value must drop the button rather than lose the alert.
func validDashboardURL(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	return u
}

type discordPayload struct {
	Content string         `json:"content"`
	Embeds  []discordEmbed `json:"embeds,omitempty"`
}

type discordEmbed struct {
	Title       string         `json:"title"`
	Description string         `json:"description,omitempty"`
	Color       int            `json:"color"`
	Fields      []discordField `json:"fields,omitempty"`
	Timestamp   string         `json:"timestamp,omitempty"`
}

type discordField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

func buildDiscord(results []verify.Result) discordPayload {
	summaryText := FormatMessage(results)
	failed := anyFailed(results)
	hasFallback := len(fallbackResults(results)) > 0

	color := 0x2ecc71 // green
	title := "✅ Lazarus: Restoration Drills Passed"
	if failed {
		color = 0xe74c3c // red
		title = "🚨 Lazarus: Restoration Drill Failed"
	} else if hasFallback {
		color = 0xf59e0b // amber
		title = "⚠️ Lazarus: Latest Backup Broken, Restored From Fallback"
	}

	desc := truncate(summaryText)
	// Discord enforces a 6000-character total cap across an embed's title,
	// description, and all field names/values (and at most 25 fields).
	const maxDiscordEmbedChars = 5800
	embedChars := utf8.RuneCountInString(title) + utf8.RuneCountInString(desc)

	var fields []discordField
	for _, r := range results {
		status := "🟢 PASS"
		val := fmt.Sprintf("Restored in %s", r.RestoreDuration.Truncate(time.Millisecond))
		if !r.Passed {
			status = "🔴 FAIL"
			val = fmt.Sprintf("Failed at [%s]: %v", r.Stage, r.Err)
		} else if r.FallbackUsed {
			status = "🟠 FALLBACK"
			val = fmt.Sprintf("Restored from older backup (RPO %s)", r.FallbackRPO.Round(time.Second))
		}
		field := discordField{
			Name:   truncateLimit(fmt.Sprintf("%s %s", status, r.Target), 256),
			Value:  truncateLimit(val, 1024),
			Inline: false,
		}
		fieldChars := utf8.RuneCountInString(field.Name) + utf8.RuneCountInString(field.Value)
		// Reserve one slot + 120 chars for the overflow summary field.
		if len(fields) >= 24 || embedChars+fieldChars+120 > maxDiscordEmbedChars {
			remaining := len(results) - len(fields)
			fields = append(fields, discordField{
				Name:  "Additional Targets",
				Value: fmt.Sprintf("... and %d more target(s)", remaining),
			})
			break
		}
		fields = append(fields, field)
		embedChars += fieldChars
	}

	embed := discordEmbed{
		Title:       title,
		Description: desc,
		Color:       color,
		Fields:      fields,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}

	return discordPayload{
		Content: truncate(summaryText),
		Embeds:  []discordEmbed{embed},
	}
}

type genericPayload struct {
	Passed    bool            `json:"passed"`
	Total     int             `json:"total"`
	Failed    int             `json:"failed"`
	Hostname  string          `json:"hostname,omitempty"`
	Timestamp string          `json:"timestamp"`
	Results   []genericResult `json:"results"`
}

type genericResult struct {
	Target            string         `json:"target"`
	Tags              []string       `json:"tags,omitempty"`
	Passed            bool           `json:"passed"`
	Stage             string         `json:"stage"`
	Error             string         `json:"error,omitempty"`
	BackupPath        string         `json:"backup_path,omitempty"`
	BackupSize        int64          `json:"backup_size,omitempty"`
	BackupSizeHuman   string         `json:"backup_size_human,omitempty"`
	BackupAge         string         `json:"backup_age,omitempty"`
	DurationMs        int64          `json:"duration_ms"`
	RestoreDurationMs int64          `json:"restore_duration_ms,omitempty"`
	SLARTOMs          int64          `json:"sla_rto_ms,omitempty"`
	Checks            []genericCheck `json:"checks,omitempty"`
	DebugHint         string         `json:"debug_hint,omitempty"`
	LogsTail          string         `json:"logs_tail,omitempty"`

	// Fields below feed the control plane's RPO, resource-profiling and
	// remediation views; they match server.InboundResult's JSON names.
	PeakMemoryBytes           int64               `json:"peak_memory_bytes,omitempty"`
	DiskFootprintBytes        int64               `json:"disk_footprint_bytes,omitempty"`
	IncrementalPatchesApplied []string            `json:"incremental_patches_applied,omitempty"`
	Remediation               *genericRemediation `json:"remediation,omitempty"`
	HasRPOCheck               bool                `json:"has_rpo_check,omitempty"`
	MaxRPOLagSec              float64             `json:"max_rpo_lag_seconds,omitempty"`
	RPOViolated               bool                `json:"rpo_violated,omitempty"`

	// A pass via fallback means the newest backup is broken, unless chaos
	// damaged a copy of it on purpose.
	FallbackUsed    bool    `json:"fallback_used,omitempty"`
	FallbackRPOSec  float64 `json:"fallback_rpo_seconds,omitempty"`
	FallbackMessage string  `json:"fallback_message,omitempty"`
	ChaosInjected   bool    `json:"chaos_injected,omitempty"`
}

type genericRemediation struct {
	Triggered  bool   `json:"triggered"`
	Command    string `json:"command"`
	Success    bool   `json:"success"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
	DurationMs int64  `json:"duration_ms"`
}

type genericCheck struct {
	Name       string  `json:"name"`
	Passed     bool    `json:"passed"`
	Value      int64   `json:"value"`
	Detail     string  `json:"detail,omitempty"`
	Reason     string  `json:"reason,omitempty"`
	IsRPOCheck bool    `json:"is_rpo_check,omitempty"`
	RPOLagSec  float64 `json:"rpo_lag_seconds,omitempty"`
}

func buildGeneric(results []verify.Result) genericPayload {
	host, _ := os.Hostname()
	payload := genericPayload{
		Total:     len(results),
		Passed:    !anyFailed(results),
		Hostname:  host,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}

	for _, r := range results {
		gr := genericResult{
			Target:            r.Target,
			Tags:              r.Tags,
			Passed:            r.Passed,
			Stage:             string(r.Stage),
			DurationMs:        r.Duration.Milliseconds(),
			RestoreDurationMs: r.RestoreDuration.Milliseconds(),
			SLARTOMs:          r.SLARTO.Milliseconds(),
			DebugHint:         r.DebugHint,
			LogsTail:          r.LogsTail,

			PeakMemoryBytes:           r.PeakMemoryBytes,
			DiskFootprintBytes:        r.DiskFootprintBytes,
			IncrementalPatchesApplied: r.IncrementalPatchesApplied,
			HasRPOCheck:               r.HasRPOCheck,
			MaxRPOLagSec:              r.MaxRPOLag.Seconds(),
			RPOViolated:               r.RPOViolated,

			FallbackUsed:    r.FallbackUsed,
			FallbackRPOSec:  r.FallbackRPO.Seconds(),
			FallbackMessage: r.FallbackMessage,
			ChaosInjected:   r.ChaosInjected,
		}
		if rem := r.Remediation; rem != nil {
			gr.Remediation = &genericRemediation{
				Triggered:  rem.Triggered,
				Command:    rem.Command,
				Success:    rem.Success,
				Output:     rem.Output,
				Error:      rem.Error,
				DurationMs: rem.Duration.Milliseconds(),
			}
		}
		if r.Err != nil {
			gr.Error = r.Err.Error()
		}
		if !r.Passed {
			payload.Failed++
		}
		if r.Backup != nil {
			gr.BackupPath = r.Backup.Path
			gr.BackupSize = r.Backup.Size
			gr.BackupSizeHuman = backup.HumanSize(r.Backup.Size)
			gr.BackupAge = r.Backup.Age(time.Now()).Round(time.Second).String()
		}
		for _, c := range r.Checks {
			detail := ""
			if c.Passed {
				detail = c.Summary()
			}
			gr.Checks = append(gr.Checks, genericCheck{
				Detail:     detail,
				Name:       c.Name,
				Passed:     c.Passed,
				Value:      c.Value,
				Reason:     c.Reason,
				IsRPOCheck: c.IsRPOCheck,
				RPOLagSec:  c.RPOLag.Seconds(),
			})
		}
		payload.Results = append(payload.Results, gr)
	}
	return payload
}

type telegramPayload struct {
	ChatID    string `json:"chat_id,omitempty"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
}

func (n *Notifier) buildTelegram(results []verify.Result) telegramPayload {
	failed := anyFailed(results)
	header := "<b>✅ Lazarus: All Restorations Passed</b>"
	if failed {
		header = "<b>🚨 Lazarus: Restoration Drill Failed</b>"
	} else if len(fallbackResults(results)) > 0 {
		header = "<b>⚠️ Lazarus: Latest Backup Broken, Restored From Fallback</b>"
	}
	// Escape and enforce Telegram's 4096-char limit on the escaped output so
	// expanding &/< /> never overflows the limit or splits an HTML entity.
	escapedSummary := htmlEscapeTruncate(FormatMessage(results), 3800)
	text := fmt.Sprintf("%s\n\n<pre>%s</pre>", header, escapedSummary)

	var chatID string
	if u, err := url.Parse(n.url); err == nil {
		chatID = u.Query().Get("chat_id")
	}

	return telegramPayload{
		ChatID:    chatID,
		Text:      text,
		ParseMode: "HTML",
	}
}

type teamsPayload struct {
	Type            string         `json:"@type"`
	Context         string         `json:"@context"`
	ThemeColor      string         `json:"themeColor"`
	Summary         string         `json:"summary"`
	Title           string         `json:"title"`
	Sections        []teamsSection `json:"sections"`
	PotentialAction []teamsAction  `json:"potentialAction,omitempty"`
}

type teamsAction struct {
	Type    string              `json:"@type"`
	Name    string              `json:"name"`
	Targets []teamsActionTarget `json:"targets,omitempty"`
}

type teamsActionTarget struct {
	OS  string `json:"os"`
	URI string `json:"uri"`
}

type teamsSection struct {
	ActivityTitle string `json:"activityTitle,omitempty"`
	Text          string `json:"text"`
}

func buildTeams(results []verify.Result, dashboardURL string) teamsPayload {
	failed := anyFailed(results)
	themeColor := "2ecc71" // green
	title := "✅ Lazarus: All Restorations Passed"
	if failed {
		themeColor = "e74c3c" // red
		title = "🚨 Lazarus: Restoration Drill Failed"
	} else if len(fallbackResults(results)) > 0 {
		themeColor = "f59e0b" // amber
		title = "⚠️ Lazarus: Latest Backup Broken, Restored From Fallback"
	}
	summaryText := FormatMessage(results)

	sections := []teamsSection{
		{
			ActivityTitle: "Restoration Drill Summary",
			Text:          fmt.Sprintf("```\n%s\n```", truncate(sanitizeCodeBlock(summaryText))),
		},
	}

	for _, r := range results {
		if !r.Passed && r.LogsTail != "" {
			sections = append(sections, teamsSection{
				ActivityTitle: fmt.Sprintf("Container Logs Tail: %s", r.Target),
				Text:          fmt.Sprintf("```\n%s\n```", truncate(sanitizeCodeBlock(r.LogsTail))),
			})
		}
	}

	var actions []teamsAction
	if link := validDashboardURL(dashboardURL); link != "" {
		actions = []teamsAction{
			{
				Type: "OpenUri",
				Name: "🌐 View Dashboard",
				Targets: []teamsActionTarget{
					{OS: "default", URI: link},
				},
			},
		}
	}

	return teamsPayload{
		Type:            "MessageCard",
		Context:         "http://schema.org/extensions",
		ThemeColor:      themeColor,
		Summary:         title,
		Title:           title,
		Sections:        sections,
		PotentialAction: actions,
	}
}

func htmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func htmlEscapeTruncate(s string, maxChars int) string {
	escaped := htmlEscape(s)
	if utf8.RuneCountInString(escaped) <= maxChars {
		return escaped
	}
	suffixRunes := utf8.RuneCountInString(truncateSuffix)
	budget := maxChars - suffixRunes
	if budget < 0 {
		budget = 0
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		var piece string
		switch r {
		case '&':
			piece = "&amp;"
		case '<':
			piece = "&lt;"
		case '>':
			piece = "&gt;"
		default:
			piece = string(r)
		}
		pieceRunes := utf8.RuneCountInString(piece)
		if count+pieceRunes > budget {
			break
		}
		b.WriteString(piece)
		count += pieceRunes
	}
	b.WriteString(truncateSuffix)
	return b.String()
}

// FormatMessage builds the human-readable summary sent to chat webhooks.
func FormatMessage(results []verify.Result) string {
	var b strings.Builder

	failed := failedResults(results)
	if len(failed) == 0 {
		fmt.Fprintf(&b, "✅ *Lazarus*: %d backup(s) verified restorable", len(results))
		for _, r := range results {
			fmt.Fprintf(&b, "\n• %s", r.Target)
		}
		writeFallbackNotes(&b, results)
		return truncate(b.String())
	}

	fmt.Fprintf(&b, "🔴 *Lazarus*: %d of %d backup(s) failed verification", len(failed), len(results))
	for _, r := range failed {
		fmt.Fprintf(&b, "\n• *%s* failed at `%s`", r.Target, r.Stage)
		if r.Err != nil {
			fmt.Fprintf(&b, "\n  %s", firstLine(r.Err.Error()))
		}
		if r.Backup != nil {
			fmt.Fprintf(&b, "\n  backup: `%s`", r.Backup.Path)
		}
	}
	writeFallbackNotes(&b, results)
	return truncate(b.String())
}

// writeFallbackNotes lists targets that only passed by restoring an older
// backup, with the data loss (RPO) that recovery would really cost.
func writeFallbackNotes(b *strings.Builder, results []verify.Result) {
	fb := fallbackResults(results)
	if len(fb) == 0 {
		return
	}
	fmt.Fprintf(b, "\n⚠️ %d target(s) passed only via an older backup — the latest backup is broken:", len(fb))
	for _, r := range fb {
		fmt.Fprintf(b, "\n• *%s* restored from fallback (RPO %s)", r.Target, r.FallbackRPO.Round(time.Second))
		if r.FallbackBackup != nil {
			fmt.Fprintf(b, "\n  backup: `%s`", r.FallbackBackup.Path)
		}
	}
}

func fallbackResults(results []verify.Result) []verify.Result {
	var out []verify.Result
	for _, r := range results {
		if r.Passed && r.FallbackUsed {
			out = append(out, r)
		}
	}
	return out
}

func failedResults(results []verify.Result) []verify.Result {
	var failed []verify.Result
	for _, r := range results {
		if !r.Passed {
			failed = append(failed, r)
		}
	}
	return failed
}

func anyFailed(results []verify.Result) bool {
	return len(failedResults(results)) > 0
}

// firstLine keeps a multi-line database error from dominating the message;
// the full text is still in the command's own output.
func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}

const truncateSuffix = "… (truncated)"

func truncate(s string) string {
	return truncateLimit(s, maxMessageLen)
}

func truncateLimit(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes - len(truncateSuffix)
	if cut < 0 {
		cut = 0
	}
	// Back off to the nearest rune boundary so a multi-byte character
	// (Chinese text, an emoji) straddling the cutoff isn't split in half —
	// that would leave an invalid UTF-8 byte sequence in the JSON payload.
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncateSuffix
}

func validateSMTPHeader(label, val string) error {
	if strings.ContainsAny(val, "\r\n") {
		return fmt.Errorf("smtp %s must not contain CR/LF characters", label)
	}
	return nil
}

func sendMailContext(ctx context.Context, addr, host string, auth smtp.Auth, from string, to []string, msg []byte) error {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stop()
	defer conn.Close()

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host}); err != nil {
			return err
		}
	}
	if auth != nil {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(auth); err != nil {
				return err
			}
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}
	wc, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func (n *Notifier) sendEmail(ctx context.Context, results []verify.Result) error {
	if n.smtp == nil {
		return fmt.Errorf("smtp configuration is missing")
	}
	if n.smtp.Host == "" {
		return fmt.Errorf("smtp host is required")
	}
	if len(n.smtp.To) == 0 {
		return fmt.Errorf("smtp recipients (to) cannot be empty")
	}

	port := n.smtp.Port
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(n.smtp.Host, strconv.Itoa(port))

	var auth smtp.Auth
	if n.smtp.Username != "" && n.smtp.Password != "" {
		auth = smtp.PlainAuth("", n.smtp.Username, n.smtp.Password, n.smtp.Host)
	}

	failed := anyFailed(results)
	subject := "[Lazarus] ✅ All Database Restorations Passed"
	if failed {
		failedCount := len(failedResults(results))
		subject = fmt.Sprintf("[Lazarus] 🚨 %d/%d Database Restorations FAILED", failedCount, len(results))
	} else if fb := len(fallbackResults(results)); fb > 0 {
		subject = fmt.Sprintf("[Lazarus] ⚠️ %d Database(s) Restored via Older Fallback", fb)
	}

	from := n.smtp.From
	if from == "" {
		from = "lazarus@localhost"
	}

	if err := validateSMTPHeader("from", from); err != nil {
		return err
	}
	for _, rcpt := range n.smtp.To {
		if err := validateSMTPHeader("recipient", rcpt); err != nil {
			return err
		}
	}
	if err := validateSMTPHeader("subject", subject); err != nil {
		return err
	}

	htmlBody := buildHTMLReport(results)

	var msg bytes.Buffer
	msg.WriteString(fmt.Sprintf("From: %s\r\n", from))
	msg.WriteString(fmt.Sprintf("To: %s\r\n", strings.Join(n.smtp.To, ", ")))
	msg.WriteString(fmt.Sprintf("Subject: %s\r\n", subject))
	msg.WriteString(fmt.Sprintf("Date: %s\r\n", time.Now().Format(time.RFC1123Z)))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	msg.WriteString("\r\n")
	msg.WriteString(htmlBody)

	if n.smtpSender != nil {
		if err := n.smtpSender(addr, auth, from, n.smtp.To, msg.Bytes()); err != nil {
			return fmt.Errorf("smtp send failed: %w", err)
		}
		return nil
	}

	if err := sendMailContext(ctx, addr, n.smtp.Host, auth, from, n.smtp.To, msg.Bytes()); err != nil {
		return fmt.Errorf("smtp send failed: %w", err)
	}
	return nil
}

func buildHTMLReport(results []verify.Result) string {
	failed := anyFailed(results)
	total := len(results)
	failedCount := len(failedResults(results))
	passedCount := total - failedCount
	fbCount := len(fallbackResults(results))

	headerBg := "#10b981" // emerald green
	headerText := "All Database Restorations Passed"
	if failed {
		headerBg = "#ef4444" // red
		headerText = fmt.Sprintf("%d of %d Restorations Failed", failedCount, total)
	} else if fbCount > 0 {
		headerBg = "#d97706" // amber
		headerText = fmt.Sprintf("%d Target(s) Recovered via Older Fallback", fbCount)
	}

	host, _ := os.Hostname()
	if host == "" {
		host = "lazarus"
	}

	var b strings.Builder
	b.WriteString("<!DOCTYPE html><html><head><meta charset=\"utf-8\"><title>Lazarus Drill Report</title></head>")
	b.WriteString("<body style=\"margin:0;padding:24px;background-color:#f8fafc;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;color:#1e293b;\">")
	b.WriteString("<div style=\"max-width:680px;margin:0 auto;background:#ffffff;border-radius:8px;overflow:hidden;box-shadow:0 2px 8px rgba(0,0,0,0.06);border:1px solid #e2e8f0;\">")

	// Header Banner
	fmt.Fprintf(&b, "<div style=\"background-color:%s;color:#ffffff;padding:24px 28px;\">", headerBg)
	fmt.Fprintf(&b, "<h1 style=\"margin:0 0 6px 0;font-size:20px;font-weight:700;\">%s</h1>", headerText)
	fmt.Fprintf(&b, "<p style=\"margin:0;font-size:13px;opacity:0.9;\">Host: %s &bull; Time: %s</p>", htmlEscape(host), time.Now().UTC().Format(time.RFC3339))
	b.WriteString("</div>")

	// Metric Cards
	b.WriteString("<div style=\"padding:20px 28px;border-bottom:1px solid #f1f5f9;background:#f8fafc;display:flex;gap:12px;\">")
	fmt.Fprintf(&b, "<span style=\"display:inline-block;padding:6px 12px;background:#e2e8f0;border-radius:6px;font-size:13px;font-weight:600;margin-right:8px;\">Total: %d</span>", total)
	fmt.Fprintf(&b, "<span style=\"display:inline-block;padding:6px 12px;background:#dcfce7;color:#166534;border-radius:6px;font-size:13px;font-weight:600;margin-right:8px;\">Passed: %d</span>", passedCount)
	if failedCount > 0 {
		fmt.Fprintf(&b, "<span style=\"display:inline-block;padding:6px 12px;background:#fee2e2;color:#991b1b;border-radius:6px;font-size:13px;font-weight:600;\">Failed: %d</span>", failedCount)
	}
	b.WriteString("</div>")

	// Target Items
	b.WriteString("<div style=\"padding:24px 28px;\">")
	for _, r := range results {
		borderColor := "#e2e8f0"
		badgeBg := "#dcfce7"
		badgeColor := "#166534"
		badgeText := "PASSED"
		if !r.Passed {
			borderColor = "#fecaca"
			badgeBg = "#fee2e2"
			badgeColor = "#991b1b"
			badgeText = "FAILED"
		} else if r.FallbackUsed {
			borderColor = "#fde68a"
			badgeBg = "#fef3c7"
			badgeColor = "#92400e"
			badgeText = "FALLBACK"
		}

		fmt.Fprintf(&b, "<div style=\"border:1px solid %s;border-radius:6px;padding:16px;margin-bottom:16px;\">", borderColor)
		b.WriteString("<div style=\"display:flex;align-items:center;margin-bottom:8px;\">")
		fmt.Fprintf(&b, "<strong style=\"font-size:15px;color:#0f172a;\">%s</strong>", htmlEscape(r.Target))
		fmt.Fprintf(&b, "<span style=\"margin-left:auto;background:%s;color:%s;font-size:11px;font-weight:700;padding:3px 8px;border-radius:4px;\">%s</span>", badgeBg, badgeColor, badgeText)
		b.WriteString("</div>")

		// Tags
		if len(r.Tags) > 0 {
			b.WriteString("<div style=\"margin-bottom:8px;\">")
			for _, tag := range r.Tags {
				fmt.Fprintf(&b, "<span style=\"background:#e0f2fe;color:#0369a1;font-size:11px;padding:2px 6px;border-radius:3px;margin-right:4px;\">#%s</span>", htmlEscape(tag))
			}
			b.WriteString("</div>")
		}

		// Details
		b.WriteString("<div style=\"font-size:13px;color:#475569;line-height:1.6;\">")
		if r.Backup != nil {
			fmt.Fprintf(&b, "<div>&bull; Backup: <code>%s</code> (%s, %s ago)</div>", htmlEscape(r.Backup.Path), backup.HumanSize(r.Backup.Size), r.Backup.Age(time.Now()).Round(time.Second).String())
		}
		fmt.Fprintf(&b, "<div>&bull; Restore Time: %s (Total: %s)</div>", r.RestoreDuration.Truncate(time.Millisecond), r.Duration.Truncate(time.Millisecond))
		if r.Passed && r.FallbackUsed {
			fmt.Fprintf(&b, "<div style=\"color:#92400e;margin-top:4px;\">&bull; Fallback: latest backup failed, restored older backup (RPO %s)</div>", htmlEscape(r.FallbackRPO.Round(time.Second).String()))
		}
		if !r.Passed {
			errMsg := "verification failed"
			if r.Err != nil {
				errMsg = r.Err.Error()
			}
			fmt.Fprintf(&b, "<div style=\"color:#b91c1c;margin-top:4px;\">&bull; Stage: <strong>%s</strong> &mdash; %s</div>", htmlEscape(string(r.Stage)), htmlEscape(errMsg))
			if r.DebugHint != "" {
				fmt.Fprintf(&b, "<div style=\"background:#fff1f2;padding:6px 10px;border-radius:4px;color:#9f1239;font-size:12px;margin-top:4px;\">💡 Hint: %s</div>", htmlEscape(r.DebugHint))
			}
		}

		if len(r.Checks) > 0 {
			b.WriteString("<div style=\"margin-top:6px;font-size:12px;\">Checks: ")
			for _, c := range r.Checks {
				checkIcon := "✅"
				if !c.Passed {
					checkIcon = "❌"
				}
				fmt.Fprintf(&b, "<span style=\"margin-right:8px;\">%s %s</span>", checkIcon, htmlEscape(c.Name))
			}
			b.WriteString("</div>")
		}

		b.WriteString("</div>") // details
		b.WriteString("</div>") // card
	}
	b.WriteString("</div>") // target list

	// Footer
	b.WriteString("<div style=\"padding:16px 28px;background:#f8fafc;border-top:1px solid #f1f5f9;font-size:12px;color:#94a3b8;text-align:center;\">")
	b.WriteString("Generated by <a href=\"https://github.com/qscgy5713/Lazarus\" style=\"color:#64748b;text-decoration:none;font-weight:600;\">Lazarus</a> Backup Verification Runner")
	b.WriteString("</div>")

	b.WriteString("</div></body></html>")
	return b.String()
}
