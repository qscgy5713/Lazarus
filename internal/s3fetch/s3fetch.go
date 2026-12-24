// Package s3fetch provides direct downloading of backups from AWS S3,
// Cloudflare R2, MinIO, or any S3-compatible object storage using standard
// AWS Signature Version 4 (SigV4) without external CLI dependencies.
package s3fetch

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

const (
	emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// Downloader handles downloading objects from S3-compatible storage.
type Downloader struct {
	client         *http.Client
	ProgressWriter io.Writer
}

// New creates a new Downloader with default HTTP client.
func New() *Downloader {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &Downloader{
		client: &http.Client{
			// Do not set fixed http.Client.Timeout: for multi-gigabyte backup downloads,
			// a client timeout aborts long-running transfers. Cancellation is governed
			// by the passed-in context.Context instead.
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
						req.Header.Del("x-amz-security-token")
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

// Download fetches the configured S3 object directly to destPath.
func (d *Downloader) Download(ctx context.Context, cfg *config.S3Config, destPath string) error {
	if cfg == nil {
		return fmt.Errorf("s3 config is nil")
	}
	if cfg.Bucket == "" {
		return fmt.Errorf("s3 bucket is required")
	}
	if cfg.Key == "" {
		return fmt.Errorf("s3 key is required")
	}

	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}

	rawURL, host, err := buildURL(cfg)
	if err != nil {
		return fmt.Errorf("build s3 url: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("create s3 request: %w", err)
	}

	now := time.Now().UTC()
	dateStamp := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")

	// Reject half-configured credentials instead of silently falling back to anonymous access.
	if (cfg.AccessKeyID != "") != (cfg.SecretAccessKey != "") {
		return fmt.Errorf("s3 credentials incomplete: both access_key_id and secret_access_key must be set")
	}

	// If credentials are provided, sign with AWS SigV4
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		signRequest(req, cfg, host, region, dateStamp, amzDate)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("s3 get request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("s3 download failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("create dest dir: %w", err)
	}

	// Download to a temporary file in the same directory first, then atomically rename
	tmpFile, err := os.CreateTemp(destDir, ".lazarus-s3-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp download file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	reader := io.Reader(resp.Body)
	if d.ProgressWriter != nil && resp.ContentLength > 0 {
		reader = &progressReader{
			reader:    resp.Body,
			total:     resp.ContentLength,
			out:       d.ProgressWriter,
			startTime: time.Now(),
		}
	}

	if _, err := io.Copy(tmpFile, reader); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write backup file: %w", err)
	}

	if d.ProgressWriter != nil && resp.ContentLength > 0 {
		fmt.Fprintf(d.ProgressWriter, "\n")
	}

	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp backup file: %w", err)
	}

	if err := backup.SetModTime(tmpPath, resp.Header.Get("Last-Modified")); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("finalize backup file: %w", err)
	}

	return nil
}

type progressReader struct {
	reader     io.Reader
	total      int64
	downloaded int64
	out        io.Writer
	startTime  time.Time
	lastReport time.Time
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.reader.Read(p)
	pr.downloaded += int64(n)

	now := time.Now()
	if now.Sub(pr.lastReport) >= 300*time.Millisecond || pr.downloaded == pr.total {
		pr.lastReport = now
		elapsed := now.Sub(pr.startTime).Seconds()
		rateMB := 0.0
		if elapsed > 0 {
			rateMB = (float64(pr.downloaded) / (1024 * 1024)) / elapsed
		}
		pct := float64(pr.downloaded) * 100 / float64(pr.total)
		fmt.Fprintf(pr.out, "\r[s3] downloading... %.1f/%.1f MB (%.0f%%) at %.1f MB/s",
			float64(pr.downloaded)/(1024*1024),
			float64(pr.total)/(1024*1024),
			pct,
			rateMB)
	}

	return n, err
}

func validBucketName(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.HasPrefix(s, "-") || strings.HasSuffix(s, "-") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.' || r == '_') {
			return false
		}
	}
	return true
}

func validRegion(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if !isAlnum && r != '-' {
			return false
		}
		if (i == 0 || i == len(s)-1) && !isAlnum {
			return false
		}
	}
	return true
}

