// Package restore feeds a backup file into a sandbox database. This is the
// step that actually proves a backup is usable — everything else is bookkeeping.
package restore

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"lazarus/internal/backup"
	"lazarus/internal/config"
	"lazarus/internal/decrypt"
	"lazarus/internal/sandbox"
)

const maxRestoreOutputBytes = 4 * 1024 * 1024

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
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

func (c *cappedBuffer) String() string { return c.buf.String() }

// Options configures decryption keys and credentials for restore and patch replay.
type Options struct {
	GPGPassphrase string
	AgeIdentity   string
}

// Run streams file into the sandbox and returns the restore output. A
// non-nil error means the backup could not be restored — which is the whole
// finding this tool exists to produce. gpgPassphrase is only used when
// file.Encrypted; ignored otherwise.
func Run(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, file *backup.File, gpgPassphrase string) (string, error) {
	return RunWithOptions(ctx, sb, engine, file, Options{GPGPassphrase: gpgPassphrase})
}

// RunWithOptions streams file into the sandbox using the provided options,
// supporting both GPG and AGE cryptographic envelopes.
func RunWithOptions(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, file *backup.File, opts Options) (string, error) {
	// If the backup file is encrypted, decrypt it once up-front so that
	// scanning roles and streaming into the sandbox share the same
	// decrypted file rather than running expensive decryption twice.
	workFile := file
	if file.Encrypted {
		decryptedPath, cleanupDecrypt, err := decrypt.DecryptWithOptions(ctx, file.Path, opts.GPGPassphrase, opts.AgeIdentity)
		if err != nil {
			return "", err
		}
		defer cleanupDecrypt()

		cloned := *file
		cloned.Path = decryptedPath
		cloned.Encrypted = false
		workFile = &cloned
	}

	// Open the plaintext/decompressed stream once to sniff magic bytes if
	// the file was wrapped in encryption or compression (e.g. .dump.gpg or
	// .dump.gz), so pg_dump custom-format archives aren't misrouted to psql.
	if engine == config.EnginePostgres && workFile.Format == backup.FormatPlainSQL && (file.Encrypted || file.Compressed) {
		sniffReader, sniffCloser, err := open(ctx, workFile, opts)
		if err != nil {
			return "", err
		}
		br := bufio.NewReaderSize(sniffReader, 16)
		hdr, _ := br.Peek(5)
		sniffCloser()
		if string(hdr) == "PGDMP" {
			cloned := *workFile
			cloned.Format = backup.FormatPostgresCustom
			workFile = &cloned
		}
	}

	trailer, err := ensureAccounts(ctx, sb, engine, workFile, opts)
	if err != nil {
		return "", err
	}

	reader, closer, err := open(ctx, workFile, opts)
	if err != nil {
		return "", err
	}
	defer closer()

	args, err := restoreCommand(engine, workFile, sb.Database())
	if err != nil {
		return "", err
	}

	scanner := &dumpScanner{}
	dump := io.TeeReader(reader, scanner)
	stdout, stderr, err := execRestoreStream(ctx, sb, engine, io.MultiReader(dump, strings.NewReader(trailer)), args)
	output := combineTrimmed(stdout, stderr)
	if err != nil {
		return output, fmt.Errorf("restore failed: %w: %s", err, output)
	}

	// Check stderr for all engines; also check stdout for Redis --pipe which
	// reports protocol/reply error counts on stdout while exiting 0.
	checkText := stderr
	if engine == config.EngineRedis {
		checkText = output
	}
	if problem := findErrorLine(checkText); problem != "" {
		return output, fmt.Errorf("restore reported errors: %s", problem)
	}
	if workFile.Format == backup.FormatPlainSQL {
		if err := scanner.finish(dump); err != nil {
			return output, err
		}
	}

	return output, nil
}

