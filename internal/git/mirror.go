package git

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/i3d/git-cache-proxy/internal/config"
)

// MirrorManager manages local git mirrors
type MirrorManager struct {
	cfg       *config.Config
	mu        sync.RWMutex
	mirrors   map[string]*Mirror // keyed by "namespace/repo"
	syncQueue chan string

	// Route patterns
	infoRefsPattern    *regexp.Regexp
	uploadPackPattern  *regexp.Regexp
	receivePackPattern *regexp.Regexp
}

type Mirror struct {
	Namespace      string
	Repo           string
	LocalPath      string
	LastSync       time.Time
	SyncInProgress bool
	mu             sync.Mutex
}

func NewMirrorManager(cfg *config.Config) (*MirrorManager, error) {
	if err := os.MkdirAll(cfg.Mirrors.BasePath, 0755); err != nil {
		return nil, fmt.Errorf("creating mirrors base path: %w", err)
	}

	mm := &MirrorManager{
		cfg:                cfg,
		mirrors:            make(map[string]*Mirror),
		syncQueue:          make(chan string, 100),
		infoRefsPattern:    regexp.MustCompile(`^/(.+?)/([^/]+?)(?:\.git)?/info/refs$`),
		uploadPackPattern:  regexp.MustCompile(`^/(.+?)/([^/]+?)(?:\.git)?/git-upload-pack$`),
		receivePackPattern: regexp.MustCompile(`^/(.+?)/([^/]+?)(?:\.git)?/git-receive-pack$`),
	}

	// Start background sync worker
	go mm.syncWorker()

	return mm, nil
}

func (mm *MirrorManager) mirrorKey(namespace, repo string) string {
	return fmt.Sprintf("%s/%s", namespace, repo)
}

func (mm *MirrorManager) mirrorPath(namespace, repo string) string {
	return filepath.Join(mm.cfg.Mirrors.BasePath, namespace, repo+".git")
}

// ServeHTTP implements http.Handler
func (mm *MirrorManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Match info/refs endpoint
	if matches := mm.infoRefsPattern.FindStringSubmatch(path); matches != nil {
		namespace := matches[1]
		repo := strings.TrimSuffix(matches[2], ".git")
		mm.handleInfoRefs(w, r, namespace, repo)
		return
	}

	// Match git-upload-pack endpoint
	if matches := mm.uploadPackPattern.FindStringSubmatch(path); matches != nil {
		namespace := matches[1]
		repo := strings.TrimSuffix(matches[2], ".git")
		if r.Method == http.MethodPost {
			mm.handleUploadPack(w, r, namespace, repo)
			return
		}
	}

	// Match git-receive-pack endpoint
	if matches := mm.receivePackPattern.FindStringSubmatch(path); matches != nil {
		namespace := matches[1]
		repo := strings.TrimSuffix(matches[2], ".git")
		if r.Method == http.MethodPost {
			mm.handleReceivePack(w, r, namespace, repo)
			return
		}
	}

	// Not a git request, pass through
	http.NotFound(w, r)
}

// GetOrCreateMirror returns an existing mirror or creates a new one
func (mm *MirrorManager) GetOrCreateMirror(ctx context.Context, namespace, repo string) (*Mirror, error) {
	key := mm.mirrorKey(namespace, repo)

	mm.mu.RLock()
	mirror, exists := mm.mirrors[key]
	mm.mu.RUnlock()

	if exists {
		return mirror, nil
	}

	mm.mu.Lock()
	defer mm.mu.Unlock()

	// Double-check after acquiring write lock
	if mirror, exists = mm.mirrors[key]; exists {
		return mirror, nil
	}

	// Create new mirror
	mirror = &Mirror{
		Namespace: namespace,
		Repo:      repo,
		LocalPath: mm.mirrorPath(namespace, repo),
	}

	// Check if mirror already exists on disk
	if _, err := os.Stat(mirror.LocalPath); err == nil {
		log.Printf("[INFO] found existing mirror on disk path=%s", mirror.LocalPath)
		mm.mirrors[key] = mirror
		return mirror, nil
	}

	// Clone new mirror
	if err := mm.cloneMirror(ctx, mirror); err != nil {
		return nil, fmt.Errorf("cloning mirror: %w", err)
	}

	mm.mirrors[key] = mirror
	return mirror, nil
}

