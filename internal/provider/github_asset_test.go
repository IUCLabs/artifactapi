package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestGitHubAssetUpstreamZeroID(t *testing.T) {
	remote := models.Remote{PackageType: models.PackageGitHubRPM, BaseURL: "https://api.github.com/repos/a/b", ReleasesRemote: "github", GitHubApp: "ci", GitHubPrivate: true}

	if up, err := GitHubAssetUpstream(remote, GitHubAssetRef{}); !errors.Is(err, ErrUpstreamPending) {
		t.Fatalf("no id = %+v, %v; want ErrUpstreamPending", up, err)
	}
	up, err := GitHubAssetUpstream(remote, GitHubAssetRef{ID: 7, Size: 3})
	if err != nil || up != (Upstream{URL: "https://api.github.com/repos/a/b/releases/assets/7", Accept: GitHubAssetAccept, Size: 3}) {
		t.Fatalf("with id = %+v, %v", up, err)
	}
}

func TestApkNameVersions(t *testing.T) {
	names, versions := ApkNameVersions("py3-foo-1.2-r0.apk")
	wantNames := []string{"py3", "py3-foo", "py3-foo-1.2"}
	wantVersions := []string{"foo-1.2-r0", "1.2-r0", "r0"}
	if !reflect.DeepEqual(names, wantNames) || !reflect.DeepEqual(versions, wantVersions) {
		t.Fatalf("= %v, %v; want %v, %v", names, versions, wantNames, wantVersions)
	}
	for _, b := range []string{"foo.rpm", "-1.0.apk", "foo-.apk", "foo.apk"} {
		if names, _ := ApkNameVersions(b); len(names) != 0 {
			t.Errorf("%q: names %v, want none", b, names)
		}
	}
}

func TestFetchGitHubRepoPrivateRecordsUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4321")
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	t.Cleanup(srv.Close)
	remote := models.Remote{Name: "repo-private-metrics", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, GitHubApp: "repoapi"}

	private, err := FetchGitHubRepoPrivate(context.Background(), srv.Client(), nil, remote, nil, nil, nil)
	if err != nil || !private {
		t.Fatalf("= %v, %v; want true", private, err)
	}
	if got := testutil.ToFloat64(metrics.UpstreamRequests.WithLabelValues(remote.Name, "2xx")); got != 1 {
		t.Errorf("upstream requests = %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.GitHubRateLimitRemaining.WithLabelValues("app/repoapi")); got != 4321 {
		t.Errorf("rate limit remaining = %v, want 4321", got)
	}
}