// ApplyPatch replays an incremental or differential backup patch into an active sandbox.
func ApplyPatch(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, patchFile *backup.File, opts Options) (string, error) {
	workFile := patchFile
	if patchFile.Encrypted {
		decryptedPath, cleanupDecrypt, err := decrypt.DecryptWithOptions(ctx, patchFile.Path, opts.GPGPassphrase, opts.AgeIdentity)
		if err != nil {
			return "", err
		}
		defer cleanupDecrypt()
		cloned := *patchFile
		cloned.Path = decryptedPath
		cloned.Encrypted = false
		workFile = &cloned
	}

	if engine == config.EnginePostgres && workFile.Format == backup.FormatPlainSQL && (patchFile.Encrypted || patchFile.Compressed) {
		sniffReader, sniffCloser, err := open(ctx, workFile, opts)
		if err != nil {
			return "", fmt.Errorf("open incremental patch %s: %w", filepath.Base(patchFile.Path), err)
		}
		br := bufio.NewReaderSize(sniffReader, 16)
		hdr, _ := br.Peek(5)
		sniffCloser()
		if string(hdr) == "PGDMP" {
			cloned := *workFile
			cloned.Format = backup.FormatPostgresCustom
			workFile = &cloned
		}
	}

	trailer, err := ensureAccounts(ctx, sb, engine, workFile, opts)
	if err != nil {
		return "", fmt.Errorf("incremental patch %s: %w", filepath.Base(patchFile.Path), err)
	}

	reader, closer, err := open(ctx, workFile, opts)
	if err != nil {
		return "", fmt.Errorf("open incremental patch %s: %w", filepath.Base(patchFile.Path), err)
	}
	defer closer()

	args, err := restoreCommand(engine, workFile, sb.Database())
	if err != nil {
		return "", fmt.Errorf("incremental patch replay not supported for %s: %w", engine, err)
	}

	scanner := &dumpScanner{}
	dump := io.TeeReader(reader, scanner)
	stdout, stderr, err := execRestoreStream(ctx, sb, engine, io.MultiReader(dump, strings.NewReader(trailer)), args)
	output := combineTrimmed(stdout, stderr)
	if err != nil {
		return output, fmt.Errorf("incremental patch replay failed: %w: %s", err, output)
	}
	checkText := stderr
	if engine == config.EngineRedis {
		checkText = output
	}
	if problem := findErrorLine(checkText); problem != "" {
		return output, fmt.Errorf("incremental patch reported errors: %s", problem)
	}
	if workFile.Format == backup.FormatPlainSQL {
		if err := scanner.finish(dump); err != nil {
			return output, err
		}
	}
	return output, nil
}

// ensureAccounts creates the accounts a plain-SQL dump refers to but doesn't
// contain, so a missing role or definer doesn't fail a backup that's actually
// fine. pg_restore handles this itself via --no-owner. trailer is SQL to run in
// the same session right after the dump.
func ensureAccounts(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, file *backup.File, opts Options) (trailer string, err error) {
	if file.Format != backup.FormatPlainSQL || (engine != config.EnginePostgres && engine != config.EngineMySQL) {
		return "", nil
	}
	reader, closer, err := open(ctx, file, opts)
	if err != nil {
		return "", err
	}
	defer closer()
	if engine == config.EnginePostgres {
		return "", ensureRoles(ctx, sb, engine, scanRoles(reader))
	}
	accounts, flushes := scanDefiners(reader)
	if flushes {
		trailer = restoreRootSQL()
	}
	return trailer, ensureDefiners(ctx, sb, accounts)
}

