// Package sqlitecheck verifies SQLite backups without Docker. Unlike
// Postgres or MySQL, a SQLite backup is already a complete, self-contained
// database file — there's no server to import it into and nothing to
// replay. "Restoring" it just means making a disposable copy and querying
// that copy directly, so this package never touches the original file.
package sqlitecheck

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"lazarus/internal/backup"
	"lazarus/internal/check"
	"lazarus/internal/config"
	"lazarus/internal/decrypt"
	"lazarus/internal/owned"
)

var sqliteMagic = []byte("SQLite format 3\x00")

var (
	sqliteSafeOnce      sync.Once
	sqliteSupportsSafe  bool
	sqliteAttachPattern = regexp.MustCompile(`(?i)\bATTACH\s+`)
)

// SupportsSafeFlag reports whether the installed sqlite3 CLI supports -safe.
func SupportsSafeFlag() bool {
	sqliteSafeOnce.Do(func() {
		out, _ := exec.Command("sqlite3", "-help").CombinedOutput()
		sqliteSupportsSafe = strings.Contains(string(out), "-safe")
	})
	return sqliteSupportsSafe
}

// QueryReadOnly runs a single read-only SQL query against a SQLite database
// file with dot-command/ATTACH blocking, -readonly, -init os.DevNull, and -safe.
func QueryReadOnly(ctx context.Context, path, sql string) (string, error) {
	return query(ctx, path, sql)
}

// validateReadOnlySQL blocks SQLite CLI dot-commands (e.g. .shell, .load,
// .output) and ATTACH statements that could execute commands or write files
// on the host when querying a backup with sqlite3.
func validateReadOnlySQL(sql string) error {
	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), ".") {
			return fmt.Errorf("sqlite check query must not contain dot-commands")
		}
	}
	if sqliteAttachPattern.MatchString(sql) {
		return fmt.Errorf("sqlite check query must not contain ATTACH statements")
	}
	return nil
}

// Prepare copies file into a throwaway temp file — decrypting it first if
// it's GPG/AGE-encrypted, then decompressing if it's compressed — and returns
// that copy's path.
func Prepare(ctx context.Context, file *backup.File, gpgPassphrase string) (string, func(), error) {
	return PrepareWithOptions(ctx, file, gpgPassphrase, "")
}

// PrepareWithOptions extracts and decrypts a SQLite backup using GPG or Age identity.
func PrepareWithOptions(ctx context.Context, file *backup.File, gpgPassphrase, ageIdentity string) (string, func(), error) {
	srcPath := file.Path
	if file.Encrypted {
		decryptedPath, cleanupDecrypt, err := decrypt.DecryptWithOptions(ctx, srcPath, gpgPassphrase, ageIdentity)
		if err != nil {
			return "", nil, err
		}
		// Remove intermediate decrypted plaintext immediately after copying.
		defer cleanupDecrypt()
		srcPath = decryptedPath
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return "", nil, fmt.Errorf("open backup %q: %w", srcPath, err)
	}
	defer src.Close()

	decomp, err := file.OpenDecompressor(src)
	if err != nil {
		return "", nil, err
	}

	// Use a dedicated temp directory so cleanup also removes any -wal, -shm,
	// or -journal sidecar files created when sqlite3 opens the database.
	tmpDir, err := owned.MkdirTemp("sqlite")
	if err != nil {
		_ = decomp.Close()
		return "", nil, fmt.Errorf("create temp dir: %w", err)
	}
	tmpCleanup := func() { _ = os.RemoveAll(tmpDir) }

	tmpPath := filepath.Join(tmpDir, "backup.db")
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = decomp.Close()
		tmpCleanup()
		return "", nil, fmt.Errorf("create temp file: %w", err)
	}

	if _, err := io.Copy(tmp, decomp); err != nil {
		_ = tmp.Close()
		_ = decomp.Close()
		tmpCleanup()
		return "", nil, fmt.Errorf("copy backup into place: %w", err)
	}
	if err := decomp.Close(); err != nil {
		_ = tmp.Close()
		tmpCleanup()
		return "", nil, fmt.Errorf("finish decompressing backup: %w", err)
	}
	if err := tmp.Close(); err != nil {
		tmpCleanup()
		return "", nil, fmt.Errorf("close temp file: %w", err)
	}

	if err := DisableWAL(tmpPath); err != nil {
		tmpCleanup()
		return "", nil, err
	}
	return tmpPath, tmpCleanup, nil
}

