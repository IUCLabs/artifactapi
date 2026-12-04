package provider

import (
	"errors"
	"reflect"
	"testing"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestGitHubAssetUpstreamZeroID(t *testing.T) {
	remote := models.Remote{PackageType: models.PackageGitHubRPM, BaseURL: "https://api.github.com/repos/a/b", ReleasesRemote: "github", GitHubApp: "ci"}

	up, err := GitHubAssetUpstream(remote, GitHubAssetRef{}, "a/x.rpm", "https://aa/")
	if err != nil || up.Redirect != "https://aa/api/v1/remote/github/a/x.rpm" {
		t.Fatalf("public = %+v, %v; want redirect", up, err)
	}

	remote.GitHubPrivate = true
	if up, err := GitHubAssetUpstream(remote, GitHubAssetRef{}, "a/x.rpm", "https://aa/"); !errors.Is(err, ErrUpstreamPending) {
		t.Fatalf("private = %+v, %v; want ErrUpstreamPending", up, err)
	}
	up, err = GitHubAssetUpstream(remote, GitHubAssetRef{ID: 7, Size: 3}, "a/x.rpm", "https://aa/")
	if err != nil || up != (Upstream{URL: "https://api.github.com/repos/a/b/releases/assets/7", Accept: GitHubAssetAccept, Size: 3}) {
		t.Fatalf("private with id = %+v, %v", up, err)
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
