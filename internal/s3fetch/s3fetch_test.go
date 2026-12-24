package s3fetch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lazarus/internal/config"
)

func TestDownloader_Success(t *testing.T) {
	content := "dummy backup data"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
			t.Errorf("missing or invalid Authorization header: %s", r.Header.Get("Authorization"))
		}
		if r.Header.Get("x-amz-date") == "" {
			t.Errorf("missing x-amz-date header")
		}
		if r.URL.Path != "/test-bucket/backups/db.sql" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, content)
	}))
	defer server.Close()

	destDir := t.TempDir()
	destPath := filepath.Join(destDir, "downloaded.sql")

	d := New()
	cfg := &config.S3Config{
		Bucket:          "test-bucket",
		Key:             "backups/db.sql",
		Endpoint:        server.URL,
		Region:          "us-east-1",
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}

	err := d.Download(context.Background(), cfg, destPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if string(got) != content {
		t.Fatalf("expected content %q, got %q", content, string(got))
	}
}

func TestDownloader_Errors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "NoSuchKey")
	}))
	defer server.Close()

	destDir := t.TempDir()
	destPath := filepath.Join(destDir, "db.sql")

	d := New()
	cfg := &config.S3Config{
		Bucket:   "test-bucket",
		Key:      "missing.sql",
		Endpoint: server.URL,
	}

	err := d.Download(context.Background(), cfg, destPath)
	if err == nil {
		t.Fatalf("expected error for 404, got nil")
	}
	if !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 in error, got %v", err)
	}
}

func TestDownloader_WithProgress(t *testing.T) {
	content := "large backup dummy content for progress tracking"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, content)
	}))
	defer server.Close()

	destDir := t.TempDir()
	destPath := filepath.Join(destDir, "downloaded.sql")

	var progressBuf bytes.Buffer
	d := New().WithProgressWriter(&progressBuf)

	cfg := &config.S3Config{
		Bucket:   "test-bucket",
		Key:      "db.sql",
		Endpoint: server.URL,
	}

	err := d.Download(context.Background(), cfg, destPath)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}

	if !strings.Contains(progressBuf.String(), "[s3] downloading...") {
		t.Errorf("expected progress output, got: %s", progressBuf.String())
	}
}

func TestBuildURL_DottedBucket(t *testing.T) {
	cfg := &config.S3Config{
		Bucket: "my.company.backup",
		Key:    "daily/db.sql",
		Region: "us-east-1",
	}
	u, host, err := buildURL(cfg)
	if err != nil {
		t.Fatalf("buildURL error: %v", err)
	}
	expected := "https://s3.amazonaws.com/my.company.backup/daily/db.sql"
	if u != expected {
		t.Errorf("url = %q, want %q", u, expected)
	}
	if host != "s3.amazonaws.com" {
		t.Errorf("host = %q, want s3.amazonaws.com", host)
	}

	// Non us-east-1 region
	cfg.Region = "eu-west-1"
	u, host, err = buildURL(cfg)
	if err != nil {
		t.Fatalf("buildURL error: %v", err)
	}
	expected = "https://s3.eu-west-1.amazonaws.com/my.company.backup/daily/db.sql"
	if u != expected {
		t.Errorf("url = %q, want %q", u, expected)
	}
	if host != "s3.eu-west-1.amazonaws.com" {
		t.Errorf("host = %q, want s3.eu-west-1.amazonaws.com", host)
	}
}

// Without this, max_age judges a months-old object by its download time.
func TestDownloadKeepsObjectModTime(t *testing.T) {
	want := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", want.Format(http.TimeFormat))
		_, _ = io.WriteString(w, "data")
	}))
	defer server.Close()
	dest := filepath.Join(t.TempDir(), "d.sql")
	cfg := &config.S3Config{Bucket: "b", Key: "k", Endpoint: server.URL, Region: "us-east-1", AccessKeyID: "a", SecretAccessKey: "s"}
	if err := New().Download(context.Background(), cfg, dest); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(want) {
		t.Errorf("mtime = %s, want %s", info.ModTime(), want)
	}
}
