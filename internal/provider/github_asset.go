package provider

import (
	"context"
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
	URL                string `json:"url"`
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

// UsesGitHubAssetAPI reports whether a github_* remote downloads assets through
// the authenticated asset API: browser_download_url 404s for private repos.
func UsesGitHubAssetAPI(remote models.Remote) bool {
	return remote.GitHubApp != ""
}

// GitHubAssetAPIURL is the asset API download endpoint under a remote's repo
// API base URL.
func GitHubAssetAPIURL(remote models.Remote, id int64) string {
	return strings.TrimRight(remote.BaseURL, "/") + "/releases/assets/" + strconv.FormatInt(id, 10)
}

// DownloadURL is where sync reads the asset from.
func (a GitHubAsset) DownloadURL(remote models.Remote) string {
	if UsesGitHubAssetAPI(remote) && a.ID != 0 {
		return GitHubAssetAPIURL(remote, a.ID)
	}
	return a.BrowserDownloadURL
}

// SetGitHubAssetAccept sets the Accept the asset API needs on an asset download.
func SetGitHubAssetAccept(req *http.Request, remote models.Remote) {
	if UsesGitHubAssetAPI(remote) {
		req.Header.Set("Accept", GitHubAssetAccept)
	}
}

// GitHubAssetIDStale reports whether a synced row must be re-derived to record
// the asset id its remote downloads through.
func GitHubAssetIDStale(remote models.Remote, stored int64, asset GitHubAsset) bool {
	return UsesGitHubAssetAPI(remote) && stored != asset.ID
}

// GitHubAssetUpstream resolves a package download to its asset API URL.
func GitHubAssetUpstream(remote models.Remote, id int64) (Upstream, bool, error) {
	if id == 0 {
		return Upstream{}, false, ErrUpstreamNotFound
	}
	return Upstream{URL: GitHubAssetAPIURL(remote, id), Accept: GitHubAssetAccept}, true, nil
}
