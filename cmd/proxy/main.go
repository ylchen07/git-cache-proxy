package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/i3d/git-cache-proxy/internal/config"
	"github.com/i3d/git-cache-proxy/internal/git"
	"github.com/i3d/git-cache-proxy/internal/lfs"
	"github.com/i3d/git-cache-proxy/internal/storage"
	"github.com/i3d/git-cache-proxy/internal/webhook"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	// Flags
	configPath := flag.String("config", "config.json", "path to config file")
	selfURL := flag.String("self-url", "", "external URL of this proxy (e.g., https://git-emea.company.com)")
	webhookSecret := flag.String("webhook-secret", "", "GitLab webhook secret token")
	debug := flag.Bool("debug", false, "enable debug logging")
	showVersion := flag.Bool("version", false, "show version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("git-cache-proxy %s (commit: %s, built: %s)\n", version, commit, buildDate)
		os.Exit(0)
	}

	// Setup logging
	if *debug {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	} else {
		log.SetFlags(log.LstdFlags)
	}

	log.Printf("[INFO] starting git-cache-proxy version=%s config=%s", version, *configPath)

	// Load config
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("[FATAL] failed to load config: %v", err)
	}

	// Override self URL from flag if provided
	if *selfURL == "" {
		*selfURL = fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
	}

	// Initialize storage
	store, err := storage.NewLocalStore(cfg.Cache.LFSPath)
	if err != nil {
		log.Fatalf("[FATAL] failed to initialize storage: %v", err)
	}

	// Initialize mirror manager
	mirrorManager, err := git.NewMirrorManager(cfg)
	if err != nil {
		log.Fatalf("[FATAL] failed to initialize mirror manager: %v", err)
	}

	// Initialize LFS proxy
	lfsProxy := lfs.NewProxy(cfg, store, *selfURL)

	// Initialize webhook handler
	webhookHandler := webhook.NewHandler(mirrorManager, *webhookSecret)

	// Create main handler that routes requests
	handler := &mainHandler{
		mirrorManager:  mirrorManager,
		lfsProxy:       lfsProxy,
		webhookHandler: webhookHandler,
		version:        version,
	}

	// Start server
	srv := &http.Server{
		Addr:         cfg.ListenAddr(),
		Handler:      handler,
		ReadTimeout:  cfg.GetReadTimeout(),
		WriteTimeout: cfg.GetWriteTimeout(),
	}

	// Start periodic mirror sync
	ctx, cancel := context.WithCancel(context.Background())
	go mirrorManager.StartPeriodicSync(ctx)

	// Graceful shutdown
	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("[INFO] server listening addr=%s", cfg.ListenAddr())
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[FATAL] server error: %v", err)
		}
	}()

	<-done
	log.Printf("[INFO] shutting down...")

	cancel() // Stop periodic sync

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("[ERROR] shutdown error: %v", err)
	}

	log.Printf("[INFO] server stopped")
}

// mainHandler routes requests to the appropriate handler
type mainHandler struct {
	mirrorManager  *git.MirrorManager
	lfsProxy       *lfs.Proxy
	webhookHandler *webhook.Handler
	version        string
}

func (h *mainHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Log request
	start := time.Now()
	defer func() {
		log.Printf("[DEBUG] %s %s %v", r.Method, r.URL.Path, time.Since(start))
	}()

	path := r.URL.Path

	// Health check
	if path == "/health" {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","version":"` + h.version + `"}`))
		return
	}

	// Webhook endpoints
	if len(path) >= 8 && path[:8] == "/webhook" {
		h.webhookHandler.ServeHTTP(w, r)
		return
	}

	// Check if it's a git protocol request (info/refs, git-upload-pack, git-receive-pack)
	if h.mirrorManager.Handles(path) {
		h.mirrorManager.ServeHTTP(w, r)
		return
	}

	// Check if it's an LFS request (contains /info/lfs/)
	if containsLFS(path) {
		h.lfsProxy.ServeHTTP(w, r)
		return
	}

	// Default: try git mirror (will 404 if not a valid path)
	h.mirrorManager.ServeHTTP(w, r)
}

func containsLFS(path string) bool {
	return len(path) > 10 && (contains(path, "/info/lfs/") || contains(path, "/lfs/objects"))
}

func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