func (mm *MirrorManager) cloneMirror(ctx context.Context, mirror *Mirror) error {
	log.Printf("[INFO] cloning new mirror namespace=%s repo=%s", mirror.Namespace, mirror.Repo)

	// Create parent directory
	if err := os.MkdirAll(filepath.Dir(mirror.LocalPath), 0755); err != nil {
		return fmt.Errorf("creating parent directory: %w", err)
	}

	originURL := mm.originURL(mirror.Namespace, mirror.Repo)

	// Clone as mirror
	cmd := exec.CommandContext(ctx, "git", "clone", "--mirror", originURL, mirror.LocalPath)
	cmd.Env = append(os.Environ(), mm.gitAuthEnv()...)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git clone failed: %s: %w", string(output), err)
	}

	mirror.LastSync = time.Now()
	log.Printf("[INFO] mirror cloned successfully path=%s", mirror.LocalPath)
	return nil
}

// SyncMirror fetches updates from origin
func (mm *MirrorManager) SyncMirror(ctx context.Context, namespace, repo string) error {
	mirror, err := mm.GetOrCreateMirror(ctx, namespace, repo)
	if err != nil {
		return err
	}

	mirror.mu.Lock()
	if mirror.SyncInProgress {
		mirror.mu.Unlock()
		log.Printf("[DEBUG] sync already in progress, skipping repo=%s", repo)
		return nil
	}
	mirror.SyncInProgress = true
	mirror.mu.Unlock()

	defer func() {
		mirror.mu.Lock()
		mirror.SyncInProgress = false
		mirror.mu.Unlock()
	}()

	log.Printf("[DEBUG] syncing mirror namespace=%s repo=%s", namespace, repo)

	cmd := exec.CommandContext(ctx, "git", "-C", mirror.LocalPath, "fetch", "--prune", "origin")
	cmd.Env = append(os.Environ(), mm.gitAuthEnv()...)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git fetch failed: %s: %w", string(output), err)
	}

	mirror.LastSync = time.Now()
	log.Printf("[INFO] mirror synced namespace=%s repo=%s", namespace, repo)

	return nil
}

// QueueSync adds a repo to the sync queue (called by webhook handler)
func (mm *MirrorManager) QueueSync(namespace, repo string) {
	key := mm.mirrorKey(namespace, repo)
	select {
	case mm.syncQueue <- key:
		log.Printf("[DEBUG] queued for sync repo=%s", key)
	default:
		log.Printf("[WARN] sync queue full, dropping repo=%s", key)
	}
}

func (mm *MirrorManager) syncWorker() {
	for key := range mm.syncQueue {
		parts := strings.SplitN(key, "/", 2)
		if len(parts) != 2 {
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		if err := mm.SyncMirror(ctx, parts[0], parts[1]); err != nil {
			log.Printf("[ERROR] sync failed repo=%s: %v", key, err)
		}
		cancel()
	}
}

// StartPeriodicSync starts a background goroutine that syncs all mirrors periodically
func (mm *MirrorManager) StartPeriodicSync(ctx context.Context) {
	interval := mm.cfg.GetSyncInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mm.syncAll(ctx)
		}
	}
}

func (mm *MirrorManager) syncAll(ctx context.Context) {
	mm.mu.RLock()
	keys := make([]string, 0, len(mm.mirrors))
	for k := range mm.mirrors {
		keys = append(keys, k)
	}
	mm.mu.RUnlock()

	for _, key := range keys {
		parts := strings.SplitN(key, "/", 2)
		if len(parts) != 2 {
			continue
		}

		if err := mm.SyncMirror(ctx, parts[0], parts[1]); err != nil {
			log.Printf("[ERROR] periodic sync failed repo=%s: %v", key, err)
		}
	}
}

func (mm *MirrorManager) originURL(namespace, repo string) string {
	// Use token in URL for HTTPS auth
	baseURL := strings.TrimPrefix(mm.cfg.GitLab.URL, "https://")
	baseURL = strings.TrimPrefix(baseURL, "http://")
	return fmt.Sprintf("https://oauth2:%s@%s/%s/%s.git",
		mm.cfg.GitLab.ServiceToken, baseURL, namespace, repo)
}

func (mm *MirrorManager) gitAuthEnv() []string {
	return []string{
		"GIT_ASKPASS=echo",
		"GIT_TERMINAL_PROMPT=0",
	}
}

