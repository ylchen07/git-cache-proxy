package lfs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/i3d/git-cache-proxy/internal/config"
	"github.com/i3d/git-cache-proxy/internal/storage"
)

// BatchRequest is the LFS batch API request
type BatchRequest struct {
	Operation string       `json:"operation"` // "download" or "upload"
	Transfers []string     `json:"transfers,omitempty"`
	Ref       *Ref         `json:"ref,omitempty"`
	Objects   []ObjectSpec `json:"objects"`
	HashAlgo  string       `json:"hash_algo,omitempty"`
}

type Ref struct {
	Name string `json:"name"`
}

type ObjectSpec struct {
	OID  string `json:"oid"`
	Size int64  `json:"size"`
}

// BatchResponse is the LFS batch API response
type BatchResponse struct {
	Transfer string           `json:"transfer,omitempty"`
	Objects  []ObjectResponse `json:"objects"`
	HashAlgo string           `json:"hash_algo,omitempty"`
}

type ObjectResponse struct {
	OID           string            `json:"oid"`
	Size          int64             `json:"size"`
	Authenticated bool              `json:"authenticated,omitempty"`
	Actions       map[string]Action `json:"actions,omitempty"`
	Error         *ObjectError      `json:"error,omitempty"`
}

type Action struct {
	Href      string            `json:"href"`
	Header    map[string]string `json:"header,omitempty"`
	ExpiresIn int               `json:"expires_in,omitempty"`
	ExpiresAt string            `json:"expires_at,omitempty"`
}

type ObjectError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Proxy handles LFS requests, caching objects locally
type Proxy struct {
	cfg        *config.Config
	store      storage.Store
	httpClient *http.Client
	selfURL    string // URL where this proxy is accessible

	// Route patterns
	batchPattern  *regexp.Regexp
	objectPattern *regexp.Regexp
}

func NewProxy(cfg *config.Config, store storage.Store, selfURL string) *Proxy {
	return &Proxy{
		cfg:   cfg,
		store: store,
		httpClient: &http.Client{
			Timeout: 10 * time.Minute,
		},
		selfURL:       strings.TrimSuffix(selfURL, "/"),
		batchPattern:  regexp.MustCompile(`^/(.+?)/([^/]+?)(?:\.git)?/info/lfs/objects/batch$`),
		objectPattern: regexp.MustCompile(`^/(.+?)/([^/]+?)(?:\.git)?/info/lfs/objects/([a-f0-9]+)$`),
	}
}

// ServeHTTP implements http.Handler
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Match batch endpoint
	if matches := p.batchPattern.FindStringSubmatch(path); matches != nil {
		namespace := matches[1]
		repo := strings.TrimSuffix(matches[2], ".git")
		if r.Method == http.MethodPost {
			p.handleBatch(w, r, namespace, repo)
			return
		}
	}

	// Match object endpoint
	if matches := p.objectPattern.FindStringSubmatch(path); matches != nil {
		namespace := matches[1]
		repo := strings.TrimSuffix(matches[2], ".git")
		oid := matches[3]
		switch r.Method {
		case http.MethodGet:
			p.handleDownload(w, r, namespace, repo, oid)
			return
		case http.MethodPut:
			p.handleUpload(w, r, namespace, repo, oid)
			return
		}
	}

	http.NotFound(w, r)
}

func (p *Proxy) handleBatch(w http.ResponseWriter, r *http.Request, namespace, repo string) {
	log.Printf("[DEBUG] handling LFS batch request namespace=%s repo=%s", namespace, repo)

	// Parse request
	var req BatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// For uploads, proxy directly to GitLab (we don't cache uploads)
	if req.Operation == "upload" {
		p.proxyBatchToOrigin(w, r, namespace, repo, &req)
		return
	}

	// For downloads, check cache and rewrite URLs
	resp := p.processBatchDownload(r.Context(), namespace, repo, &req, r.Header.Get("Authorization"))

	w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
	json.NewEncoder(w).Encode(resp)
}

