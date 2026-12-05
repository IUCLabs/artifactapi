package provider

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/testsupport"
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

type flipStore struct {
	testsupport.RepoVisibility
}

func (*flipStore) HasMissingGitHubAssetIDs(context.Context, models.PackageType, string) (bool, error) {
	return false, nil
}

func (*flipStore) SetGitHubAssetID(context.Context, models.PackageType, string, string, int64) error {
	return nil
}

type flipEvictor struct {
	failOn string
	paths  []string
}

func (e *flipEvictor) Evict(_ context.Context, remoteName, path string) error {
	if remoteName == e.failOn {
		return errors.New("redis down")
	}
	e.paths = append(e.paths, remoteName+"/"+path)
	return nil
}

func (e *flipEvictor) EvictRemote(ctx context.Context, remoteName string) error {
	return e.Evict(ctx, remoteName, "*")
}

func flipFixture(t *testing.T) (*testsupport.PrivateGitHub, models.Remote, http.Header) {
	t.Helper()
	g := testsupport.NewPrivateGitHub(t, "ghs_app", false, nil)
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: g.BaseURL(), ReleasesRemote: "github", GitHubApp: "ci"}
	return g, remote, http.Header{"Authorization": {"Bearer ghs_app"}}
}

func TestFetchGitHubRepoPrivateFlipEvictsReleasesRemotePrefix(t *testing.T) {
	g, remote, hdr := flipFixture(t)
	g.SetPublic()
	store, ev := &flipStore{}, &flipEvictor{}
	ctx := context.Background()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("public sync: %v", err)
	}
	g.SetPrivate()
	private, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev)
	if err != nil || !private {
		t.Fatalf("flip = %v, %v", private, err)
	}
	want := []string{"acme-rpm/*", "github/acme/tools/releases/download/*"}
	if !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("evicted %v, want %v", ev.paths, want)
	}
}

func TestFetchGitHubRepoPrivateReleasesRemoteEvictFailureKeepsFlag(t *testing.T) {
	g, remote, hdr := flipFixture(t)
	g.SetPublic()
	store, ev := &flipStore{}, &flipEvictor{failOn: "github"}
	ctx := context.Background()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("public sync: %v", err)
	}
	g.SetPrivate()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err == nil {
		t.Fatal("failed releases_remote eviction must fail the sync")
	}
	if private, _, _ := store.GitHubRepoState(ctx, remote.PackageType, remote.Name); private {
		t.Fatal("failed releases_remote eviction must not record private")
	}

	ev.failOn = ""
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if private, _, _ := store.GitHubRepoState(ctx, remote.PackageType, remote.Name); !private {
		t.Fatal("retry did not record private")
	}
	if n := len(ev.paths); n == 0 || ev.paths[n-1] != "github/acme/tools/releases/download/*" {
		t.Fatalf("retry evicted %v", ev.paths)
	}
}

func TestFetchGitHubRepoPrivateNoFlipLeavesReleasesRemote(t *testing.T) {
	g, remote, hdr := flipFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		stored bool
		public bool
	}{
		{"private→public", true, true},
		{"public→public", false, true},
	} {
		store, ev := &flipStore{}, &flipEvictor{}
		if err := store.SetGitHubRepoState(ctx, remote.PackageType, remote.Name, tc.stored, ""); err != nil {
			t.Fatal(err)
		}
		if tc.public {
			g.SetPublic()
		}
		if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(ev.paths) != 0 {
			t.Fatalf("%s evicted %v", tc.name, ev.paths)
		}
	}
}

func TestFetchGitHubRepoPrivateFlipWithoutReleasesRemote(t *testing.T) {
	g, remote, hdr := flipFixture(t)
	remote.ReleasesRemote = ""
	g.SetPublic()
	store, ev := &flipStore{}, &flipEvictor{}
	ctx := context.Background()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("public sync: %v", err)
	}
	g.SetPrivate()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("flip: %v", err)
	}
	if want := []string{"acme-rpm/*"}; !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("evicted %v, want %v", ev.paths, want)
	}
}

func TestGitHubRepoPath(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.github.com/repos/acme/tools":  "acme/tools",
		"https://api.github.com/repos/acme/tools/": "acme/tools",
		"http://127.0.0.1:1/repos/a/b":             "a/b",
	} {
		if got, err := githubRepoPath(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"https://api.github.com/acme/tools", "https://api.github.com/repos/acme", "://bad"} {
		if got, err := githubRepoPath(in); err == nil {
			t.Errorf("%q = %q, want error", in, got)
		}
	}
}
