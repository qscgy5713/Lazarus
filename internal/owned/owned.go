// Package owned ties disposable resources (temp directories, sandbox
// containers) to the process that created them, so the orphan reaper can tell
// leftovers of a crashed run from something another process is still using.
package owned

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// UnknownOwnerMaxAge applies when the owner can't be proven dead: it runs on
// another host (or in another container), or its PID is in use.
const UnknownOwnerMaxAge = 24 * time.Hour

var processStart = time.Now()

// HostID identifies this host (or container) without leaking its name. PIDs
// only mean something within one PID namespace, and containers can share a
// hostname, so on Linux the namespace is part of the identity.
func HostID() string {
	h, _ := os.Hostname()
	ns, _ := os.Readlink("/proc/self/ns/pid")
	sum := sha256.Sum256([]byte(h + "\x00" + ns))
	return hex.EncodeToString(sum[:4])
}

// Expired reports whether a resource created by pid on host, now age old, is
// an orphan. An owner that is provably gone gets maxAge; any other owner gets
// the much longer UnknownOwnerMaxAge.
func Expired(host string, pid int, age, maxAge time.Duration) bool {
	if host == HostID() && pid == os.Getpid() {
		// Ours, unless it predates this process, which then reuses the PID.
		return age > maxAge && age > time.Since(processStart)+time.Minute
	}
	if host == HostID() && pid > 0 && !processAlive(pid) {
		return age > maxAge
	}
	return age > max(maxAge, UnknownOwnerMaxAge)
}

// MkdirTemp creates a private temp directory for kind ("sqlite", "redis", ...)
// whose name records the owning process.
func MkdirTemp(kind string) (string, error) {
	return os.MkdirTemp("", fmt.Sprintf("lazarus-%s-%s-p%d-*", kind, HostID(), os.Getpid()))
}

var tempNameRe = regexp.MustCompile(`^lazarus-(?:sqlite|redis|decrypt-age|decrypt|chaos)-(?:([0-9a-f]{8})-p(\d+)-)?`)

// ReapTemp removes expired temp directories left by crashed runs. They can
// hold the plaintext of encrypted backups, so every kind is covered.
func ReapTemp(maxAge time.Duration) {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		m := tempNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := time.Since(info.ModTime())
		expired := age > maxAge // name from a version without owner tracking
		if m[1] != "" {
			pid, _ := strconv.Atoi(m[2])
			expired = Expired(m[1], pid, age, maxAge)
		}
		if expired {
			_ = os.RemoveAll(filepath.Join(os.TempDir(), e.Name()))
		}
	}
}

// Keep renames a temp directory so the reaper never touches it, returning the
// new path (or the old one if the rename failed).
func Keep(dir string) string {
	kept := filepath.Join(filepath.Dir(dir), "lazarus-kept-"+filepath.Base(dir))
	if err := os.Rename(dir, kept); err != nil {
		return dir
	}
	return kept
}
