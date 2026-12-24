// Package sandbox runs a throwaway database container to restore a backup
// into. Nothing here touches a real database — that's the point: the only way
// to know a backup restores is to actually restore it somewhere disposable.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"lazarus/internal/config"
	"lazarus/internal/owned"
)

const (
	// Credentials for the throwaway container. These never protect anything
	// real: the container is created, restored into, inspected and destroyed
	// within one run, and its port is never published to the host.
	dbUser     = "lazarus"
	dbPassword = "lazarus"
	dbName     = "lazarus_verify"

	// defaultReadyTimeout leaves room for MySQL/MongoDB's two-phase
	// bootstrap on a loaded host (several sandboxes starting in parallel on
	// a small CI runner easily exceeds 90s).
	defaultReadyTimeout = 3 * time.Minute
	readyPollInterval   = time.Second
	// readyStreak is how many consecutive successful probes mean the
	// database is really up, not just mid-bootstrap. See ping().
	readyStreak = 3
)

// Sandbox is a running throwaway database container.
type Sandbox struct {
	mu       sync.RWMutex
	Name     string
	Engine   config.Engine
	database string // see SetDatabase
}

// ContainerName returns the running container's name safely under the lock.
func (s *Sandbox) ContainerName() string {
	return s.containerName()
}

func (s *Sandbox) containerName() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Name
}

// newName returns a container name no other process can pick: a clash would
// not only fail the drill, its cleanup would remove the other one's container.
func newName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("lazarus-verify-%d-%s", time.Now().Unix(), hex.EncodeToString(b))
}

// keptPrefix marks containers kept by --keep-on-failure; the reaper leaves
// them alone.
const keptPrefix = "lazarus-kept-"

// ExitedError means the container stopped on its own before the database was
// ready, e.g. redis-server rejecting a corrupt RDB file.
type ExitedError struct {
	Engine   config.Engine
	ExitCode string
	Logs     string
}

func (e *ExitedError) Error() string {
	msg := fmt.Sprintf("%s exited with code %s before becoming ready", e.Engine, e.ExitCode)
	if e.Logs != "" {
		msg += ": " + e.Logs
	}
	return msg
}

// Options configures optional sandbox resource constraints and storage mounts.
type Options struct {
	DataDir        string
	MemoryLimit    string
	CPUs           string
	Network        string
	ReadOnlyRootfs bool
	DropCaps       bool
	// ReadyTimeout bounds how long to wait for the database to accept
	// queries; zero means defaultReadyTimeout.
	ReadyTimeout time.Duration
}

// Start launches a container for engine using image and waits until the
// database inside it is accepting connections.
func Start(ctx context.Context, engine config.Engine, image string) (*Sandbox, error) {
	return StartWithOptions(ctx, engine, image, Options{})
}

// StartWithMount launches a container, optionally mounting a host directory to /data in the container.
func StartWithMount(ctx context.Context, engine config.Engine, image, dataDir string) (*Sandbox, error) {
	return StartWithOptions(ctx, engine, image, Options{DataDir: dataDir})
}

var validNetworkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func validateDockerFlagArg(label, val string) error {
	if strings.HasPrefix(val, "-") || strings.ContainsAny(val, " \t\r\n") {
		return fmt.Errorf("invalid sandbox %s %q", label, val)
	}
	return nil
}