func (p *Proxy) processBatchDownload(ctx context.Context, namespace, repo string, req *BatchRequest, authHeader string) *BatchResponse {
	resp := &BatchResponse{
		Transfer: "basic",
		Objects:  make([]ObjectResponse, 0, len(req.Objects)),
		HashAlgo: "sha256",
	}

	for _, obj := range req.Objects {
		objResp := ObjectResponse{
			OID:           obj.OID,
			Size:          obj.Size,
			Authenticated: true,
		}

		// Check if we have it cached
		exists, err := p.store.Exists(ctx, obj.OID)
		if err != nil {
			log.Printf("[WARN] error checking cache oid=%s: %v", obj.OID, err)
		}

		if exists {
			// Serve from local cache
			log.Printf("[DEBUG] cache hit oid=%s", obj.OID)
			objResp.Actions = map[string]Action{
				"download": {
					Href:      fmt.Sprintf("%s/%s/%s/info/lfs/objects/%s", p.selfURL, namespace, repo, obj.OID),
					ExpiresIn: 3600,
				},
			}
		} else {
			// Cache miss - fetch from origin, cache it, then serve locally
			log.Printf("[DEBUG] cache miss - will fetch from origin oid=%s", obj.OID)

			// Pre-fetch and cache the object
			go p.prefetchObject(context.Background(), namespace, repo, obj.OID, obj.Size, authHeader)

			// Return URL to our proxy (which will wait for prefetch or fetch on demand)
			objResp.Actions = map[string]Action{
				"download": {
					Href:      fmt.Sprintf("%s/%s/%s/info/lfs/objects/%s", p.selfURL, namespace, repo, obj.OID),
					ExpiresIn: 3600,
				},
			}
		}

		resp.Objects = append(resp.Objects, objResp)
	}

	return resp
}

func (p *Proxy) prefetchObject(ctx context.Context, namespace, repo, oid string, size int64, authHeader string) {
	// Check again in case another goroutine already fetched it
	exists, _ := p.store.Exists(ctx, oid)
	if exists {
		return
	}

	originURL := fmt.Sprintf("%s/%s/%s.git/info/lfs/objects/batch", p.cfg.GitLab.URL, namespace, repo)

	// Request just this object from origin
	batchReq := BatchRequest{
		Operation: "download",
		Objects:   []ObjectSpec{{OID: oid, Size: size}},
	}
	body, _ := json.Marshal(batchReq)

	req, err := http.NewRequestWithContext(ctx, "POST", originURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("[ERROR] failed to create origin request oid=%s: %v", oid, err)
		return
	}

	req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	req.Header.Set("Accept", "application/vnd.git-lfs+json")

	// Use service token for origin requests
	req.Header.Set("Authorization", "Bearer "+p.cfg.GitLab.ServiceToken)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		log.Printf("[ERROR] failed to request from origin oid=%s: %v", oid, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[ERROR] origin returned error oid=%s status=%d", oid, resp.StatusCode)
		return
	}

	var batchResp BatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&batchResp); err != nil {
		log.Printf("[ERROR] failed to decode origin response oid=%s: %v", oid, err)
		return
	}

	if len(batchResp.Objects) == 0 || batchResp.Objects[0].Actions == nil {
		log.Printf("[ERROR] no download action in origin response oid=%s", oid)
		return
	}

	downloadAction, ok := batchResp.Objects[0].Actions["download"]
	if !ok {
		log.Printf("[ERROR] no download action in origin response oid=%s", oid)
		return
	}

	// Download the actual object
	p.downloadAndCache(ctx, oid, size, downloadAction)
}

