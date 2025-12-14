package webhook

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/i3d/git-cache-proxy/internal/git"
)

// Handler handles GitLab webhooks
type Handler struct {
	mirrorManager *git.MirrorManager
	secretToken   string // GitLab webhook secret token
}

// GitLabPushEvent represents a GitLab push webhook payload
type GitLabPushEvent struct {
	ObjectKind string `json:"object_kind"`
	EventName  string `json:"event_name"`
	Ref        string `json:"ref"`
	Project    struct {
		ID                int    `json:"id"`
		Name              string `json:"name"`
		PathWithNamespace string `json:"path_with_namespace"` // e.g., "group/subgroup/repo"
		WebURL            string `json:"web_url"`
	} `json:"project"`
	Commits []struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	} `json:"commits"`
}

func NewHandler(mm *git.MirrorManager, secretToken string) *Handler {
	return &Handler{
		mirrorManager: mm,
		secretToken:   secretToken,
	}
}

// ServeHTTP implements http.Handler
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/webhook")

	switch {
	case path == "/gitlab" && r.Method == http.MethodPost:
		h.handleGitLab(w, r)
	case path == "/health" && r.Method == http.MethodGet:
		h.handleHealth(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) handleGitLab(w http.ResponseWriter, r *http.Request) {
	// Verify webhook token if configured
	if h.secretToken != "" {
		token := r.Header.Get("X-Gitlab-Token")
		if subtle.ConstantTimeCompare([]byte(token), []byte(h.secretToken)) != 1 {
			log.Printf("[WARN] invalid webhook token")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	// Read body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Printf("[ERROR] failed to read webhook body: %v", err)
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	// Parse event
	var event GitLabPushEvent
	if err := json.Unmarshal(body, &event); err != nil {
		log.Printf("[ERROR] failed to parse webhook payload: %v", err)
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	// Only handle push events
	if event.ObjectKind != "push" && event.EventName != "push" {
		log.Printf("[DEBUG] ignoring non-push event event=%s", event.ObjectKind)
		w.WriteHeader(http.StatusOK)
		return
	}

	log.Printf("[INFO] received push webhook project=%s ref=%s commits=%d",
		event.Project.PathWithNamespace, event.Ref, len(event.Commits))

	// Extract namespace and repo from path_with_namespace
	// GitLab format: "group/subgroup/repo" or "group/repo"
	namespace, repo := parseProjectPath(event.Project.PathWithNamespace)

	// Queue sync
	h.mirrorManager.QueueSync(namespace, repo)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// parseProjectPath splits "group/subgroup/repo" into namespace and repo
// For simple "group/repo", namespace is "group" and repo is "repo"
// For nested "group/subgroup/repo", namespace is "group/subgroup" and repo is "repo"
func parseProjectPath(path string) (namespace, repo string) {
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return "", path
	}
	repo = parts[len(parts)-1]
	namespace = strings.Join(parts[:len(parts)-1], "/")
	return namespace, repo
}
