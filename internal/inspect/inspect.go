// Package inspect provides offline diagnostics and format inspection for backup files.
package inspect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"lazarus/internal/backup"
)

// Report contains diagnostic details of a located backup file.
type Report struct {
	Path        string             `json:"path"`
	FileName    string             `json:"file_name"`
	Size        int64              `json:"size"`
	HumanSize   string             `json:"human_size"`
	ModTime     time.Time          `json:"mod_time"`
	Age         time.Duration      `json:"age"`
	Format      backup.Format      `json:"format"`
	Compression backup.Compression `json:"compression"`
	Compressed  bool               `json:"compressed"`
	Encrypted   bool               `json:"encrypted"`
	MagicBytes  string             `json:"magic_bytes_hex"`
	SHA256      string             `json:"sha256"`
}

// InspectFile inspects an existing backup file or glob pattern without restoring it.
func InspectFile(path string) (*Report, error) {
	file, err := backup.Locate(path)
	if err != nil {
		return nil, fmt.Errorf("locate backup: %w", err)
	}

	f, err := os.Open(file.Path)
	if err != nil {
		return nil, fmt.Errorf("open backup file: %w", err)
	}
	defer f.Close()

	// Stat the opened FD to avoid TOCTOU and reject special files (e.g. /dev/zero).
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat backup file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", file.Path)
	}

	// Read magic bytes header and feed directly into the SHA-256 hasher
	// so we stream the file in a single pass without seeking.
	header := make([]byte, 16)
	n, err := io.ReadFull(f, header)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read backup header: %w", err)
	}
	magicHex := hex.EncodeToString(header[:n])

	hasher := sha256.New()
	_, _ = hasher.Write(header[:n])
	if _, err := io.Copy(hasher, f); err != nil {
		return nil, fmt.Errorf("hash backup file: %w", err)
	}
	sha256Str := hex.EncodeToString(hasher.Sum(nil))

	return &Report{
		Path:        file.Path,
		FileName:    filepath.Base(file.Path),
		Size:        fi.Size(),
		HumanSize:   backup.HumanSize(fi.Size()),
		ModTime:     fi.ModTime(),
		Age:         time.Since(fi.ModTime()),
		Format:      file.Format,
		Compression: file.Compression,
		Compressed:  file.Compressed,
		Encrypted:   file.Encrypted,
		MagicBytes:  magicHex,
		SHA256:      sha256Str,
	}, nil
}
