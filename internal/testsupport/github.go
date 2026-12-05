package testsupport

import (
	"bytes"
	"context"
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

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// PrivateGitHub fakes a private repo's releases at /repos/acme/tools. Its
// browser_download_url 404s; assets download only from /releases/assets/{id}
// with the bearer token and Accept: application/octet-stream, served directly
// or as a 302 to a pre-signed URL on another host that rejects credentials.
// SetPublic turns it into a public repo whose browser downloads work.
type PrivateGitHub struct {
	api       *httptest.Server
	presigned *httptest.Server
	token     string
	redirect  bool
	public    bool
	ids       map[string]int64
	blobs     map[int64][]byte
	names     map[int64]string

	mu            sync.Mutex
	nextID        int64
	assetHits     int
	presignedHits int
	browserHits   int
	repoHits      int
	repo304s      int
}

// ReleasesETag is the fixed ETag of the fake's releases listing.
const ReleasesETag = `"releases-v1"`

// NewPrivateGitHub serves assets (filename -> bytes) in one release, tag v1.
// redirect selects the 302-to-presigned variant of the asset API.
func NewPrivateGitHub(t *testing.T, token string, redirect bool, assets map[string][]byte) *PrivateGitHub {
	t.Helper()
	g := &PrivateGitHub{token: token, redirect: redirect, ids: map[string]int64{}, blobs: map[int64][]byte{}, names: map[int64]string{}, nextID: 9001}
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		g.add(name, assets[name])
	}

	g.presigned = httptest.NewServer(http.HandlerFunc(g.servePresigned))
	t.Cleanup(g.presigned.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/acme/tools", g.serveRepo)
	mux.HandleFunc("/repos/acme/tools/releases", g.serveReleases)
	mux.HandleFunc("/repos/acme/tools/releases/assets/", g.serveAsset)
	mux.HandleFunc("/acme/tools/releases/download/", g.serveBrowser)
	g.api = httptest.NewServer(mux)
	t.Cleanup(g.api.Close)
	return g
}

// SetPublic makes the repo public: the repo API reports private=false and
// browser downloads serve the assets.
func (g *PrivateGitHub) SetPublic() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.public = true
}

// SetPrivate makes the repo private again.
func (g *PrivateGitHub) SetPrivate() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.public = false
}

func (g *PrivateGitHub) add(name string, body []byte) {
	id := g.nextID
	g.nextID++
	g.ids[name], g.blobs[id], g.names[id] = id, body, name
}

// Replace re-uploads name with new bytes under a new asset id, as deleting and
// re-uploading a release asset does.
func (g *PrivateGitHub) Replace(name string, body []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.remove(name)
	g.add(name, body)
}

// Remove deletes name from the release.
func (g *PrivateGitHub) Remove(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.remove(name)
}

func (g *PrivateGitHub) remove(name string) {
	id := g.ids[name]
	delete(g.ids, name)
	delete(g.blobs, id)
	delete(g.names, id)
}

func (g *PrivateGitHub) isPublic() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.public
}

func (g *PrivateGitHub) serveRepo(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+g.token {
		http.NotFound(w, r)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.repoHits++
	etag := `"repo-private"`
	if g.public {
		etag = `"repo-public"`
	}
	if r.Header.Get("If-None-Match") == etag {
		g.repo304s++
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "acme/tools", "private": !g.public})
}

// RepoHits returns the repo API request count and how many were 304s.
func (g *PrivateGitHub) RepoHits() (total, notModified int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.repoHits, g.repo304s
}

func (g *PrivateGitHub) serveBrowser(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.browserHits++
	g.mu.Unlock()
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	g.mu.Lock()
	id, ok := g.ids[name]
	body := g.blobs[id]
	g.mu.Unlock()
	if !ok || !g.isPublic() {
		http.NotFound(w, r)
		return
	}
	serveBlob(w, r, name, body)
}

// BaseURL is the repo API URL a github_* remote is configured with.
func (g *PrivateGitHub) BaseURL() string { return g.api.URL + "/repos/acme/tools" }

// AssetID returns the release asset id of a served filename.
func (g *PrivateGitHub) AssetID(name string) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ids[name]
}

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
	g.mu.Lock()
	defer g.mu.Unlock()
	etag := ReleasesETag
	if g.nextID != 9001+int64(len(g.ids)) {
		etag = `"releases-` + strconv.FormatInt(g.nextID, 10) + `"`
	}
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	var assets []map[string]any
	for id, name := range g.names {
		sum := sha256.Sum256(g.blobs[id])
		assets = append(assets, map[string]any{
			"id":                   id,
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
	g.mu.Lock()
	body, ok := g.blobs[id]
	name := g.names[id]
	g.mu.Unlock()
	if !ok || r.Header.Get("Authorization") != "Bearer "+g.token {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Accept") != "application/octet-stream" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": name})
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
	serveBlob(w, r, name, body)
}

func (g *PrivateGitHub) servePresigned(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/blob/"), 10, 64)
	g.mu.Lock()
	body, ok := g.blobs[id]
	name := g.names[id]
	g.mu.Unlock()
	if !ok || r.Header.Get("Authorization") != "" || r.URL.Query().Get("X-Amz-Signature") == "" {
		http.Error(w, "bad presigned request", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	g.presignedHits++
	g.mu.Unlock()
	serveBlob(w, r, name, body)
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

// RepoVisibility is an in-memory record of github_* repo visibility and repo
// ETag for fake metadata stores.
type RepoVisibility struct {
	mu      sync.Mutex
	private map[string]bool
	etag    map[string]string
	pending map[string]bool
}

func (v *RepoVisibility) GitHubRepoState(_ context.Context, _ models.PackageType, remoteName string) (bool, string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.private[remoteName], v.etag[remoteName], nil
}

func (v *RepoVisibility) SetGitHubRepoState(_ context.Context, _ models.PackageType, remoteName string, private bool, etag string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.private == nil {
		v.private, v.etag = map[string]bool{}, map[string]string{}
	}
	v.private[remoteName], v.etag[remoteName] = private, etag
	return nil
}

func (v *RepoVisibility) ReleasesEvictPending(_ context.Context, _ models.PackageType, remoteName string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pending[remoteName], nil
}

func (v *RepoVisibility) SetReleasesEvictPending(_ context.Context, _ models.PackageType, remoteName string, pending bool) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pending == nil {
		v.pending = map[string]bool{}
	}
	v.pending[remoteName] = pending
	return nil
}

// FlipEvictions is what a public→private flip evicts when nothing is listed:
// the remote, then the repo's releases_remote prefixes before and after the
// flag is recorded.
func FlipEvictions(remoteName, releasesRemote, fullName string) []string {
	shared := []string{releasesRemote + "/" + fullName + "/releases/download/*", releasesRemote + "//" + fullName + "/releases/download/*"}
	return append(append([]string{remoteName + "/*"}, shared...), shared...)
}

// EvictRecorder is a provider.CacheEvictor that records the paths it evicts
// and fails with Err when set.
type EvictRecorder struct {
	mu    sync.Mutex
	Err   error
	paths []string
}

func (e *EvictRecorder) Evict(_ context.Context, remoteName, path string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Err != nil {
		return e.Err
	}
	e.paths = append(e.paths, remoteName+"/"+path)
	return nil
}

func (e *EvictRecorder) EvictRemote(ctx context.Context, remoteName string) error {
	return e.Evict(ctx, remoteName, "*")
}

// Paths returns the evicted "remote/path" keys in order.
func (e *EvictRecorder) Paths() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.paths...)
}
