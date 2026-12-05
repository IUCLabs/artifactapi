package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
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
	err    error
	paths  []string
}

func (e *flipEvictor) Evict(_ context.Context, remoteName, path string) error {
	if remoteName == e.failOn {
		if e.err != nil {
			return e.err
		}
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
	if want := testsupport.FlipEvictions("acme-rpm", "github", "acme/tools"); !reflect.DeepEqual(ev.paths, want) {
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
	want := testsupport.FlipEvictions("acme-rpm", "github", "acme/tools")
	if n := len(ev.paths); n < len(want) || !reflect.DeepEqual(ev.paths[n-len(want):], want) {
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

func flipRepoServer(t *testing.T, fullName string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	var private atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"full_name": fullName, "private": private.Load()})
	}))
	t.Cleanup(srv.Close)
	return srv, &private
}

func flip(t *testing.T, remote models.Remote, private *atomic.Bool, store any, ev CacheEvictor) error {
	t.Helper()
	ctx := context.Background()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, nil, store, ev); err != nil {
		t.Fatalf("public sync: %v", err)
	}
	private.Store(true)
	_, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, nil, store, ev)
	return err
}

func TestFetchGitHubRepoPrivateFlipUsesFullName(t *testing.T) {
	srv, private := flipRepoServer(t, "Acme/Tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL + "/repos/ACME/TOOLS", ReleasesRemote: "github", GitHubApp: "ci"}
	ev := &flipEvictor{}
	if err := flip(t, remote, private, &flipStore{}, ev); err != nil {
		t.Fatal(err)
	}
	if want := testsupport.FlipEvictions("acme-rpm", "github", "Acme/Tools"); !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("evicted %v, want %v", ev.paths, want)
	}
}

func TestFetchGitHubRepoPrivateFlipRejectsBadFullName(t *testing.T) {
	for _, name := range []string{"", "acme", "acme/tools/x", "acme/*", "acme/../x/y"} {
		srv, private := flipRepoServer(t, name)
		remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
		store, ev := &flipStore{}, &flipEvictor{}
		if err := flip(t, remote, private, store, ev); err == nil {
			t.Fatalf("full_name %q: flip succeeded, evicted %v", name, ev.paths)
		}
		if p, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); p {
			t.Fatalf("full_name %q: flip recorded", name)
		}
		if len(ev.paths) != 0 {
			t.Fatalf("full_name %q: evicted %v", name, ev.paths)
		}
	}
}

func TestFetchGitHubRepoPrivateFlipMissingReleasesRemote(t *testing.T) {
	srv, private := flipRepoServer(t, "acme/tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "gone", GitHubApp: "ci"}
	store := &flipStore{}
	ev := &flipEvictor{failOn: "gone", err: fmt.Errorf("wrapped: %w", ErrRemoteNotFound)}
	if err := flip(t, remote, private, store, ev); err != nil {
		t.Fatalf("flip with a missing releases_remote: %v", err)
	}
	if p, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); !p {
		t.Fatal("flip not recorded")
	}
	if want := []string{"acme-rpm/*"}; !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("evicted %v, want %v", ev.paths, want)
	}
}

type listingStore struct {
	flipStore
	cached []string
	calls  int
	err    error
}

func (s *listingStore) ReleaseDownloadPaths(_ context.Context, remoteName, fullName string, limit int) ([]string, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	if remoteName != "github" || fullName != "acme/tools" {
		return nil, fmt.Errorf("listed %s %s", remoteName, fullName)
	}
	n := min(limit, len(s.cached))
	out := s.cached[:n]
	s.cached = s.cached[n:]
	return out, nil
}

func TestFetchGitHubRepoPrivateFlipEvictsListedVariants(t *testing.T) {
	srv, private := flipRepoServer(t, "acme/tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
	store := &listingStore{cached: []string{"ACME/TOOLS/releases/download/v1/a.rpm", "%61cme/tools/releases/download/v1/a.rpm"}}
	ev := &flipEvictor{}
	if err := flip(t, remote, private, store, ev); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"acme-rpm/*",
		"github/acme/tools/releases/download/*",
		"github//acme/tools/releases/download/*",
		"github/ACME/TOOLS/releases/download/v1/a.rpm",
		"github/%61cme/tools/releases/download/v1/a.rpm",
		"github/acme/tools/releases/download/*",
		"github//acme/tools/releases/download/*",
	}
	if !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("evicted %v, want %v", ev.paths, want)
	}
}

func TestFetchGitHubRepoPrivateFlipBatchesListedVariants(t *testing.T) {
	srv, private := flipRepoServer(t, "acme/tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
	cached := make([]string, releaseEvictBatch+1)
	for i := range cached {
		cached[i] = fmt.Sprintf("ACME/tools/releases/download/v1/%d", i)
	}
	store, ev := &listingStore{cached: cached}, &flipEvictor{}
	if err := flip(t, remote, private, store, ev); err != nil {
		t.Fatal(err)
	}
	if store.calls != 3 || len(ev.paths) != 5+len(cached) {
		t.Fatalf("calls = %d, evicted %d", store.calls, len(ev.paths))
	}

	srv, private = flipRepoServer(t, "acme/tools")
	remote.BaseURL = srv.URL
	endless := &listingStore{cached: make([]string, releaseEvictBatch*(releaseEvictMaxBatches+1))}
	for i := range endless.cached {
		endless.cached[i] = fmt.Sprintf("ACME/tools/releases/download/v1/%d", i)
	}
	if err := flip(t, remote, private, endless, &flipEvictor{}); err == nil {
		t.Fatal("unbounded listing must fail the flip")
	}
	if endless.calls != releaseEvictMaxBatches+1 {
		t.Fatalf("calls = %d, want %d", endless.calls, releaseEvictMaxBatches+1)
	}
	if p, _, _ := endless.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); p {
		t.Fatal("unfinished eviction recorded the flip")
	}
}