func (p *Proxy) downloadAndCache(ctx context.Context, oid string, size int64, action Action) {
	req, err := http.NewRequestWithContext(ctx, "GET", action.Href, nil)
	if err != nil {
		log.Printf("[ERROR] failed to create download request oid=%s: %v", oid, err)
		return
	}

	for k, v := range action.Header {
		req.Header.Set(k, v)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		log.Printf("[ERROR] failed to download from origin oid=%s: %v", oid, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[ERROR] download failed oid=%s status=%d", oid, resp.StatusCode)
		return
	}

	if err := p.store.Put(ctx, oid, size, resp.Body); err != nil {
		log.Printf("[ERROR] failed to cache object oid=%s: %v", oid, err)
		return
	}

	log.Printf("[INFO] cached object from origin oid=%s size=%d", oid, size)
}

func (p *Proxy) handleDownload(w http.ResponseWriter, r *http.Request, namespace, repo, oid string) {
	ctx := r.Context()

	log.Printf("[DEBUG] handling LFS download oid=%s", oid)

	// Try to get from cache
	reader, size, err := p.store.Get(ctx, oid)
	if err == nil {
		defer reader.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
		io.Copy(w, reader)
		return
	}

	// Not in cache - fetch from origin and stream through while caching
	log.Printf("[DEBUG] object not in cache, fetching from origin oid=%s", oid)

	// Get download URL from origin
	originURL := fmt.Sprintf("%s/%s/%s.git/info/lfs/objects/batch", p.cfg.GitLab.URL, namespace, repo)
	batchReq := BatchRequest{
		Operation: "download",
		Objects:   []ObjectSpec{{OID: oid, Size: 0}}, // Size unknown
	}
	body, _ := json.Marshal(batchReq)

	req, _ := http.NewRequestWithContext(ctx, "POST", originURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	req.Header.Set("Accept", "application/vnd.git-lfs+json")
	req.Header.Set("Authorization", "Bearer "+p.cfg.GitLab.ServiceToken)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		http.Error(w, "failed to reach origin", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	var batchResp BatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&batchResp); err != nil {
		http.Error(w, "invalid origin response", http.StatusBadGateway)
		return
	}

	if len(batchResp.Objects) == 0 {
		http.Error(w, "object not found", http.StatusNotFound)
		return
	}

	objResp := batchResp.Objects[0]
	if objResp.Error != nil {
		http.Error(w, objResp.Error.Message, objResp.Error.Code)
		return
	}

	downloadAction, ok := objResp.Actions["download"]
	if !ok {
		http.Error(w, "no download action", http.StatusNotFound)
		return
	}

	// Fetch and stream to client while caching
	dlReq, _ := http.NewRequestWithContext(ctx, "GET", downloadAction.Href, nil)
	for k, v := range downloadAction.Header {
		dlReq.Header.Set(k, v)
	}

	dlResp, err := p.httpClient.Do(dlReq)
	if err != nil {
		http.Error(w, "failed to download from origin", http.StatusBadGateway)
		return
	}
	defer dlResp.Body.Close()

	// Stream to client
	w.Header().Set("Content-Type", "application/octet-stream")
	if dlResp.ContentLength > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", dlResp.ContentLength))
	}

	// TODO: Tee to cache while streaming (for now, just stream)
	io.Copy(w, dlResp.Body)
}

func (p *Proxy) handleUpload(w http.ResponseWriter, r *http.Request, namespace, repo, oid string) {
	log.Printf("[DEBUG] proxying LFS upload to origin oid=%s", oid)

	// Uploads go directly to origin - we just proxy through
	// For now, return 501 - uploads should go directly to origin
	http.Error(w, "uploads should go directly to origin GitLab", http.StatusNotImplemented)
}

func (p *Proxy) proxyBatchToOrigin(w http.ResponseWriter, r *http.Request, namespace, repo string, req *BatchRequest) {
	originURL := fmt.Sprintf("%s/%s/%s.git/info/lfs/objects/batch", p.cfg.GitLab.URL, namespace, repo)

	body, _ := json.Marshal(req)
	proxyReq, _ := http.NewRequestWithContext(r.Context(), "POST", originURL, bytes.NewReader(body))
	proxyReq.Header.Set("Content-Type", "application/vnd.git-lfs+json")
	proxyReq.Header.Set("Accept", "application/vnd.git-lfs+json")

	// Forward auth header or use service token
	if auth := r.Header.Get("Authorization"); auth != "" {
		proxyReq.Header.Set("Authorization", auth)
	} else {
		proxyReq.Header.Set("Authorization", "Bearer "+p.cfg.GitLab.ServiceToken)
	}

	resp, err := p.httpClient.Do(proxyReq)
	if err != nil {
		http.Error(w, "failed to reach origin", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}
