package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// GitHubAssetAccept makes the release asset API answer with the asset bytes,
// directly or via a 302 to a pre-signed URL, instead of its JSON description.
const GitHubAssetAccept = "application/octet-stream"

// GitHubAsset is a release asset as listed by the GitHub releases API.
type GitHubAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
}

// GitHubAssetRef is the release asset recorded on a synced metadata row.
type GitHubAssetRef struct {
	ID   int64
	Size int64
}

// RPMAssetReader and DebAssetReader look up the release asset recorded for a
// synced package file, ErrUpstreamNotFound when the file has no row.
type RPMAssetReader interface {
	RPMAsset(ctx context.Context, repoName, filePath string) (GitHubAssetRef, error)
}

type DebAssetReader interface {
	DebAsset(ctx context.Context, repoName, filePath string) (GitHubAssetRef, error)
}

// GitHubAssetStore keeps what a github_* sync learns for private-repo
// downloads: the repo's visibility and ETag, and each row's release asset id.
type GitHubAssetStore interface {
	GitHubRepoState(ctx context.Context, pt models.PackageType, remoteName string) (private bool, etag string, err error)
	SetGitHubRepoState(ctx context.Context, pt models.PackageType, remoteName string, private bool, etag string) error
	HasMissingGitHubAssetIDs(ctx context.Context, pt models.PackageType, repoName string) (bool, error)
	SetGitHubAssetID(ctx context.Context, pt models.PackageType, repoName, filePath string, id int64) error
}

// GitHubPrivateDownloads reports whether downloads from remote go through the
// asset API: only a GitHub App remote whose last sync saw a private repo does.
func GitHubPrivateDownloads(remote models.Remote) bool {
	return remote.GitHubApp != "" && remote.GitHubPrivate
}

// ReleasesEvictMarker records that a private remote's repo downloads may still
// be cached in its releases_remote, so later syncs repeat that eviction.
type ReleasesEvictMarker interface {
	ReleasesEvictPending(ctx context.Context, pt models.PackageType, remoteName string) (bool, error)
	SetReleasesEvictPending(ctx context.Context, pt models.PackageType, remoteName string, pending bool) error
}

