package provider

import (
	"context"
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

type repoStateStore struct {
	GitHubAssetStore
	private bool
	etag    string
	err     error
}

func (s repoStateStore) GitHubRepoState(context.Context, models.PackageType, string) (bool, string, error) {
	return s.private, s.etag, s.err
}

func TestStoredGitHubPrivate(t *testing.T) {
	app := models.Remote{Name: "r", PackageType: models.PackageGitHubRPM, GitHubApp: "ci"}
	for _, c := range []struct {
		name          string
		remote        models.Remote
		store         any
		private, know bool
	}{
		{"no app", models.Remote{Name: "r"}, nil, false, true},
		{"no store", app, nil, false, false},
		{"never recorded", app, repoStateStore{}, false, false},
		{"recorded private", app, repoStateStore{private: true, etag: `"e"`}, true, true},
		{"recorded public", app, repoStateStore{etag: `"e"`}, false, true},
	} {
		private, known, err := StoredGitHubPrivate(context.Background(), c.remote, c.store)
		if err != nil || private != c.private || known != c.know {
			t.Errorf("%s: = %v, %v, %v; want %v, %v", c.name, private, known, err, c.private, c.know)
		}
	}
	if _, _, err := StoredGitHubPrivate(context.Background(), app, repoStateStore{err: errors.New("db down")}); err == nil {
		t.Error("store error must surface")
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