// DisableWAL clears the write-ahead-log flag in the header of a disposable
// copy that has no -wal sidecar. Backups of WAL databases keep the flag, and
// some sqlite3 builds (macOS) can't open such a file with -readonly. With no
// -wal file the main file is already complete, so only the flag changes.
func DisableWAL(path string) error {
	if _, err := os.Stat(path + "-wal"); err == nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open sqlite copy: %w", err)
	}
	defer f.Close()
	// Bytes 18 and 19 are the file format write and read versions: 1 is the
	// rollback journal, 2 is WAL.
	hdr := make([]byte, 20)
	if _, err := f.ReadAt(hdr, 0); err != nil || !bytes.HasPrefix(hdr, sqliteMagic) {
		return nil // not a database; IntegrityCheck reports it properly
	}
	if hdr[18] != 2 || hdr[19] != 2 {
		return nil
	}
	if _, err := f.WriteAt([]byte{1, 1}, 18); err != nil {
		return fmt.Errorf("clear WAL flag on sqlite copy: %w", err)
	}
	return nil
}

// IntegrityCheck runs SQLite's own structural check. A file that isn't
// really a SQLite database, or one that's empty, truncated or corrupted, is
// caught here before any configured check even runs.
func IntegrityCheck(ctx context.Context, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("integrity check: stat %q: %w", path, err)
	}
	// A 0-byte file is treated by sqlite3 as a brand new empty database and
	// would falsely return "ok" for PRAGMA integrity_check.
	if info.Size() < 100 {
		return fmt.Errorf("integrity check failed: file is empty or too small (%d bytes) to be a valid SQLite database", info.Size())
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("integrity check: open %q: %w", path, err)
	}
	hdr := make([]byte, len(sqliteMagic))
	n, readErr := io.ReadFull(f, hdr)
	_ = f.Close()
	if readErr != nil || n < len(sqliteMagic) || !bytes.Equal(hdr, sqliteMagic) {
		return fmt.Errorf("integrity check failed: file does not have a valid SQLite 3 header")
	}

	out, err := query(ctx, path, "PRAGMA integrity_check;")
	if err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if out != "ok" {
		return fmt.Errorf("integrity check failed: %s", out)
	}
	return nil
}

// RunChecks runs the target's configured SQL assertions against path,
// sharing check's own pass/fail evaluation so a SQLite target's checks
// behave identically to a Postgres or MySQL one.
func RunChecks(ctx context.Context, path string, checks []config.Check) []check.Result {
	results := make([]check.Result, 0, len(checks))
	for _, c := range checks {
		results = append(results, runCheck(ctx, path, c))
	}
	return results
}

func runCheck(ctx context.Context, path string, c config.Check) check.Result {
	result := check.Result{Name: c.Name, SQL: c.SQL}

	raw, err := query(ctx, path, c.SQL)
	if err != nil {
		result.Err = err
		result.Reason = err.Error()
		return result
	}

	if c.MaxRPO > 0 {
		result.IsRPOCheck = true
		result.RawTimestamp = strings.TrimSpace(raw)
		result.Passed, result.RPOLag, result.Reason = check.EvaluateRPO(raw, c)
		return result
	}

	if c.ExpectString != nil {
		result.Passed, result.Reason = check.EvaluateString(raw, c)
		return result
	}

	if c.Pattern != "" || c.NotPattern != "" {
		result.Passed, result.Reason = check.EvaluatePattern(raw, c)
		return result
	}

	value, err := check.ParseScalar(raw)
	if err != nil {
		result.Err = err
		result.Reason = err.Error()
		return result
	}
	result.Value = value

	result.Passed, result.Reason = check.Evaluate(value, c)
	return result
}

func query(ctx context.Context, path, sql string) (string, error) {
	if err := validateReadOnlySQL(sql); err != nil {
		return "", err
	}
	args := []string{"-batch", "-noheader", "-readonly", "-init", os.DevNull}
	if SupportsSafeFlag() {
		args = append(args, "-safe")
	}
	args = append(args, "--", path, sql)

	cmd := exec.CommandContext(ctx, "sqlite3", args...)
	out, err := cmd.CombinedOutput()
	output := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, output)
	}
	return output, nil
}