func TestFetchGitHubRepoPrivateFlipListFailureKeepsFlag(t *testing.T) {
	srv, private := flipRepoServer(t, "acme/tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
	store := &listingStore{err: errors.New("db down")}
	if err := flip(t, remote, private, store, &flipEvictor{}); err == nil {
		t.Fatal("failed listing must fail the flip")
	}
	if p, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); p {
		t.Fatal("failed listing recorded the flip")
	}
}

func smallEvictBatches(t *testing.T, batch, maxBatches int) {
	t.Helper()
	b, m := releaseEvictBatch, releaseEvictMaxBatches
	releaseEvictBatch, releaseEvictMaxBatches = batch, maxBatches
	t.Cleanup(func() { releaseEvictBatch, releaseEvictMaxBatches = b, m })
}

func TestFetchGitHubRepoPrivateFlipEvictsExactlyTheCap(t *testing.T) {
	smallEvictBatches(t, 2, 2)
	for _, tc := range []struct {
		cached int
		ok     bool
	}{{4, true}, {5, false}} {
		srv, private := flipRepoServer(t, "acme/tools")
		remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
		store := &listingStore{}
		for i := range tc.cached {
			store.cached = append(store.cached, fmt.Sprintf("ACME/tools/releases/download/v1/%d", i))
		}
		err := flip(t, remote, private, store, &flipEvictor{})
		if (err == nil) != tc.ok {
			t.Fatalf("%d cached: err = %v, want ok %v", tc.cached, err, tc.ok)
		}
		if p, _, _ := store.GitHubRepoState(context.Background(), remote.PackageType, remote.Name); p != tc.ok {
			t.Fatalf("%d cached: recorded private = %v", tc.cached, p)
		}
	}
}

type recacheStore struct {
	listingStore
	ev      *flipEvictor
	recache string
	failOn  string
}

func (s *recacheStore) SetGitHubRepoState(ctx context.Context, pt models.PackageType, remoteName string, private bool, etag string) error {
	if private {
		if s.recache != "" {
			s.cached = append(s.cached, s.recache)
		}
		s.ev.failOn = s.failOn
	}
	return s.listingStore.SetGitHubRepoState(ctx, pt, remoteName, private, etag)
}

func TestFetchGitHubRepoPrivateFlipEvictsAgainAfterRecording(t *testing.T) {
	srv, private := flipRepoServer(t, "acme/tools")
	remote := models.Remote{Name: "acme-rpm", PackageType: models.PackageGitHubRPM, BaseURL: srv.URL, ReleasesRemote: "github", GitHubApp: "ci"}
	ev := &flipEvictor{}
	store := &recacheStore{ev: ev, recache: "acme/Tools/releases/download/v1/late.rpm"}
	if err := flip(t, remote, private, store, ev); err != nil {
		t.Fatal(err)
	}
	if n := len(ev.paths); n == 0 || ev.paths[n-1] != "github/acme/Tools/releases/download/v1/late.rpm" {
		t.Fatalf("download cached before the flag was recorded not evicted: %v", ev.paths)
	}
	if p, _ := store.ReleasesEvictPending(context.Background(), remote.PackageType, remote.Name); p {
		t.Fatal("successful second pass left the eviction pending")
	}
}

func TestFetchGitHubRepoPrivateSecondPassFailureRetriesNextSync(t *testing.T) {
	g, remote, hdr := flipFixture(t)
	g.SetPublic()
	ev := &flipEvictor{}
	store := &recacheStore{ev: ev, failOn: "github"}
	ctx := context.Background()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatalf("public sync: %v", err)
	}
	g.SetPrivate()
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err == nil {
		t.Fatal("failed second pass must fail the sync")
	}
	if p, _, _ := store.GitHubRepoState(ctx, remote.PackageType, remote.Name); !p {
		t.Fatal("flag not recorded before the second pass")
	}
	if p, _ := store.ReleasesEvictPending(ctx, remote.PackageType, remote.Name); !p {
		t.Fatal("failed second pass did not leave the eviction pending")
	}

	ev.failOn, store.failOn, ev.paths = "", "", nil
	store.cached = []string{"ACME/tools/releases/download/v1/a.rpm"}
	_, before := g.RepoHits()
	if private, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil || !private {
		t.Fatalf("retry = %v, %v", private, err)
	}
	if _, after := g.RepoHits(); after != before {
		t.Fatal("pending retry was answered by a 304")
	}
	want := []string{"github/acme/tools/releases/download/*", "github//acme/tools/releases/download/*", "github/ACME/tools/releases/download/v1/a.rpm"}
	if !reflect.DeepEqual(ev.paths, want) {
		t.Fatalf("retry evicted %v, want %v", ev.paths, want)
	}
	if p, _ := store.ReleasesEvictPending(ctx, remote.PackageType, remote.Name); p {
		t.Fatal("successful retry left the eviction pending")
	}

	ev.paths = nil
	if _, err := FetchGitHubRepoPrivate(ctx, http.DefaultClient, remote, hdr, store, ev); err != nil {
		t.Fatal(err)
	}
	if _, after := g.RepoHits(); after != before+1 || len(ev.paths) != 0 {
		t.Fatalf("settled sync: 304s %d→%d, evicted %v", before, after, ev.paths)
	}
}
