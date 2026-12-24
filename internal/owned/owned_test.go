package owned

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("go", "version")
	if err := cmd.Run(); err != nil {
		t.Skip("cannot spawn a helper process")
	}
	return cmd.Process.Pid
}

func TestExpired(t *testing.T) {
	const maxAge = 2 * time.Hour
	dead := deadPID(t)
	for _, tc := range []struct {
		name string
		host string
		pid  int
		age  time.Duration
		want bool
	}{
		{"dead owner past maxAge", HostID(), dead, 3 * time.Hour, true},
		{"dead owner, recent", HostID(), dead, time.Hour, false},
		{"live owner past maxAge", HostID(), os.Getppid(), 3 * time.Hour, false},
		{"previous process with our PID", HostID(), os.Getpid(), 3 * time.Hour, true},
		{"other host past maxAge", "ffffffff", dead, 3 * time.Hour, false},
		{"other host, ancient", "ffffffff", dead, 25 * time.Hour, true},
	} {
		if got := Expired(tc.host, tc.pid, tc.age, maxAge); got != tc.want {
			t.Errorf("%s: Expired = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReapTempSparesLiveAndKeptDirs(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	old := time.Now().Add(-3 * time.Hour)
	age := func(p string) {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var live []string
	for _, kind := range []string{"sqlite", "redis", "decrypt", "decrypt-age", "chaos"} {
		dir, err := MkdirTemp(kind)
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, dir)
	}
	processStart = time.Now().Add(-4 * time.Hour) // this process created it
	t.Cleanup(func() { processStart = time.Now() })
	for _, dir := range live {
		age(dir)
	}
	kept, err := MkdirTemp("sqlite")
	if err != nil {
		t.Fatal(err)
	}
	kept = Keep(kept)
	age(kept)
	legacy := filepath.Join(os.TempDir(), "lazarus-decrypt-123")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	age(legacy)
	unrelated := filepath.Join(os.TempDir(), "lazarus-demo-abc")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	age(unrelated)

	ReapTemp(2 * time.Hour)

	for _, p := range append(live, kept, unrelated) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was reaped", filepath.Base(p))
		}
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Error("orphaned decrypt dir (plaintext) was not reaped")
	}
}
