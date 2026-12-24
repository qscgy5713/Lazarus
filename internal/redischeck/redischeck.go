// Package redischeck prepares Redis RDB backups for disposable sandbox verification.
package redischeck

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"lazarus/internal/backup"
	"lazarus/internal/decrypt"
	"lazarus/internal/owned"
)

var redisRDBHeader = []byte("REDIS")

// Prepare extracts and decrypts an RDB backup into a temporary directory containing dump.rdb,
// suitable for mounting into a Redis sandbox container at /data.
func Prepare(ctx context.Context, file *backup.File, gpgPassphrase string) (string, func(), error) {
	return PrepareWithOptions(ctx, file, gpgPassphrase, "")
}

// PrepareWithOptions extracts and decrypts an RDB backup using GPG or Age identity.
func PrepareWithOptions(ctx context.Context, file *backup.File, gpgPassphrase, ageIdentity string) (string, func(), error) {
	tmpDir, err := owned.MkdirTemp("redis")
	if err != nil {
		return "", nil, fmt.Errorf("create redis temp dir: %w", err)
	}
	cleanupDir := func() { _ = os.RemoveAll(tmpDir) }

	srcPath := file.Path
	if file.Encrypted {
		decryptedPath, cleanupDecrypt, err := decrypt.DecryptWithOptions(ctx, srcPath, gpgPassphrase, ageIdentity)
		if err != nil {
			cleanupDir()
			return "", nil, err
		}
		// Remove intermediate decrypted plaintext immediately after copying.
		defer cleanupDecrypt()
		srcPath = decryptedPath
	}

	src, err := os.Open(srcPath)
	if err != nil {
		cleanupDir()
		return "", nil, fmt.Errorf("open redis backup %q: %w", srcPath, err)
	}
	defer src.Close()

	decomp, err := file.OpenDecompressor(src)
	if err != nil {
		cleanupDir()
		return "", nil, err
	}

	// Validate the RDB magic header BEFORE streaming the rest of the payload to
	// disk so corrupt or non-RDB multi-GB inputs fail fast without wasting I/O.
	hdr := make([]byte, len(redisRDBHeader))
	nHdr, hdrErr := io.ReadFull(decomp, hdr)
	if hdrErr != nil {
		_ = decomp.Close()
		cleanupDir()
		if hdrErr == io.EOF || hdrErr == io.ErrUnexpectedEOF {
			return "", nil, fmt.Errorf("invalid redis RDB backup: file is empty or truncated (%d bytes)", nHdr)
		}
		return "", nil, fmt.Errorf("read redis RDB header: %w", hdrErr)
	}
	if !bytes.Equal(hdr, redisRDBHeader) {
		_ = decomp.Close()
		cleanupDir()
		return "", nil, fmt.Errorf("invalid redis RDB backup: missing REDIS magic header")
	}

	dstPath := filepath.Join(tmpDir, "dump.rdb")
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = decomp.Close()
		cleanupDir()
		return "", nil, fmt.Errorf("create temp dump.rdb: %w", err)
	}

	if _, err := dst.Write(hdr); err != nil {
		_ = dst.Close()
		_ = decomp.Close()
		cleanupDir()
		return "", nil, fmt.Errorf("write dump.rdb header: %w", err)
	}
	if _, err := io.Copy(dst, decomp); err != nil {
		_ = dst.Close()
		_ = decomp.Close()
		cleanupDir()
		return "", nil, fmt.Errorf("copy dump.rdb content: %w", err)
	}
	if err := decomp.Close(); err != nil {
		_ = dst.Close()
		cleanupDir()
		return "", nil, fmt.Errorf("finish decompressing dump.rdb: %w", err)
	}
	if err := dst.Close(); err != nil {
		cleanupDir()
		return "", nil, fmt.Errorf("close temp dump.rdb: %w", err)
	}

	return tmpDir, cleanupDir, nil
}
