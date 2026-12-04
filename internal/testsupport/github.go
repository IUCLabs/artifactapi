package testsupport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// PrivateGitHub fakes a private repo's releases at /repos/acme/tools. Its
// browser_download_url 404s; assets download only from /releases/assets/{id}
// with the bearer token and Accept: application/octet-stream, served directly
// or as a 302 to a pre-signed URL on another host that rejects credentials.
type PrivateGitHub struct {
	api       *httptest.Server
	presigned *httptest.Server
	token     string
	redirect  bool
	ids       map[string]int64
	blobs     map[int64][]byte
	names     map[int64]string

	mu            sync.Mutex
	assetHits     int
	presignedHits int
	browserHits   int
}

// NewPrivateGitHub serves assets (filename -> bytes) in one release, tag v1.
// redirect selects the 302-to-presigned variant of the asset API.
func NewPrivateGitHub(t *testing.T, token string, redirect bool, assets map[string][]byte) *PrivateGitHub {
	t.Helper()
	g := &PrivateGitHub{token: token, redirect: redirect, ids: map[string]int64{}, blobs: map[int64][]byte{}, names: map[int64]string{}}
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	sort.Strings(names)
	for i, name := range names {
		id := int64(9001 + i)
		g.ids[name], g.blobs[id], g.names[id] = id, assets[name], name
	}

	g.presigned = httptest.NewServer(http.HandlerFunc(g.servePresigned))
	t.Cleanup(g.presigned.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/tools/releases", g.serveReleases)
	mux.HandleFunc("/repos/acme/tools/releases/assets/", g.serveAsset)
	mux.HandleFunc("/acme/tools/releases/download/", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		g.browserHits++
		g.mu.Unlock()
		http.NotFound(w, nil)
	})
	g.api = httptest.NewServer(mux)
	t.Cleanup(g.api.Close)
	return g
}

// BaseURL is the repo API URL a github_* remote is configured with.
func (g *PrivateGitHub) BaseURL() string { return g.api.URL + "/repos/acme/tools" }

// AssetID returns the release asset id of a served filename.
func (g *PrivateGitHub) AssetID(name string) int64 { return g.ids[name] }

// DownloadPath is the github-relative browser path of a served filename.
func (g *PrivateGitHub) DownloadPath(name string) string {
	return "acme/tools/releases/download/v1/" + name
}

func (g *PrivateGitHub) serveReleases(w http.ResponseWriter, r *http.Request) {
	if p := r.URL.Query().Get("page"); p != "" && p != "1" {
		_, _ = w.Write([]byte("[]"))
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+g.token {
		http.NotFound(w, r)
		return
	}
	var assets []map[string]any
	for id, name := range g.names {
		sum := sha256.Sum256(g.blobs[id])
		assets = append(assets, map[string]any{
			"id":                   id,
			"url":                  g.BaseURL() + "/releases/assets/" + strconv.FormatInt(id, 10),
			"name":                 name,
			"size":                 len(g.blobs[id]),
			"browser_download_url": g.api.URL + "/" + g.DownloadPath(name),
			"digest":               "sha256:" + hex.EncodeToString(sum[:]),
		})
	}
	_ = json.NewEncoder(w).Encode([]map[string]any{{"tag_name": "v1", "draft": false, "assets": assets}})
}

func (g *PrivateGitHub) serveAsset(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/repos/acme/tools/releases/assets/"), 10, 64)
	body, ok := g.blobs[id]
	if !ok || r.Header.Get("Authorization") != "Bearer "+g.token {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Accept") != "application/octet-stream" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": g.names[id]})
		return
	}
	g.mu.Lock()
	g.assetHits++
	g.mu.Unlock()
	if g.redirect {
		// A different hostname, so the client must drop Authorization.
		loc := strings.Replace(g.presigned.URL, "127.0.0.1", "localhost", 1) + "/blob/" + strconv.FormatInt(id, 10) + "?X-Amz-Signature=x"
		http.Redirect(w, r, loc, http.StatusFound)
		return
	}
	serveBlob(w, r, g.names[id], body)
}

func (g *PrivateGitHub) servePresigned(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/blob/"), 10, 64)
	body, ok := g.blobs[id]
	if !ok || r.Header.Get("Authorization") != "" || r.URL.Query().Get("X-Amz-Signature") == "" {
		http.Error(w, "bad presigned request", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	g.presignedHits++
	g.mu.Unlock()
	serveBlob(w, r, g.names[id], body)
}

func serveBlob(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
}

// Hits returns the asset API, presigned and browser download request counts.
func (g *PrivateGitHub) Hits() (asset, presigned, browser int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.assetHits, g.presignedHits, g.browserHits
}
