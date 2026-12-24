// Package azurefetch provides direct downloading of backups from Azure Blob Storage
// without requiring the az CLI.
package azurefetch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"lazarus/internal/backup"
	"lazarus/internal/config"
)

// Downloader handles downloading objects from Azure Blob Storage.
type Downloader struct {
	client         *http.Client
	baseURL        string
	ProgressWriter io.Writer
}

// New creates a new Downloader.
func New() *Downloader {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &Downloader{
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return fmt.Errorf("stopped after 10 redirects")
				}
				if len(via) > 0 {
					if strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
						return fmt.Errorf("refusing insecure redirect downgrade from https to %s", req.URL.Scheme)
					}
					if !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
						req.Header.Del("Authorization")
					}
				}
				return nil
			},
		},
	}
}

// WithProgressWriter sets a writer to receive download progress updates.
func (d *Downloader) WithProgressWriter(w io.Writer) *Downloader {
	d.ProgressWriter = w
	return d
}

// WithBaseURL overrides the endpoint URL (useful for testing).
func (d *Downloader) WithBaseURL(url string) *Downloader {
	d.baseURL = strings.TrimRight(url, "/")
	return d
}

// Download fetches the configured Azure Blob directly to destPath.
func (d *Downloader) Download(ctx context.Context, cfg *config.AzureConfig, destPath string) error {
	if cfg == nil {
		return fmt.Errorf("azure config is nil")
	}
	if cfg.AccountName == "" {
		return fmt.Errorf("azure account_name is required")
	}
	if cfg.Container == "" {
		return fmt.Errorf("azure container is required")
	}
	if cfg.Container == "." || cfg.Container == ".." || strings.Contains(cfg.Container, "..") || strings.ContainsAny(cfg.Container, "/\\ \t\r\n") {
		return fmt.Errorf("invalid azure container name %q", cfg.Container)
	}
	if cfg.Blob == "" {
		return fmt.Errorf("azure blob is required")
	}

	if !validAccountName(cfg.AccountName) {
		return fmt.Errorf("invalid azure account_name %q", cfg.AccountName)
	}
	cleanBlob := strings.TrimPrefix(cfg.Blob, "/")
	escapedBlob, err := escapeBlobPath(cleanBlob)
	if err != nil {
		return fmt.Errorf("invalid azure blob path: %w", err)
	}
	var reqURL string
	if d.baseURL != "" {
		reqURL = fmt.Sprintf("%s/%s/%s", d.baseURL, url.PathEscape(cfg.Container), escapedBlob)
	} else {
		reqURL = fmt.Sprintf("https://%s.blob.core.windows.net/%s/%s", cfg.AccountName, url.PathEscape(cfg.Container), escapedBlob)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return fmt.Errorf("build azure request: %w", err)
	}

	now := time.Now().UTC().Format(http.TimeFormat)
	req.Header.Set("x-ms-date", now)
	req.Header.Set("x-ms-version", "2020-10-02")

	if cfg.AccountKey != "" {
		keyBytes, err := base64.StdEncoding.DecodeString(cfg.AccountKey)
		if err != nil {
			// Sending the request unsigned would only surface as a baffling 403.
			return fmt.Errorf("azure account_key is not valid base64: %w", err)
		}
		canonicalizedHeaders := fmt.Sprintf("x-ms-date:%s\nx-ms-version:2020-10-02", now)
		// The canonicalized resource is the account plus the request's
		// encoded URI path, which also covers path-style endpoints such as
		// Azurite (/account/account/container/blob) and escaped blob names.
		canonicalizedResource := "/" + cfg.AccountName + req.URL.EscapedPath()
		stringToSign := fmt.Sprintf("GET\n\n\n\n\n\n\n\n\n\n\n\n%s\n%s", canonicalizedHeaders, canonicalizedResource)

		h := hmac.New(sha256.New, keyBytes)
		h.Write([]byte(stringToSign))
		signature := base64.StdEncoding.EncodeToString(h.Sum(nil))

		req.Header.Set("Authorization", fmt.Sprintf("SharedKey %s:%s", cfg.AccountName, signature))
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("execute azure request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("azure blob %q in container %q not found (HTTP 404)", cfg.Blob, cfg.Container)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("azure returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	dir := filepath.Dir(destPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create dest directory: %w", err)
		}
	} else {
		dir = "."
	}

	tmpFile, err := os.CreateTemp(dir, ".lazarus-az-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp download file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	var reader io.Reader = resp.Body
	if d.ProgressWriter != nil {
		pw := &progressTracker{
			writer:     d.ProgressWriter,
			totalBytes: resp.ContentLength,
			startTime:  time.Now(),
		}
		reader = io.TeeReader(resp.Body, pw)
	}

	if _, err := io.Copy(tmpFile, reader); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write downloaded azure blob: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := backup.SetModTime(tmpPath, resp.Header.Get("Last-Modified")); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("move completed download to dest %q: %w", destPath, err)
	}

	if d.ProgressWriter != nil {
		fmt.Fprintln(d.ProgressWriter)
	}
	return nil
}

type progressTracker struct {
	writer      io.Writer
	totalBytes  int64
	copiedBytes int64
	startTime   time.Time
	lastLog     time.Time
}

func (pt *progressTracker) Write(p []byte) (int, error) {
	n := len(p)
	pt.copiedBytes += int64(n)

	now := time.Now()
	if now.Sub(pt.lastLog) >= 500*time.Millisecond || (pt.totalBytes > 0 && pt.copiedBytes == pt.totalBytes) {
		pt.lastLog = now
		elapsed := now.Sub(pt.startTime).Seconds()
		var rate int64
		if elapsed >= 1e-6 {
			r := float64(pt.copiedBytes) / elapsed
			if r > 0 && r < 1e15 {
				rate = int64(r)
			}
		}

		copiedHuman := backup.HumanSize(pt.copiedBytes)
		rateHuman := backup.HumanSize(rate)

		if pt.totalBytes > 0 {
			pct := float64(pt.copiedBytes) / float64(pt.totalBytes) * 100
			totalHuman := backup.HumanSize(pt.totalBytes)
			fmt.Fprintf(pt.writer, "\r[azure] downloading... %s/%s (%.0f%%) at %s/s  ", copiedHuman, totalHuman, pct, rateHuman)
		} else {
			fmt.Fprintf(pt.writer, "\r[azure] downloading... %s at %s/s  ", copiedHuman, rateHuman)
		}
	}
	return n, nil
}

func validAccountName(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return true
}

// escapeBlobPath escapes each segment of a virtual-directory blob name,
// keeping the "/" separators literal as Azure expects and rejecting ".."
// path traversal segments.
func escapeBlobPath(blob string) (string, error) {
	parts := strings.Split(blob, "/")
	for i, p := range parts {
		if p == ".." {
			return "", fmt.Errorf("blob path must not contain '..' segment")
		}
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/"), nil
}