// FetchGitHubRepoPrivate reads the repo's private flag from GET base_url and
// records it on store. It sends the stored repo ETag, so an unchanged repo is
// an uncounted 304 answered from the stored flag. A public→private flip first
// evicts every download the remote cached, and the repo's downloads in its
// releases_remote, and records nothing if that fails. Once the flag is
// recorded the releases_remote eviction runs again, since that remote served
// the repo until then, and is retried by later syncs until it succeeds.
func FetchGitHubRepoPrivate(ctx context.Context, client *http.Client, remote models.Remote, hdr http.Header, store any, ev CacheEvictor) (bool, error) {
	s, hasStore := store.(GitHubAssetStore)
	marker, hasMarker := store.(ReleasesEvictMarker)
	hasMarker = hasMarker && hasStore
	var stored, pending bool
	var etag string
	if hasStore {
		var err error
		if stored, etag, err = s.GitHubRepoState(ctx, remote.PackageType, remote.Name); err != nil {
			return false, err
		}
	}
	if hasMarker {
		var err error
		if pending, err = marker.ReleasesEvictPending(ctx, remote.PackageType, remote.Name); err != nil {
			return false, err
		}
	}
	u := strings.TrimRight(remote.BaseURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if etag != "" && !pending {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && etag != "" && !pending {
		return stored, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, NewUpstreamStatusError("github repo API "+u, resp)
	}
	var repo struct {
		Private  *bool  `json:"private"`
		FullName string `json:"full_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&repo); err != nil {
		return false, fmt.Errorf("decode repo: %w", err)
	}
	if repo.Private == nil {
		return false, errors.New("github repo API " + u + ": no private field")
	}
	flip := hasStore && !stored && *repo.Private && ev != nil
	evictShared := (flip || pending && *repo.Private && ev != nil) && remote.ReleasesRemote != ""
	if evictShared && !githubFullName.MatchString(repo.FullName) {
		return false, fmt.Errorf("github repo API %s: bad full_name %q", u, repo.FullName)
	}
	if flip {
		if err := ev.EvictRemote(ctx, remote.Name); err != nil {
			return false, fmt.Errorf("evict %s on public→private flip: %w", remote.Name, err)
		}
		if err := evictReleasesRemote(ctx, ev, store, remote, repo.FullName); err != nil {
			return false, err
		}
	}
	if hasMarker && evictShared && !pending {
		if err := marker.SetReleasesEvictPending(ctx, remote.PackageType, remote.Name, true); err != nil {
			return false, err
		}
	}
	if hasStore {
		if err := s.SetGitHubRepoState(ctx, remote.PackageType, remote.Name, *repo.Private, resp.Header.Get("ETag")); err != nil {
			return false, err
		}
	}
	if evictShared {
		if err := evictReleasesRemote(ctx, ev, store, remote, repo.FullName); err != nil {
			slog.Error("releases_remote eviction after private flip failed; retrying next sync", "remote", remote.Name, "releases_remote", remote.ReleasesRemote, "error", err)
			return false, err
		}
	}
	if hasMarker && (evictShared || pending && (!*repo.Private || remote.ReleasesRemote == "")) {
		if err := marker.SetReleasesEvictPending(ctx, remote.PackageType, remote.Name, false); err != nil {
			return false, err
		}
	}
	return *repo.Private, nil
}

// ErrRemoteNotFound is wrapped by a CacheEvictor error for a remote that does
// not exist.
var ErrRemoteNotFound = errors.New("remote not found")

// ReleaseDownloadLister lists up to limit paths remoteName cached whose
// percent-decoded, lowercased start, after any leading slashes, is
// "<lowercased fullName>/releases/download/".
type ReleaseDownloadLister interface {
	ReleaseDownloadPaths(ctx context.Context, remoteName, fullName string, limit int) ([]string, error)
}

var (
	releaseEvictBatch      = 500
	releaseEvictMaxBatches = 20
)

var githubFullName = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// evictReleasesRemote drops the repo's release downloads that the shared
// releases_remote cached while the repo was public, under the canonical
// full_name and under any other casing or encoding a client requested.
func evictReleasesRemote(ctx context.Context, ev CacheEvictor, store any, remote models.Remote, fullName string) error {
	if remote.ReleasesRemote == "" {
		return nil
	}
	for _, prefix := range []string{fullName + "/releases/download/*", "/" + fullName + "/releases/download/*"} {
		if err := ev.Evict(ctx, remote.ReleasesRemote, prefix); errors.Is(err, ErrRemoteNotFound) {
			return nil
		} else if err != nil {
			return fmt.Errorf("evict %s/%s on public→private flip: %w", remote.ReleasesRemote, prefix, err)
		}
	}
	l, ok := store.(ReleaseDownloadLister)
	if !ok {
		return nil
	}
	for range releaseEvictMaxBatches {
		paths, err := l.ReleaseDownloadPaths(ctx, remote.ReleasesRemote, fullName, releaseEvictBatch)
		if err != nil {
			return fmt.Errorf("list %s downloads of %s: %w", remote.ReleasesRemote, fullName, err)
		}
		for _, p := range paths {
			if err := ev.Evict(ctx, remote.ReleasesRemote, p); err != nil {
				return fmt.Errorf("evict %s/%s on public→private flip: %w", remote.ReleasesRemote, p, err)
			}
		}
		if len(paths) < releaseEvictBatch {
			return nil
		}
	}
	left, err := l.ReleaseDownloadPaths(ctx, remote.ReleasesRemote, fullName, 1)
	if err != nil {
		return fmt.Errorf("list %s downloads of %s: %w", remote.ReleasesRemote, fullName, err)
	}
	if len(left) == 0 {
		return nil
	}
	return fmt.Errorf("%s still caches downloads of %s after %d evictions", remote.ReleasesRemote, fullName, releaseEvictBatch*releaseEvictMaxBatches)
}

// CacheEvictor drops a remote path, or everything a remote cached, from every
// cache layer.
type CacheEvictor interface {
	Evict(ctx context.Context, remoteName, path string) error
	EvictRemote(ctx context.Context, remoteName string) error
}

// EvictGitHubDownload drops the bytes a private remote cached for a download
// whose metadata row is being deleted or re-derived, so the cache cannot serve
// an asset that no longer matches the index.
func EvictGitHubDownload(ctx context.Context, ev CacheEvictor, remote models.Remote, private bool, cachePath string) error {
	if !private || ev == nil {
		return nil
	}
	if err := ev.Evict(ctx, remote.Name, cachePath); err != nil {
		return fmt.Errorf("evict %s: %w", cachePath, err)
	}
	return nil
}

// SkipStaleETag drops a private remote's releases ETag while any synced row
// lacks an asset id, so the next listing is read in full and records them.
func SkipStaleETag(ctx context.Context, remote models.Remote, private bool, store any, etag string) (string, error) {
	s, ok := store.(GitHubAssetStore)
	if !private || etag == "" || !ok {
		return etag, nil
	}
	missing, err := s.HasMissingGitHubAssetIDs(ctx, remote.PackageType, remote.Name)
	if err != nil || missing {
		return "", err
	}
	return etag, nil
}

// SetGitHubAssetID records a changed asset id on an existing row of an app remote.
func SetGitHubAssetID(ctx context.Context, remote models.Remote, store any, filePath string, stored int64, asset GitHubAsset) error {
	s, ok := store.(GitHubAssetStore)
	if remote.GitHubApp == "" || stored == asset.ID || !ok {
		return nil
	}
	return s.SetGitHubAssetID(ctx, remote.PackageType, remote.Name, filePath, asset.ID)
}

// GitHubAssetAPIURL is the asset API download endpoint under a remote's repo
// API base URL.
func GitHubAssetAPIURL(remote models.Remote, id int64) string {
	return strings.TrimRight(remote.BaseURL, "/") + "/releases/assets/" + strconv.FormatInt(id, 10)
}

// DownloadURL is where sync reads the asset from: the asset API for a private
// repo, whose browser_download_url 404s.
func (a GitHubAsset) DownloadURL(remote models.Remote, private bool) string {
	if private && a.ID != 0 {
		return GitHubAssetAPIURL(remote, a.ID)
	}
	return a.BrowserDownloadURL
}

// SetGitHubAssetAccept sets the Accept the asset API needs on an asset download.
func SetGitHubAssetAccept(req *http.Request) {
	if strings.Contains(req.URL.Path, "/releases/assets/") {
		req.Header.Set("Accept", GitHubAssetAccept)
	}
}

// GitHubAssetUpstream resolves a download to its asset API URL, or
// ErrUpstreamPending until sync records the row's asset id.
func GitHubAssetUpstream(remote models.Remote, asset GitHubAssetRef) (Upstream, error) {
	if asset.ID == 0 {
		return Upstream{}, ErrUpstreamPending
	}
	return Upstream{URL: GitHubAssetAPIURL(remote, asset.ID), Accept: GitHubAssetAccept, Size: asset.Size}, nil
}

// GitHubDownloadPath is the path a private remote caches a download under: the
// request path with dot-segments collapsed.
func GitHubDownloadPath(p string) string {
	return strings.TrimPrefix(path.Clean("/"+p), "/")
}