// buildURL constructs the target URL and host header for S3 or S3-compatible endpoints.
func buildURL(cfg *config.S3Config) (string, string, error) {
	if !validBucketName(cfg.Bucket) {
		return "", "", fmt.Errorf("invalid s3 bucket name %q", cfg.Bucket)
	}
	key := strings.TrimPrefix(cfg.Key, "/")
	for _, seg := range strings.Split(key, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("invalid s3 key %q: must not contain '..' segment", cfg.Key)
		}
	}
	encodedKey := uriEncode(key, false)

	if cfg.Endpoint != "" {
		endpoint := strings.TrimRight(cfg.Endpoint, "/")
		u, err := url.Parse(endpoint)
		if err != nil {
			return "", "", fmt.Errorf("invalid endpoint: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return "", "", fmt.Errorf("invalid endpoint %q: must include http/https scheme and host", cfg.Endpoint)
		}
		// Path-style preserving any base path on the custom endpoint
		basePath := strings.TrimRight(u.EscapedPath(), "/")
		rawPath := basePath + "/" + uriEncode(cfg.Bucket, true) + "/" + encodedKey
		return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, rawPath), u.Host, nil
	}

	// Default AWS S3 endpoint
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	if !validRegion(region) {
		return "", "", fmt.Errorf("invalid s3 region %q", region)
	}

	// Buckets with dots in their name cannot use virtual-hosted style over HTTPS
	// because wildcard TLS certificates (*.s3.amazonaws.com) only match a single
	// domain level. Fall back to path-style for dotted buckets so TLS verification succeeds.
	if strings.Contains(cfg.Bucket, ".") {
		var host string
		if region == "us-east-1" {
			host = "s3.amazonaws.com"
		} else {
			host = fmt.Sprintf("s3.%s.amazonaws.com", region)
		}
		return fmt.Sprintf("https://%s/%s/%s", host, uriEncode(cfg.Bucket, true), encodedKey), host, nil
	}

	if region == "us-east-1" {
		host := fmt.Sprintf("%s.s3.amazonaws.com", cfg.Bucket)
		return fmt.Sprintf("https://%s/%s", host, encodedKey), host, nil
	}
	host := fmt.Sprintf("%s.s3.%s.amazonaws.com", cfg.Bucket, region)
	return fmt.Sprintf("https://%s/%s", host, encodedKey), host, nil
}

func signRequest(req *http.Request, cfg *config.S3Config, host, region, dateStamp, amzDate string) {
	req.Host = host
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)
	if cfg.SessionToken != "" {
		req.Header.Set("x-amz-security-token", cfg.SessionToken)
	}

	// Canonical headers
	var signedHeaders string
	var canonicalHeaders string
	if cfg.SessionToken != "" {
		signedHeaders = "host;x-amz-content-sha256;x-amz-date;x-amz-security-token"
		canonicalHeaders = fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\nx-amz-security-token:%s\n",
			host, emptyPayloadHash, amzDate, cfg.SessionToken)
	} else {
		signedHeaders = "host;x-amz-content-sha256;x-amz-date"
		canonicalHeaders = fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n",
			host, emptyPayloadHash, amzDate)
	}

	path := req.URL.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	canonicalURI := uriEncode(path, false)

	canonicalRequest := strings.Join([]string{
		http.MethodGet,
		canonicalURI,
		"", // query string
		canonicalHeaders,
		signedHeaders,
		emptyPayloadHash,
	}, "\n")

	credScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credScope,
		hex.EncodeToString(sha256Hash([]byte(canonicalRequest))),
	}, "\n")

	signingKey := getSignatureKey(cfg.SecretAccessKey, dateStamp, region, "s3")
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cfg.AccessKeyID, credScope, signedHeaders, signature)

	req.Header.Set("Authorization", authHeader)
}

func sha256Hash(data []byte) []byte {
	h := sha256.New()
	h.Write(data)
	return h.Sum(nil)
}

func hmacSHA256(key []byte, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func getSignatureKey(secret, dateStamp, regionName, serviceName string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(regionName))
	kService := hmacSHA256(kRegion, []byte(serviceName))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	return kSigning
}

// uriEncode implements RFC 3986 URI encoding for AWS SigV4 canonical URI.
func uriEncode(input string, encodeSlash bool) string {
	var result strings.Builder
	for i := 0; i < len(input); i++ {
		b := input[i]
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-' || b == '~' || b == '.' {
			result.WriteByte(b)
		} else if b == '/' && !encodeSlash {
			result.WriteByte('/')
		} else {
			result.WriteString(fmt.Sprintf("%%%02X", b))
		}
	}
	return result.String()
}