// StartWithOptions launches a container with fine-grained mounts and resource constraints.
func StartWithOptions(ctx context.Context, engine config.Engine, image string, opts Options) (*Sandbox, error) {
	if image == "" {
		return nil, fmt.Errorf("sandbox image is required")
	}
	if err := validateDockerFlagArg("image", image); err != nil {
		return nil, err
	}

	netMode := "none"
	if opts.Network != "" {
		trimmedNet := strings.TrimSpace(opts.Network)
		if trimmedNet != "" {
			if strings.EqualFold(trimmedNet, "host") || !validNetworkName.MatchString(trimmedNet) {
				return nil, fmt.Errorf("disallowed sandbox network %q: host/container/custom-syntax network breaks isolation", opts.Network)
			}
			netMode = trimmedNet
		}
	}
	if opts.MemoryLimit != "" {
		if err := validateDockerFlagArg("memory_limit", opts.MemoryLimit); err != nil {
			return nil, err
		}
	}
	if opts.CPUs != "" {
		if err := validateDockerFlagArg("cpus", opts.CPUs); err != nil {
			return nil, err
		}
	}
	if opts.DataDir != "" && strings.ContainsAny(opts.DataDir, ",:\r\n") {
		return nil, fmt.Errorf("invalid sandbox data_dir %q", opts.DataDir)
	}

	name := newName()

	args := []string{
		"run", "--detach", "--name", name, "--network", netMode,
		"--security-opt=no-new-privileges:true",
		"--pids-limit=1024",
		"--label", "lazarus.sandbox=true",
		"--label", fmt.Sprintf("lazarus.created_at=%d", time.Now().Unix()),
		"--label", "lazarus.host=" + owned.HostID(),
		"--label", fmt.Sprintf("lazarus.pid=%d", os.Getpid()),
	}
	if opts.ReadOnlyRootfs {
		args = append(args,
			"--read-only",
			"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=64m",
			"--tmpfs", "/run:rw,noexec,nosuid,nodev,size=16m",
		)
	}
	if opts.DropCaps {
		args = append(args, "--cap-drop=ALL")
	}
	if opts.MemoryLimit != "" {
		args = append(args, "--memory", opts.MemoryLimit)
	}
	if opts.CPUs != "" {
		args = append(args, "--cpus", opts.CPUs)
	}
	if opts.DataDir != "" {
		args = append(args, "--mount", fmt.Sprintf("type=bind,source=%s,target=/data,readonly", opts.DataDir))
		if engine == config.EngineRedis {
			// The image's entrypoint chowns /data to the redis user, after which
			// a non-root runner can't delete the plaintext backup from the host.
			// Skip it, keeping only the capability needed to read the 0600 file.
			args = append(args, "--entrypoint", "redis-server", "--cap-drop=ALL", "--cap-add=DAC_OVERRIDE")
		}
	}

	switch engine {
	case config.EnginePostgres:
		args = append(args,
			"--env", "POSTGRES_USER="+dbUser,
			"--env", "POSTGRES_PASSWORD="+dbPassword,
			"--env", "POSTGRES_DB="+dbName,
		)
	case config.EngineMySQL:
		args = append(args,
			"--env", "MYSQL_ROOT_PASSWORD="+dbPassword,
			"--env", "MYSQL_DATABASE="+dbName,
		)
	case config.EngineRedis:
		// Redis in sandbox runs with no auth inside network=none
	case config.EngineMongoDB:
		args = append(args,
			"--env", "MONGO_INITDB_ROOT_USERNAME="+dbUser,
			"--env", "MONGO_INITDB_ROOT_PASSWORD="+dbPassword,
			"--env", "MONGO_INITDB_DATABASE="+dbName,
		)
	default:
		return nil, fmt.Errorf("unsupported engine %q", engine)
	}
	args = append(args, image)
	if engine == config.EngineRedis {
		if opts.DataDir == "" {
			args = append(args, "redis-server")
		}
		args = append(args, "--dir", "/data", "--appendonly", "no", "--save", "")
	}

	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		// If docker run timed out or was cancelled after creating the container,
		// ensure it is not left behind as an orphan.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = exec.CommandContext(cleanupCtx, "docker", "rm", "--force", "--volumes", name).Run()
		cancel()
		return nil, fmt.Errorf("start %s sandbox (%s): %w: %s", engine, image, err, strings.TrimSpace(string(out)))
	}

	s := &Sandbox{Name: name, Engine: engine}

	readyTimeout := opts.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = defaultReadyTimeout
	}
	if err := s.waitReady(ctx, readyTimeout); err != nil {
		// Leaving a half-started container behind would leak resources on
		// every failed run, so tear it down before reporting the failure.
		s.Stop()
		return nil, err
	}
	return s, nil
}