func (mm *MirrorManager) handleInfoRefs(w http.ResponseWriter, r *http.Request, namespace, repo string) {
	service := r.URL.Query().Get("service")

	log.Printf("[DEBUG] handling info/refs namespace=%s repo=%s service=%s", namespace, repo, service)

	// For push (git-receive-pack), proxy to origin
	if service == "git-receive-pack" {
		mm.proxyToOrigin(w, r, namespace, repo)
		return
	}

	// For fetch (git-upload-pack), serve from local mirror
	if service != "git-upload-pack" {
		http.Error(w, "service not supported", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	mirror, err := mm.GetOrCreateMirror(ctx, namespace, repo)
	if err != nil {
		log.Printf("[ERROR] failed to get mirror: %v", err)
		http.Error(w, "failed to get repository", http.StatusInternalServerError)
		return
	}

	// Run git-upload-pack --stateless-rpc --advertise-refs
	cmd := exec.CommandContext(ctx, "git-upload-pack", "--stateless-rpc", "--advertise-refs", mirror.LocalPath)
	output, err := cmd.Output()
	if err != nil {
		log.Printf("[ERROR] git-upload-pack failed: %v", err)
		http.Error(w, "git-upload-pack failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
	w.Header().Set("Cache-Control", "no-cache")

	// Write packet line header
	pktLine := "# service=git-upload-pack\n"
	fmt.Fprintf(w, "%04x%s", len(pktLine)+4, pktLine)
	w.Write([]byte("0000")) // flush-pkt
	w.Write(output)
}

func (mm *MirrorManager) handleUploadPack(w http.ResponseWriter, r *http.Request, namespace, repo string) {
	log.Printf("[DEBUG] handling git-upload-pack namespace=%s repo=%s", namespace, repo)

	ctx := r.Context()
	mirror, err := mm.GetOrCreateMirror(ctx, namespace, repo)
	if err != nil {
		log.Printf("[ERROR] failed to get mirror: %v", err)
		http.Error(w, "failed to get repository", http.StatusInternalServerError)
		return
	}

	cmd := exec.CommandContext(ctx, "git-upload-pack", "--stateless-rpc", mirror.LocalPath)
	cmd.Stdin = r.Body

	output, err := cmd.Output()
	if err != nil {
		log.Printf("[ERROR] git-upload-pack failed: %v", err)
		http.Error(w, "git-upload-pack failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(output)
}

func (mm *MirrorManager) handleReceivePack(w http.ResponseWriter, r *http.Request, namespace, repo string) {
	log.Printf("[DEBUG] proxying git-receive-pack to origin namespace=%s repo=%s", namespace, repo)

	// Push operations go to origin
	mm.proxyToOrigin(w, r, namespace, repo)
}

func (mm *MirrorManager) proxyToOrigin(w http.ResponseWriter, r *http.Request, namespace, repo string) {
	// Build origin URL
	path := r.URL.Path
	lastSlash := strings.LastIndex(path, "/")
	suffix := path[lastSlash:]

	originURL := fmt.Sprintf("%s/%s/%s.git%s", mm.cfg.GitLab.URL, namespace, repo, suffix)
	if r.URL.RawQuery != "" {
		originURL += "?" + r.URL.RawQuery
	}

	log.Printf("[DEBUG] proxying to origin url=%s", originURL)

	proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, originURL, r.Body)
	if err != nil {
		http.Error(w, "failed to create proxy request", http.StatusInternalServerError)
		return
	}

	// Copy headers
	for k, v := range r.Header {
		proxyReq.Header[k] = v
	}

	// Use service token if no auth provided
	if proxyReq.Header.Get("Authorization") == "" {
		proxyReq.Header.Set("Authorization", "Bearer "+mm.cfg.GitLab.ServiceToken)
	}

	client := &http.Client{Timeout: 10 * time.Minute}
	resp, err := client.Do(proxyReq)
	if err != nil {
		log.Printf("[ERROR] failed to proxy to origin: %v", err)
		http.Error(w, "failed to reach origin", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Copy response headers
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)

	// Stream response body
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if err != nil {
			break
		}
	}
}

// Handles determines if the path is a git protocol request
func (mm *MirrorManager) Handles(path string) bool {
	return mm.infoRefsPattern.MatchString(path) ||
		mm.uploadPackPattern.MatchString(path) ||
		mm.receivePackPattern.MatchString(path)
}
