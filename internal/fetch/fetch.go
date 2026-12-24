// Package fetch runs a configured shell command to pull a backup onto this
// machine before it's located. A plain local path only reaches a backup
// that's already sitting on the machine running Lazarus — most real backups
// live in S3, on a dedicated backup host, or somewhere else entirely, so
// this hands off to whatever command a team already uses to grab one from
// there, rather than Lazarus trying to speak every remote storage API
// itself.
package fetch

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const maxFetchOutputBytes = 64 * 1024

// cappedBuffer retains the trailing max bytes of command output so real error
// diagnostics at the end of a verbose fetch command are preserved without
// unbounded memory growth.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       []byte
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	origLen := len(p)
	if c.max <= 0 {
		return origLen, nil
	}
	if len(p) >= c.max {
		c.buf = append(c.buf[:0], p[len(p)-c.max:]...)
		c.truncated = true
		return origLen, nil
	}
	if len(c.buf)+len(p) > c.max {
		drop := len(c.buf) + len(p) - c.max
		copy(c.buf, c.buf[drop:])
		c.buf = c.buf[:len(c.buf)-drop]
		c.truncated = true
	}
	c.buf = append(c.buf, p...)
	return origLen, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.truncated {
		return "... (output truncated) ...\n" + string(c.buf)
	}
	return string(c.buf)
}

// Run executes command through a shell (so pipes, redirects, and multiple
// commands all work exactly as they would typed by hand), giving it up to
// timeout to finish. timeout <= 0 means no limit beyond ctx's own.
//
// A failure's error includes the command's own combined output (capped to
// prevent memory exhaustion) — a fetch tool's own diagnostics ("Access Denied",
// "no such bucket", "Permission denied (publickey)") are exactly what's needed
// to fix it, and are otherwise lost the moment the process exits.
func Run(ctx context.Context, command string, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	prepareCmd(cmd)
	out := &cappedBuffer{max: maxFetchOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("fetch command failed: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}