// Stop destroys the container and its anonymous volumes. Safe to call more than once.
func (s *Sandbox) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	name := s.Name
	s.Name = ""
	s.mu.Unlock()
	if name == "" {
		return
	}
	// Uses a fresh context: teardown must still happen when the run was
	// cancelled or timed out, which is exactly when ctx is already dead.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_ = exec.CommandContext(ctx, "docker", "rm", "--force", "--volumes", name).Run()
}

// Exec runs a command inside the sandbox, optionally piping stdin into it.
func (s *Sandbox) Exec(ctx context.Context, stdin string, args ...string) (string, error) {
	name := s.containerName()
	if name == "" {
		return "", fmt.Errorf("sandbox is not running")
	}
	full := append([]string{"exec", "--interactive", name}, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

const maxExecOutputBytes = 4 * 1024 * 1024

type cappedBuf struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuf) Write(p []byte) (int, error) {
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = c.buf.Write(p[:rem])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

// ExecOutput runs a command inside the sandbox with optional environment
// variables (passed via docker exec -e) and returns stdout and stderr
// separately so warnings on stderr never pollute query output.
func (s *Sandbox) ExecOutput(ctx context.Context, stdin string, env []string, args ...string) (string, string, error) {
	name := s.containerName()
	if name == "" {
		return "", "", fmt.Errorf("sandbox is not running")
	}
	full := []string{"exec", "--interactive"}
	for _, kv := range env {
		full = append(full, "-e", kv)
	}
	full = append(full, name)
	full = append(full, args...)

	cmd := exec.CommandContext(ctx, "docker", full...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	stdout := &cappedBuf{max: maxExecOutputBytes}
	stderr := &cappedBuf{max: maxExecOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		combined := strings.TrimSpace(stderr.buf.String())
		if combined == "" {
			combined = strings.TrimSpace(stdout.buf.String())
		}
		return stdout.buf.String(), stderr.buf.String(), fmt.Errorf("%w: %s", err, combined)
	}
	return stdout.buf.String(), stderr.buf.String(), nil
}

// LogsTail fetches the last N lines of stdout/stderr from the sandbox container.
func (s *Sandbox) LogsTail(ctx context.Context, lines int) string {
	name := s.containerName()
	if name == "" || lines <= 0 {
		return ""
	}
	cmd := exec.CommandContext(ctx, "docker", "logs", "--tail", fmt.Sprintf("%d", lines), name)
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *Sandbox) waitReady(ctx context.Context, readyTimeout time.Duration) error {
	readyCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	var lastErr error
	consecutive := 0
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-readyCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("sandbox %s never became ready within %s: %w", s.Engine, readyTimeout, lastErr)
		case <-timer.C:
		}

		probeCtx, probeCancel := context.WithTimeout(readyCtx, 10*time.Second)
		err := s.ping(probeCtx)
		probeCancel()
		if err != nil {
			if exited := s.exited(ctx); exited != nil {
				return exited
			}
			lastErr = err
			consecutive = 0
		} else {
			consecutive++
			if consecutive >= readyStreak {
				return nil
			}
		}
		timer.Reset(readyPollInterval)
	}
}

// exited returns an *ExitedError if the container is no longer running, so a
// database that refuses to start fails right away and with its own logs.
func (s *Sandbox) exited(ctx context.Context) error {
	name := s.containerName()
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name).Output()
	if err != nil {
		return nil
	}
	status, code, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if status != "exited" && status != "dead" {
		return nil
	}
	return &ExitedError{Engine: s.Engine, ExitCode: code, Logs: s.LogsTail(ctx, 20)}
}

