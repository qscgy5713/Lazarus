package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"lazarus/internal/server"
)

var version = "dev"

func main() {
	addr := flag.String("addr", getEnvOrDefault("ADDR", ":8080"), "HTTP listen address (e.g. :8080)")
	apiKey := flag.String("api-key", os.Getenv("SERVER_API_KEY"), "Optional API key for webhook authentication (acts as the admin key when -admin-key is unset)")
	adminKey := flag.String("admin-key", os.Getenv("ADMIN_KEY"), "RBAC admin key: trigger, mute, report ingestion and worker registration")
	viewerKey := flag.String("viewer-key", os.Getenv("VIEWER_KEY"), "RBAC read-only viewer key: dashboard, reports and audit exports")
	stateFile := flag.String("state", getEnvOrDefault("STATE_FILE", "lazarus-server.json"), "Path to persist target states")
	overdueStr := flag.String("overdue", getEnvOrDefault("OVERDUE_THRESHOLD", "26h"), "Threshold after which a target is marked Overdue")
	demoMode := flag.Bool("demo", os.Getenv("DEMO_MODE") == "true" || os.Getenv("DEMO_MODE") == "1", "Seed demo drill records on startup")
	alertWebhook := flag.String("alert-webhook", os.Getenv("ALERT_WEBHOOK_URL"), "Webhook URL for Dead Man's Snitch overdue alerts")
	alertFormat := flag.String("alert-format", getEnvOrDefault("ALERT_FORMAT", "slack"), "Alert format: slack, discord, teams")
	alertIntervalStr := flag.String("alert-interval", getEnvOrDefault("ALERT_INTERVAL", "10m"), "Interval for checking overdue alerts")
	usersFile := flag.String("users-file", os.Getenv("USERS_FILE"), "YAML file of named admin/viewer keys for per-user audit attribution")
	historyLimit := flag.Int("history-limit", 1000, "drill history records retained per target")
	retentionStr := flag.String("retention", getEnvOrDefault("RETENTION", "9600h"), "drop drill history and audit events older than this (default 400 days)")
	leaseStr := flag.String("lease-timeout", getEnvOrDefault("LEASE_TIMEOUT", "2h"), "requeue a worker-claimed drill not reported within this long")
	protectMetrics := flag.Bool("protect-metrics", os.Getenv("PROTECT_METRICS") == "true" || os.Getenv("PROTECT_METRICS") == "1", "require viewer authentication on /metrics when auth is enabled")
	tlsCert := flag.String("tls-cert", os.Getenv("TLS_CERT_FILE"), "path to TLS certificate file to enable HTTPS")
	tlsKey := flag.String("tls-key", os.Getenv("TLS_KEY_FILE"), "path to TLS private key file to enable HTTPS")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("lazarus-server", version)
		return
	}

	if port := os.Getenv("PORT"); port != "" && *addr == ":8080" {
		*addr = ":" + port
	}

	overdueThreshold, err := time.ParseDuration(*overdueStr)
	if err != nil || overdueThreshold <= 0 {
		log.Fatalf("invalid overdue duration %q: must be a positive duration", *overdueStr)
	}

	alertInterval, err := time.ParseDuration(*alertIntervalStr)
	if err != nil || alertInterval <= 0 {
		log.Fatalf("invalid alert interval %q: must be a positive duration", *alertIntervalStr)
	}

	retention, err := time.ParseDuration(*retentionStr)
	if err != nil || retention <= 0 {
		log.Fatalf("invalid retention %q: must be a positive duration", *retentionStr)
	}
	leaseTimeout, err := time.ParseDuration(*leaseStr)
	if err != nil || leaseTimeout <= 0 {
		log.Fatalf("invalid lease timeout %q: must be a positive duration", *leaseStr)
	}
	if *historyLimit <= 0 {
		log.Fatalf("invalid history limit %d: must be positive", *historyLimit)
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		log.Fatalf("both -tls-cert and -tls-key must be provided together")
	}
	var users []server.User
	if *usersFile != "" {
		if users, err = server.LoadUsers(*usersFile); err != nil {
			log.Fatalf("%v", err)
		}
	}

	srv := server.New(server.Config{
		Addr:             *addr,
		APIKey:           *apiKey,
		AdminKey:         *adminKey,
		ViewerKey:        *viewerKey,
		StateFile:        *stateFile,
		OverdueThreshold: overdueThreshold,
		DemoMode:         *demoMode,
		AlertWebhookURL:  *alertWebhook,
		AlertFormat:      *alertFormat,
		AlertInterval:    alertInterval,
		Users:            users,
		HistoryLimit:     *historyLimit,
		Retention:        retention,
		LeaseTimeout:     leaseTimeout,
		ProtectMetrics:   *protectMetrics,
		TLSCertFile:      *tlsCert,
		TLSKeyFile:       *tlsKey,
	})

	scheme := "http"
	if *tlsCert != "" {
		scheme = "https"
	}
	fmt.Println("==========================================================")
	fmt.Printf("⚡ Lazarus Control Plane — Disaster Recovery Dashboard (%s)\n", version)
	displayURL := *addr
	if strings.HasPrefix(displayURL, ":") {
		displayURL = "localhost" + displayURL
	}
	fmt.Printf("   Web Dashboard : %s://%s\n", scheme, displayURL)
	fmt.Printf("   Report Webhook: %s://%s/api/v1/reports\n", scheme, displayURL)
	fmt.Printf("   State File    : %s\n", *stateFile)
	if *demoMode {
		fmt.Println("   Demo Mode     : Active (Preloaded sample drill records)")
	}
	if *apiKey != "" || *adminKey != "" || *viewerKey != "" || len(users) > 0 {
		fmt.Printf("   Authentication: Enabled (%d named user(s); Bearer / X-Lazarus-Key / session cookie)\n", len(users))
	} else {
		fmt.Println("   Authentication: Open (No API Key set — WARNING: set ADMIN_KEY/VIEWER_KEY/USERS_FILE or bind 127.0.0.1 in production)")
	}
	fmt.Println("==========================================================")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case err := <-serverErr:
		if err != nil {
			log.Fatalf("server failed: %v", err)
		}
	case <-ctx.Done():
		fmt.Println("\nReceived shutdown signal, shutting down Lazarus Control Plane gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown error: %v", err)
		}
		<-serverErr
		fmt.Println("Server stopped.")
	}
}

func getEnvOrDefault(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}
