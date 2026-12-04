package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// RPMAssetIDReader and DebAssetIDReader look up the release asset id recorded
// for a synced package file, returning 0 when there is none.
type RPMAssetIDReader interface {
	RPMAssetID(ctx context.Context, repoName, filePath string) (int64, error)
}

type DebAssetIDReader interface {
	DebAssetID(ctx context.Context, repoName, filePath string) (int64, error)
}

// GitHubAssetStore keeps what a github_* sync learns for private-repo
// downloads: the repo's visibility and each row's release asset id.
type GitHubAssetStore interface {
	GitHubRepoPrivate(ctx context.Context, pt models.PackageType, remoteName string) (bool, error)
	SetGitHubRepoPrivate(ctx context.Context, pt models.PackageType, remoteName string, private bool) error
	HasMissingGitHubAssetIDs(ctx context.Context, pt models.PackageType, repoName string) (bool, error)
	SetGitHubAssetID(ctx context.Context, pt models.PackageType, repoName, filePath string, id int64) error
}

// GitHubRepoPrivate reports whether downloads from remote go through the asset
// API: only a GitHub App remote whose last sync saw a private repo does.
func GitHubRepoPrivate(ctx context.Context, remote models.Remote, store any) (bool, error) {
	s, ok := store.(GitHubAssetStore)
	if remote.GitHubApp == "" || !ok {
		return false, nil
	}
	return s.GitHubRepoPrivate(ctx, remote.PackageType, remote.Name)
}

// FetchGitHubRepoPrivate reads the repo's private flag from GET base_url and
// records it on store.
func FetchGitHubRepoPrivate(ctx context.Context, client *http.Client, remote models.Remote, hdr http.Header, store any) (bool, error) {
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
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, NewUpstreamStatusError("github repo API "+u, resp)
	}
	var repo struct {
		Private *bool `json:"private"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&repo); err != nil {
		return false, fmt.Errorf("decode repo: %w", err)
	}
	if repo.Private == nil {
		return false, errors.New("github repo API " + u + ": no private field")
	}
	if s, ok := store.(GitHubAssetStore); ok {
		if err := s.SetGitHubRepoPrivate(ctx, remote.PackageType, remote.Name, *repo.Private); err != nil {
			return false, err
		}
	}
	return *repo.Private, nil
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

// GitHubAssetUpstream resolves a private-repo download to its asset API URL,
// or, with no recorded asset id, to the releases_remote redirect.
func GitHubAssetUpstream(remote models.Remote, id int64, filePath, proxyBaseURL string) (Upstream, bool, error) {
	if id != 0 {
		return Upstream{URL: GitHubAssetAPIURL(remote, id), Accept: GitHubAssetAccept}, true, nil
	}
	if remote.ReleasesRemote == "" {
		return Upstream{}, false, fmt.Errorf("%s remote has no releases_remote configured for downloads", remote.PackageType)
	}
	loc := strings.TrimRight(proxyBaseURL, "/") + "/api/v1/remote/" + remote.ReleasesRemote + "/" + strings.TrimLeft(filePath, "/")
	return Upstream{Redirect: loc}, true, nil
}
