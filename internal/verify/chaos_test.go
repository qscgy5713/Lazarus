package verify

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"lazarus/internal/config"
	"lazarus/internal/restore"
	"lazarus/internal/state"
)

func TestCreateCorruptedBackupCopy(t *testing.T) {
	dir := t.TempDir()
	origPath := filepath.Join(dir, "test.sql")
	originalData := []byte("CREATE TABLE users (id int); INSERT INTO users VALUES (1);")
	if err := os.WriteFile(origPath, originalData, 0o644); err != nil {
		t.Fatal(err)
	}

	corruptPath, cleanup, err := createCorruptedBackupCopy(origPath, 16, false)
	if err != nil {
		t.Fatalf("createCorruptedBackupCopy failed: %v", err)
	}
	defer cleanup()

	if filepath.Dir(corruptPath) == dir {
		t.Fatalf("corrupted copy %q must not be created inside production backup dir %q", corruptPath, dir)
	}

	// Ensure original file is untouched
	readOrig, err := os.ReadFile(origPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(readOrig) != string(originalData) {
		t.Fatalf("original file was modified!")
	}

	// Verify corrupted file is different
	readCorrupt, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(readCorrupt) == string(originalData) {
		t.Fatalf("corrupted file should differ from original")
	}
	if len(readCorrupt) != len(originalData) {
		t.Fatalf("expected same length, got %d vs %d", len(readCorrupt), len(originalData))
	}
}

func TestChaosDrillSucceedsWithFallback(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()

	// Create older valid backup (1 hour ago)
	oldPath := sqliteBackup(t, dir, "backup_2026-01-01.db", 5)
	oldTime := time.Now().Add(-1 * time.Hour)
	if err := os.Chtimes(oldPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Create newer valid backup (now)
	newPath := sqliteBackup(t, dir, "backup_2026-01-02.db", 10)
	newTime := time.Now()
	if err := os.Chtimes(newPath, newTime, newTime); err != nil {
		t.Fatal(err)
	}

	origNewData, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}

	target := config.Target{
		Name:              "chaos-fallback-test",
		Engine:            config.EngineSQLite,
		Path:              filepath.Join(dir, "backup_*.db"),
		FallbackOnFailure: true,
		MaxFallbackDepth:  2,
		Chaos: config.ChaosConfig{
			Enabled:      true,
			CorruptBytes: 64,
		},
		Checks: []config.Check{
			{Name: "users exist", SQL: "SELECT count(*) FROM users", Min: int64ptr(1)},
		},
	}

	res := Run(context.Background(), target, 0, false, false, "")

	// 1. Overall verification should pass because fallback rescued it
	if !res.Passed {
		t.Fatalf("expected run to pass with chaos fallback, got err: %v", res.Err)
	}

	// 2. Chaos assertions
	if !res.ChaosInjected {
		t.Error("expected ChaosInjected to be true")
	}
	if !res.ChaosPassed {
		t.Errorf("expected ChaosPassed to be true, message: %s", res.ChaosMessage)
	}
	if !strings.Contains(res.ChaosMessage, "simulated corruption") {
		t.Errorf("expected ChaosMessage to mention simulated corruption, got %q", res.ChaosMessage)
	}

	// 3. Fallback assertions
	if !res.FallbackUsed {
		t.Error("expected FallbackUsed to be true")
	}
	if res.FallbackBackup == nil || filepath.Base(res.FallbackBackup.Path) != "backup_2026-01-01.db" {
		t.Errorf("expected fallback to backup_2026-01-01.db, got %v", res.FallbackBackup)
	}

	// 4. Original newest backup file must remain intact
	currentNewData, err := os.ReadFile(newPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(origNewData) != string(currentNewData) {
		t.Error("newPath file was altered on disk; chaos must use a temporary copy")
	}
}

// runChaosOutcome runs a chaos drill against a fake docker whose database
// accepts anything, so the corruption can't be noticed.
func runChaosOutcome(t *testing.T) Result {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script as docker")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\ncat >/dev/null\necho 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	dump := filepath.Join(dir, "d.sql")
	if err := os.WriteFile(dump, []byte(strings.Repeat("INSERT INTO t VALUES (1);\n", 50)), 0o600); err != nil {
		t.Fatal(err)
	}
	target := config.Target{Name: "db", Engine: config.EnginePostgres, Image: "postgres:16", Path: dump}
	target.Chaos.Enabled = true
	return Run(context.Background(), target, 0, false, false, "")
}

// Corruption nobody notices is the exact failure a chaos drill looks for.
func TestChaosFailsWhenCorruptionGoesUnnoticed(t *testing.T) {
	res := runChaosOutcome(t)
	if res.Passed || res.Stage != StageChaos || res.ChaosPassed || res.Err == nil {
		t.Errorf("unnoticed corruption: passed=%v stage=%s chaosPassed=%v err=%v", res.Passed, res.Stage, res.ChaosPassed, res.Err)
	}
}

func TestCorruptMiddleSparesDumpHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.sql")
	data := []byte(strings.Repeat("-- header comment\n", 20) + strings.Repeat("INSERT INTO t VALUES (1);\n", 100))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, cleanup, err := createCorruptedBackupCopy(path, 64, true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(got[:360]) != string(data[:360]) {
		t.Error("corruption landed in the comment header, where it has no effect")
	}
	if string(got) == string(data) {
		t.Error("nothing was corrupted")
	}
}

func TestIncrementalPatchesOlderThanBaseAreSkipped(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	base := sqliteBackup(t, dir, "base.db", 1)
	now := time.Now()
	stamp := func(p string, at time.Time) {
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	stamp(base, now.Add(-time.Hour))
	for name, at := range map[string]time.Time{
		"0-old.sql": now.Add(-2 * time.Hour), // already part of the base
		"1-a.sql":   now, "2-b.sql": now,     // same mtime: order comes from the name
	} {
		sql := map[string]string{"0-old.sql": "THIS WOULD FAIL;", "1-a.sql": "CREATE TABLE p(x);", "2-b.sql": "INSERT INTO p VALUES (1);"}[name]
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(sql), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp(p, at)
	}
	res := Run(context.Background(), config.Target{
		Name: "db", Engine: config.EngineSQLite, Path: base,
		IncrementalPatches: []string{filepath.Join(dir, "*.sql")},
		Checks:             []config.Check{{Name: "patched", SQL: "SELECT count(*) FROM p", Min: int64ptr(1)}},
	}, 0, false, false, "")
	if !res.Passed {
		t.Fatalf("Run failed: %v", res.Err)
	}
	if len(res.IncrementalPatchesApplied) != 2 || len(res.IncrementalPatchesSkipped) != 1 {
		t.Errorf("applied %v, skipped %v", res.IncrementalPatchesApplied, res.IncrementalPatchesSkipped)
	}
}

// Success may come in just as the daemon is told to stop; it must still count.
func TestInterruptedRunsDoNotOverwriteLastRun(t *testing.T) {
	requireSQLite(t)
	target := config.Target{Name: "db", Engine: config.EngineSQLite, Path: sqliteBackup(t, t.TempDir(), "b.db", 1)}
	st, err := state.Load(filepath.Join(t.TempDir(), "none.json"))
	if err != nil {
		t.Fatal(err)
	}
	RunAllWithProgress(context.Background(), []config.Target{target}, st, 1, false, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	RunAllWithProgress(ctx, []config.Target{target}, st, 1, false, "", nil)
	if ts, _ := st.Get("db"); ts.LastRun == nil || !ts.LastRun.Passed {
		t.Errorf("LastRun = %+v, want the finished pass", ts.LastRun)
	}
}

func TestEmptyBackupFailsAndMissingChecksWarn(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.db")
	if out, err := exec.Command("sqlite3", empty, "CREATE TABLE t(x); DROP TABLE t;").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
	res := Run(context.Background(), config.Target{Name: "e", Engine: config.EngineSQLite, Path: empty}, 0, false, false, "")
	if res.Passed || res.Stage != StageRestore || !errors.Is(res.Err, restore.ErrEmpty) {
		t.Errorf("empty backup: passed=%v stage=%s err=%v", res.Passed, res.Stage, res.Err)
	}
	res = Run(context.Background(), config.Target{Name: "n", Engine: config.EngineSQLite, Path: sqliteBackup(t, dir, "ok.db", 1)}, 0, false, false, "")
	if !res.Passed || len(res.Warnings) != 1 {
		t.Errorf("no checks: passed=%v warnings=%v err=%v", res.Passed, res.Warnings, res.Err)
	}
}
