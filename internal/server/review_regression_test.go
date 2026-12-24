package server

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func reportAt(at time.Time, r InboundResult) InboundReport {
	return InboundReport{Timestamp: at.UTC().Format(time.RFC3339), Results: []InboundResult{r}}
}

func TestFutureReportDoesNotFreezeTarget(t *testing.T) {
	st := NewStore("", time.Hour)
	st.RecordReport(reportAt(time.Now().AddDate(1, 0, 0), InboundResult{Target: "db", Passed: true}))
	if at := st.GetTargets()[0].LastDrilledAt; at.After(time.Now()) {
		t.Fatalf("LastDrilledAt = %s, want it clamped to now", at)
	}
	st.RecordReport(reportAt(time.Now().Add(2*time.Second), InboundResult{Target: "db", Passed: false, Stage: "restore"}))
	if got := st.GetTargets()[0].Status; got != StatusFailed {
		t.Errorf("status = %s, want failed", got)
	}
}

func TestLoadRepairsFutureTimestamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	body := `{"targets":[null,{"name":"db","status":"healthy","last_drilled_at":"2099-01-01T00:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if at := NewStore(path, time.Hour).GetTargets()[0].LastDrilledAt; at.After(time.Now()) {
		t.Errorf("LastDrilledAt = %s, want it repaired", at)
	}
}

func TestUnreadableStateIsNeverOverwritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	path := filepath.Join(t.TempDir(), "state.json")
	NewStore(path, time.Hour).RecordReport(InboundReport{Results: []InboundResult{{Target: "old", Passed: true}}})
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}

	srv := New(Config{Addr: "127.0.0.1:0", StateFile: path})
	defer srv.Shutdown(t.Context())
	if err := srv.ListenAndServe(); err == nil || !strings.Contains(err.Error(), "could not read state file") {
		t.Fatalf("ListenAndServe() = %v, want a state file error", err)
	}
	srv.store.RecordReport(InboundReport{Results: []InboundResult{{Target: "new", Passed: true}}})

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	targets := NewStore(path, time.Hour).GetTargets()
	if len(targets) != 1 || targets[0].Name != "old" {
		t.Errorf("history was overwritten: %+v", targets)
	}
}

func TestFailedLoginsCannotEvictAuditTrail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st := NewStore(path, time.Hour)
	st.RecordAudit(Principal{Name: "alice", Role: RoleAdmin}, "mute", "db", "", "")
	for range maxLoginFailures + 50 {
		st.RecordAudit(Principal{Name: "unknown"}, auditLoginFailed, "", "", "")
	}
	st.FlushIfDirty()
	events := NewStore(path, time.Hour).GetAuditEvents(0)
	if len(events) != maxLoginFailures+1 {
		t.Errorf("%d events persisted, want %d", len(events), maxLoginFailures+1)
	}
	if last := events[len(events)-1]; last.Actor != "alice" {
		t.Errorf("oldest event = %+v, want alice's mute", last)
	}
}

func TestFallbackPassIsDegradedNotHealthy(t *testing.T) {
	srv := New(Config{})
	defer srv.Shutdown(t.Context())
	fallback := InboundResult{Target: "db", Passed: true, FallbackUsed: true, FallbackRPOSec: 3600, FallbackMessage: "latest is broken"}
	chaos := fallback
	chaos.Target, chaos.ChaosInjected = "chaos-db", true
	srv.store.RecordReport(InboundReport{Results: []InboundResult{fallback, chaos}})

	status := map[string]*TargetRecord{}
	for _, rec := range srv.store.GetTargets() {
		status[rec.Name] = rec
	}
	if rec := status["db"]; rec.Status != StatusDegraded || rec.SLAPassed || rec.FallbackMessage == "" {
		t.Errorf("fallback pass recorded as %+v", rec)
	}
	if rec := status["chaos-db"]; rec.Status != StatusHealthy {
		t.Errorf("chaos drill status = %s, want healthy", rec.Status)
	}
	if sum := srv.store.GetSummary(); sum.Degraded != 1 || sum.Healthy != 1 || sum.SLAPercentage != 50 {
		t.Errorf("summary = %+v", sum)
	}
	pdf := httptest.NewRecorder()
	srv.Handler().ServeHTTP(pdf, httptest.NewRequest("GET", "/api/v1/export/certificate.pdf", nil))
	if body := pdf.Body.String(); !strings.Contains(body, "(FALLBACK)") || !strings.Contains(body, "(NON-COMPLIANT)") {
		t.Error("certificate must not present a fallback pass as compliant")
	}
	// A later clean pass clears it.
	srv.store.RecordReport(InboundReport{Results: []InboundResult{{Target: "db", Passed: true}}})
	if rec := srv.store.GetTargets()[1]; rec.Status != StatusHealthy || rec.FallbackUsed {
		t.Errorf("after recovery: %+v", rec)
	}
}

func TestLongGoneWorkersArePruned(t *testing.T) {
	st := NewStore("", 0)
	st.RegisterWorker(WorkerRecord{ID: "gone"})
	st.RegisterWorker(WorkerRecord{ID: "offline"})
	st.workers["gone"].LastHeartbeat = time.Now().Add(-workerRetention - time.Minute)
	st.workers["offline"].LastHeartbeat = time.Now().Add(-time.Hour)
	if got := st.GetWorkers(); len(got) != 1 || got[0].ID != "offline" {
		t.Errorf("workers = %+v, want only the recently offline one", got)
	}
}

func TestDashboardIsSelfContained(t *testing.T) {
	srv := New(Config{})
	defer srv.Shutdown(t.Context())
	page := httptest.NewRecorder()
	srv.Handler().ServeHTTP(page, httptest.NewRequest("GET", "/", nil))
	if m := regexp.MustCompile(`(?:src|href)="https?://[^"]*"`).FindString(page.Body.String()); m != "" {
		t.Errorf("dashboard loads an external resource: %s", m)
	}
	if !strings.Contains(page.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Error("missing Content-Security-Policy")
	}
	css := httptest.NewRecorder()
	srv.Handler().ServeHTTP(css, httptest.NewRequest("GET", "/assets/app.css", nil))
	if ct := css.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("app.css Content-Type = %q", ct)
	}
	// Classes added to index.html need `make ui-css`.
	for _, class := range []string{`.bg-amber-950\/50`, ".text-amber-300", ".grid-cols-2", ".bg-slate-950"} {
		if !strings.Contains(css.Body.String(), class) {
			t.Errorf("app.css lacks %s", class)
		}
	}
}

// A file flooded by an older version must recover on load; otherwise every
// new event would still push out a real one.
func TestLoadTrimsFloodedAuditLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := time.Now().UTC()
	st := persistedState{Audit: []AuditEvent{{Time: now, Action: "mute", Actor: "alice"}}}
	for range maxAudit - 1 {
		st.Audit = append(st.Audit, AuditEvent{Time: now, Action: auditLoginFailed})
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStore(path, time.Hour)
	s.RecordAudit(Principal{Name: "bob"}, "mute", "db", "", "")
	events := s.GetAuditEvents(0)
	if len(events) != maxLoginFailures+2 || events[len(events)-1].Actor != "alice" {
		t.Errorf("%d events, oldest %+v; want alice's kept", len(events), events[len(events)-1])
	}
}

func TestFailedSaveIsRetried(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "sub")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil { // a file where the directory should be
		t.Fatal(err)
	}
	s := NewStore("", time.Hour)
	s.filePath = filepath.Join(blocker, "state.json")
	s.RecordReport(InboundReport{Results: []InboundResult{{Target: "db", Passed: true}}})
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	s.FlushIfDirty()
	if _, err := os.Stat(s.filePath); err != nil {
		t.Errorf("state was not written after the disk recovered: %v", err)
	}
}