// Keep renames the container so the orphan reaper never removes it.
func (s *Sandbox) Keep(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := keptPrefix + strings.TrimPrefix(s.Name, "lazarus-verify-")
	if exec.CommandContext(ctx, "docker", "rename", s.Name, kept).Run() == nil {
		s.Name = kept
	}
}

// ping runs a real query rather than pg_isready/mysqladmin ping. Both
// images bootstrap by starting a temporary server to run init scripts, then
// stopping it and starting the real one — during that window the lightweight
// probes report "ready" against a server that's about to vanish, and the
// restore then fails with a confusing "no such socket" error. Requiring a
// real query to succeed readyStreak times in a row rides out that restart.
func (s *Sandbox) ping(ctx context.Context) error {
	var env []string
	var args []string
	switch s.Engine {
	case config.EnginePostgres:
		args = []string{
			"psql", "--username", dbUser, "--dbname", dbName,
			"--tuples-only", "--no-align", "--command", "SELECT 1",
		}
	case config.EngineMySQL:
		env = []string{"MYSQL_PWD=" + dbPassword}
		args = []string{
			"mysql", "--user=root",
			"--skip-column-names", "--batch", "--execute=SELECT 1", dbName,
		}
	case config.EngineRedis:
		args = []string{"redis-cli", "PING"}
	case config.EngineMongoDB:
		args = []string{
			"mongosh", "--username", dbUser, "--password=" + dbPassword,
			"--authenticationDatabase", "admin", "--quiet", "--eval", "db.adminCommand('ping')",
		}
	}

	_, _, err := s.ExecOutput(ctx, "", env, args...)
	return err
}

// DBName is the database a backup gets restored into.
func DBName() string { return dbName }

// Database is the database that checks run against: DBName unless the backup
// restored into one of its own (see SetDatabase).
func (s *Sandbox) Database() string {
	if s == nil {
		return dbName
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.database == "" {
		return dbName
	}
	return s.database
}

func (s *Sandbox) SetDatabase(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.database = name
}

// PostgresConn returns the --dbname argument for a database. libpq parses a
// bare name containing "=" or "://" as connection settings, and the name can
// come from the backup, so it is always passed quoted.
func PostgresConn(database string) string {
	return "dbname='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(database) + "'"
}

// User is the database user used inside the sandbox.
func User() string { return dbUser }

// Password is the sandbox database password.
func Password() string { return dbPassword }

// ReapOrphans force-removes sandbox containers and temp directories left
// behind by runs that died. A resource whose owning process is still alive, or
// can't be checked, is only removed after owned.UnknownOwnerMaxAge; containers
// kept by --keep-on-failure are never removed.
func ReapOrphans(ctx context.Context, maxAge time.Duration) (int, error) {
	if maxAge <= 0 {
		maxAge = 2 * time.Hour
	}
	owned.ReapTemp(maxAge)

	out, err := exec.CommandContext(ctx, "docker", "ps", "-a",
		"--filter", "label=lazarus.sandbox=true",
		"--format", `{{.Names}}\t{{.Label "lazarus.created_at"}}\t{{.Label "lazarus.host"}}\t{{.Label "lazarus.pid"}}`,
	).Output()
	if err != nil {
		return 0, nil // no Docker here (e.g. SQLite-only hosts)
	}
	reaped := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, orphan := orphanedContainer(line, time.Now(), maxAge)
		if !orphan {
			continue
		}
		if exec.CommandContext(ctx, "docker", "rm", "--force", "--volumes", name).Run() == nil {
			reaped++
		}
	}
	return reaped, nil
}

// orphanedContainer parses one line of ReapOrphans' docker ps output.
func orphanedContainer(line string, now time.Time, maxAge time.Duration) (string, bool) {
	parts := strings.Split(line, "\t")
	name := strings.TrimSpace(parts[0])
	if len(parts) != 4 || name == "" || strings.HasPrefix(name, keptPrefix) {
		return name, false
	}
	created, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return name, false
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(parts[3]))
	return name, owned.Expired(strings.TrimSpace(parts[2]), pid, now.Sub(time.Unix(created, 0)), maxAge)
}