func execRestoreStream(ctx context.Context, sb *sandbox.Sandbox, engine config.Engine, reader io.Reader, args []string) (string, string, error) {
	name := sb.ContainerName()
	if name == "" {
		return "", "", fmt.Errorf("sandbox is not running")
	}
	full := []string{"exec", "--interactive"}
	if engine == config.EngineMySQL {
		full = append(full, "-e", "MYSQL_PWD="+sandbox.Password())
	}
	full = append(full, name)
	full = append(full, args...)

	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Stdin = reader
	stdout := &cappedBuffer{max: maxRestoreOutputBytes}
	stderr := &cappedBuffer{max: maxRestoreOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func combineTrimmed(stdout, stderr string) string {
	s1 := strings.TrimSpace(stdout)
	s2 := strings.TrimSpace(stderr)
	switch {
	case s1 == "":
		return s2
	case s2 == "":
		return s1
	default:
		return s1 + "\n" + s2
	}
}

// open returns a reader over file's plaintext, uncompressed content —
// decrypting (if file.Encrypted) and decompressing (if file.Compressed).
func open(ctx context.Context, file *backup.File, opts Options) (io.Reader, func(), error) {
	path := file.Path
	var cleanups []func()
	cleanupAll := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	if file.Encrypted {
		decryptedPath, cleanup, err := decrypt.DecryptWithOptions(ctx, path, opts.GPGPassphrase, opts.AgeIdentity)
		if err != nil {
			return nil, nil, err
		}
		path = decryptedPath
		cleanups = append(cleanups, cleanup)
	}

	f, err := os.Open(path)
	if err != nil {
		cleanupAll()
		return nil, nil, fmt.Errorf("open backup %q: %w", path, err)
	}
	cleanups = append(cleanups, func() { f.Close() })

	if !file.Compressed {
		return f, cleanupAll, nil
	}

	decomp, err := file.OpenDecompressor(f)
	if err != nil {
		cleanupAll()
		return nil, nil, err
	}
	cleanups = append(cleanups, func() { decomp.Close() })
	return decomp, cleanupAll, nil
}

func restoreCommand(engine config.Engine, file *backup.File, database string) ([]string, error) {
	switch engine {
	case config.EnginePostgres:
		if file.Format == backup.FormatPostgresCustom {
			return []string{
				"pg_restore",
				"--username", sandbox.User(),
				"--dbname", sandbox.PostgresConn(database),
				"--no-owner", "--no-privileges",
				"--exit-on-error",
			}, nil
		}
		return []string{
			"psql",
			"--username", sandbox.User(),
			"--dbname", sandbox.PostgresConn(database),
			// Without this psql shrugs off failing statements and still
			// exits 0, which would make a corrupt dump look restorable.
			"--set", "ON_ERROR_STOP=1",
			"--quiet",
		}, nil

	case config.EngineMySQL:
		return []string{
			"mysql",
			"--user=root",
			// mysqldump writes utf8mb4 unless told otherwise; a dump without its
			// own SET NAMES would be mangled by the client's latin1 default.
			"--default-character-set=utf8mb4",
			"--database=" + database,
		}, nil

	case config.EngineRedis:
		if file.Format == backup.FormatRedisRDB {
			return nil, fmt.Errorf("redis RDB backups must be mounted into the sandbox via redischeck, not streamed")
		}
		return []string{"redis-cli", "--pipe"}, nil

	case config.EngineMongoDB:
		return []string{
			"mongorestore",
			"--username=" + sandbox.User(),
			"--password=" + sandbox.Password(),
			"--authenticationDatabase=admin",
			"--stopOnError",
			"--archive",
		}, nil

	default:
		return nil, fmt.Errorf("unsupported engine %q", engine)
	}
}

// errorMarkers are the prefixes psql/pg_restore/mysql/mongorestore/redis-cli use for real problems.
// Matching whole lines (rather than searching anywhere) keeps a table or
// column innocently named "error_log" from tripping this.
var errorMarkers = []string{
	"ERROR:",
	"FATAL:",
	"PANIC:",
	"psql: error:",
	"psql: fatal:",
	"pg_restore: error:",
	"pg_restore: [archiver",
	"ERROR ",
	"mysql: [ERROR]",
	"Failed: ",
	"error restoring ",
	"continuing through error:",
	"ERR ",
	"WRONGTYPE ",
}

var (
	mongoTimestampPrefixRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})\s+`)
	psqlPrefixedErrorRe    = regexp.MustCompile(`^psql:[^:\n]*:(?:\d+:)?\s*(?:ERROR|FATAL|PANIC):`)
	mongoDocsFailedRe      = regexp.MustCompile(`\b[1-9]\d*\s+document\(s\)\s+failed\s+to\s+restore\b`)
	redisPipeErrorsRe      = regexp.MustCompile(`\berrors:\s*[1-9]\d*\b`)
)

func findErrorLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		normalized := mongoTimestampPrefixRe.ReplaceAllString(trimmed, "")
		for _, marker := range errorMarkers {
			if strings.HasPrefix(trimmed, marker) || strings.HasPrefix(normalized, marker) {
				return trimmed
			}
		}
		if psqlPrefixedErrorRe.MatchString(trimmed) || mongoDocsFailedRe.MatchString(normalized) || redisPipeErrorsRe.MatchString(normalized) {
			return trimmed
		}
	}
	return ""
}