// ResourceFootprint holds container RAM and disk usage measurements.
type ResourceFootprint struct {
	PeakMemoryBytes    int64
	DiskFootprintBytes int64
}

// Footprint inspects the running container to measure peak/current RAM and database disk footprint.
func (s *Sandbox) Footprint(ctx context.Context) (ResourceFootprint, error) {
	name := s.containerName()
	if name == "" {
		return ResourceFootprint{}, fmt.Errorf("sandbox is not running")
	}

	var fp ResourceFootprint

	// 1. Memory Measurement: Check container cgroups peak/current first
	cgroupOut, err := s.Exec(ctx, "", "sh", "-c",
		"cat /sys/fs/cgroup/memory.peak 2>/dev/null || cat /sys/fs/cgroup/memory/memory.max_usage_in_bytes 2>/dev/null || cat /sys/fs/cgroup/memory.current 2>/dev/null")
	if err == nil {
		trimmed := strings.TrimSpace(cgroupOut)
		if bytesVal, parseErr := strconv.ParseInt(trimmed, 10, 64); parseErr == nil && bytesVal > 0 {
			fp.PeakMemoryBytes = bytesVal
		}
	}

	// Fallback to docker stats if cgroup wasn't available inside container
	if fp.PeakMemoryBytes == 0 {
		out, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format", "{{.MemUsage}}", name).Output()
		if err == nil {
			statStr := strings.TrimSpace(string(out))
			if idx := strings.Index(statStr, "/"); idx != -1 {
				statStr = strings.TrimSpace(statStr[:idx])
			}
			if b, parseErr := ParseSizeToBytes(statStr); parseErr == nil {
				fp.PeakMemoryBytes = b
			}
		}
	}

	// 2. Disk Footprint Measurement: du -sk on data directory
	var targetDir string
	switch s.Engine {
	case config.EnginePostgres:
		targetDir = "/var/lib/postgresql/data"
	case config.EngineMySQL:
		targetDir = "/var/lib/mysql"
	case config.EngineRedis:
		targetDir = "/data"
	case config.EngineMongoDB:
		targetDir = "/data/db"
	default:
		targetDir = "/data"
	}

	duScript := fmt.Sprintf(
		`if [ -d %q ]; then du -sk %q 2>/dev/null; else for d in /data /var/lib/postgresql /var/lib/mysql /data/db; do [ -d "$d" ] && du -sk "$d" 2>/dev/null; done; fi`,
		targetDir, targetDir,
	)
	duOut, err := s.Exec(ctx, "", "sh", "-c", duScript)
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(duOut), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 1 {
				if kb, err := strconv.ParseInt(fields[0], 10, 64); err == nil && kb > 0 {
					fp.DiskFootprintBytes = kb * 1024
					break
				}
			}
		}
	}

	return fp, nil
}

// ParseSizeToBytes parses human-readable sizes (e.g. "124.5MiB", "100MB", "1.2GB", "512KB", "1024B") to bytes.
func ParseSizeToBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty size string")
	}

	units := []struct {
		suffix string
		mult   float64
	}{
		{"tib", 1024 * 1024 * 1024 * 1024},
		{"tb", 1000 * 1000 * 1000 * 1000},
		{"gib", 1024 * 1024 * 1024},
		{"gb", 1000 * 1000 * 1000},
		{"mib", 1024 * 1024},
		{"mb", 1000 * 1000},
		{"kib", 1024},
		{"kb", 1000},
		{"b", 1},
	}

	lower := strings.ToLower(s)
	for _, u := range units {
		if strings.HasSuffix(lower, u.suffix) {
			numStr := strings.TrimSpace(lower[:len(lower)-len(u.suffix)])
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
				return 0, fmt.Errorf("invalid size value %q", s)
			}
			return int64(val * u.mult), nil
		}
	}

	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("unrecognized size format %q", s)
	}
	return val, nil
}
