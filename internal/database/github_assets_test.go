package database

import (
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestGitHubRepoPrivateAndAssetIDs(t *testing.T) {
	requireDB(t)
	r := models.Remote{Name: "vis-rpm", PackageType: models.PackageGitHubRPM, RepoType: models.RepoTypeRemote, BaseURL: "https://api.github.com/repos/a/b"}
	if err := testDB.CreateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDB.DeleteRemote(ctx(), r.Name) })

	if private, etag, err := testDB.GitHubRepoState(ctx(), r.PackageType, r.Name); err != nil || private || etag != "" {
		t.Fatalf("unsynced remote state = %v, %q, %v", private, etag, err)
	}
	if got, err := testDB.GetRemote(ctx(), r.Name); err != nil || got.GitHubPrivate {
		t.Fatalf("unsynced GetRemote private = %v, %v; want false", got.GitHubPrivate, err)
	}
	if err := testDB.SetGitHubRepoState(ctx(), r.PackageType, r.Name, true, `"r1"`); err != nil {
		t.Fatal(err)
	}
	if private, etag, err := testDB.GitHubRepoState(ctx(), r.PackageType, r.Name); err != nil || !private || etag != `"r1"` {
		t.Fatalf("state = %v, %q, %v; want true, \"r1\"", private, etag, err)
	}
	if got, err := testDB.GetRemote(ctx(), r.Name); err != nil || !got.GitHubPrivate {
		t.Fatalf("GetRemote private = %v, %v; want true", got.GitHubPrivate, err)
	}
	remotes, err := testDB.ListGitHubRPMRemotes(ctx())
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range remotes {
		if got.Name == r.Name && !got.GitHubPrivate {
			t.Fatal("ListGitHubRPMRemotes did not load private")
		}
	}

	if err := testDB.InsertRPMMetadata(ctx(), &provider.RPMMetadata{RepoName: r.Name, FilePath: "a/x.rpm", Name: "x", RPMSize: 7}); err != nil {
		t.Fatal(err)
	}
	if missing, err := testDB.HasMissingGitHubAssetIDs(ctx(), r.PackageType, r.Name); err != nil || !missing {
		t.Fatalf("missing = %v, %v; want true", missing, err)
	}
	if err := testDB.SetGitHubAssetID(ctx(), r.PackageType, r.Name, "a/x.rpm", 42); err != nil {
		t.Fatal(err)
	}
	if a, err := testDB.RPMAsset(ctx(), r.Name, "a/x.rpm"); err != nil || a.ID != 42 || a.Size != 7 {
		t.Fatalf("asset = %+v, %v; want id 42 size 7", a, err)
	}
	if missing, err := testDB.HasMissingGitHubAssetIDs(ctx(), r.PackageType, r.Name); err != nil || missing {
		t.Fatalf("missing = %v, %v; want false", missing, err)
	}
	if _, err := testDB.RPMAsset(ctx(), r.Name, "a/missing.rpm"); !errors.Is(err, provider.ErrUpstreamNotFound) {
		t.Fatalf("RPMAsset without a row = %v, want ErrUpstreamNotFound", err)
	}
	if _, err := testDB.DebAsset(ctx(), r.Name, "a/missing.deb"); !errors.Is(err, provider.ErrUpstreamNotFound) {
		t.Fatalf("DebAsset without a row = %v, want ErrUpstreamNotFound", err)
	}
}

func TestReleasesEvictPending(t *testing.T) {
	requireDB(t)
	r := models.Remote{Name: "pending-deb", PackageType: models.PackageGitHubDeb, RepoType: models.RepoTypeRemote, BaseURL: "https://api.github.com/repos/a/b"}
	if err := testDB.CreateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDB.DeleteRemote(ctx(), r.Name) })

	if p, err := testDB.ReleasesEvictPending(ctx(), r.PackageType, r.Name); err != nil || p {
		t.Fatalf("unsynced pending = %v, %v", p, err)
	}
	if err := testDB.SetReleasesEvictPending(ctx(), r.PackageType, r.Name, true); err != nil {
		t.Fatal(err)
	}
	if err := testDB.SetGitHubRepoState(ctx(), r.PackageType, r.Name, true, `"e"`); err != nil {
		t.Fatal(err)
	}
	if p, err := testDB.ReleasesEvictPending(ctx(), r.PackageType, r.Name); err != nil || !p {
		t.Fatalf("pending = %v, %v; want true", p, err)
	}
	if p, err := testDB.ReleasesEvictPending(ctx(), models.PackageGitHubRPM, r.Name); err != nil || p {
		t.Fatalf("rpm state pending = %v, %v; want false", p, err)
	}
	if err := testDB.SetReleasesEvictPending(ctx(), r.PackageType, r.Name, false); err != nil {
		t.Fatal(err)
	}
	if p, err := testDB.ReleasesEvictPending(ctx(), r.PackageType, r.Name); err != nil || p {
		t.Fatalf("cleared pending = %v, %v", p, err)
	}
	if private, etag, err := testDB.GitHubRepoState(ctx(), r.PackageType, r.Name); err != nil || !private || etag != `"e"` {
		t.Fatalf("state = %v, %q, %v", private, etag, err)
	}
}

func TestUpdateRemoteClearsETagOnGitHubAppChange(t *testing.T) {
	requireDB(t)
	app := models.GitHubApp{Name: "etag-app", AppID: 1, InstallationID: 2, APIBaseURL: "https://api.github.com", PrivateKey: testAppKeyPEM(t)}
	if err := testDB.PutGitHubApp(ctx(), &app); err != nil {
		t.Fatal(err)
	}
	r := models.Remote{Name: "etag-rpm", PackageType: models.PackageGitHubRPM, RepoType: models.RepoTypeRemote, BaseURL: "https://api.github.com/repos/a/b"}
	if err := testDB.CreateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDB.DeleteRemote(ctx(), r.Name); _ = testDB.DeleteGitHubApp(ctx(), app.Name) })

	etag := func() string {
		t.Helper()
		var e, repo string
		if err := testDB.Pool.QueryRow(ctx(), `SELECT etag, repo_etag FROM github_rpm_sync_state WHERE remote_name = $1`, r.Name).Scan(&e, &repo); err != nil {
			t.Fatal(err)
		}
		if repo != e {
			t.Fatalf("repo_etag %q diverged from etag %q", repo, e)
		}
		return e
	}
	if _, err := testDB.Pool.Exec(ctx(), `INSERT INTO github_rpm_sync_state (remote_name, etag, repo_etag) VALUES ($1, 'W/"1"', 'W/"1"')`, r.Name); err != nil {
		t.Fatal(err)
	}

	r.Description = "unchanged app"
	if err := testDB.UpdateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	if got := etag(); got != `W/"1"` {
		t.Fatalf("etag after unrelated update = %q", got)
	}

	r.GitHubApp = app.Name
	if err := testDB.UpdateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	if got := etag(); got != "" {
		t.Fatalf("etag after github_app change = %q, want cleared", got)
	}
}

func TestGetRemotePrivateReadsOwnPackageTypeState(t *testing.T) {
	requireDB(t)
	r := models.Remote{Name: "vis-deb", PackageType: models.PackageGitHubDeb, RepoType: models.RepoTypeRemote, BaseURL: "https://api.github.com/repos/a/b"}
	if err := testDB.CreateRemote(ctx(), &r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDB.DeleteRemote(ctx(), r.Name) })

	if err := testDB.SetGitHubRepoState(ctx(), models.PackageGitHubRPM, r.Name, true, `"r1"`); err != nil {
		t.Fatal(err)
	}
	if got, err := testDB.GetRemote(ctx(), r.Name); err != nil || got.GitHubPrivate {
		t.Fatalf("github_deb remote read rpm sync state: private = %v, %v", got.GitHubPrivate, err)
	}
	if err := testDB.SetGitHubRepoState(ctx(), models.PackageGitHubDeb, r.Name, true, `"d1"`); err != nil {
		t.Fatal(err)
	}
	if got, err := testDB.GetRemote(ctx(), r.Name); err != nil || !got.GitHubPrivate {
		t.Fatalf("private = %v, %v; want true", got.GitHubPrivate, err)
	}
}

func TestFindAlpineApk(t *testing.T) {
	requireDB(t)
	const repo = "find-apk"
	t.Cleanup(func() { _ = testDB.DeleteRemote(ctx(), repo) })
	for _, m := range []provider.AlpineMetadata{
		{RepoName: repo, FilePath: "v1/py3-foo-1.2-r0.apk", Name: "py3-foo", Version: "1.2-r0", Arch: "x86_64", AssetID: 11, Depends: []string{"python3"}},
		{RepoName: repo, FilePath: "v1/py3-foo-1.2-r0.aarch64.apk", Name: "py3-foo", Version: "1.2-r0", Arch: "aarch64", AssetID: 12},
		{RepoName: repo, FilePath: "v1/py3-1-r0.apk", Name: "py3", Version: "1-r0", Arch: "x86_64", AssetID: 13},
	} {
		if err := testDB.InsertAlpineMetadata(ctx(), &m); err != nil {
			t.Fatal(err)
		}
	}
	m, err := testDB.FindAlpineApk(ctx(), repo, "x86_64", "py3-foo-1.2-r0.apk")
	if err != nil || m.AssetID != 11 || m.FilePath != "v1/py3-foo-1.2-r0.apk" || len(m.Depends) != 1 {
		t.Fatalf("FindAlpineApk = %+v, %v", m, err)
	}
	if m, err := testDB.FindAlpineApk(ctx(), repo, "aarch64", "py3-foo-1.2-r0.apk"); err != nil || m.AssetID != 12 {
		t.Fatalf("aarch64 = %+v, %v", m, err)
	}
	for _, c := range [][2]string{{"x86_64", "py3-foo-9-r0.apk"}, {"armv7", "py3-foo-1.2-r0.apk"}, {"x86_64", "foo.apk"}} {
		if _, err := testDB.FindAlpineApk(ctx(), repo, c[0], c[1]); !errors.Is(err, provider.ErrUpstreamNotFound) {
			t.Errorf("%s/%s: err = %v, want ErrUpstreamNotFound", c[0], c[1], err)
		}
	}
}

func TestReleaseDownloadPaths(t *testing.T) {
	requireDB(t)
	seedRemote(t, "rel-gh")
	seedRemote(t, "rel-other")
	t.Cleanup(func() {
		_ = testDB.DeleteRemote(ctx(), "rel-gh")
		_ = testDB.DeleteRemote(ctx(), "rel-other")
	})
	hash := seedBlob(t, "releasedownloadpaths")
	match := []string{
		"/acme/tools/releases/download/v1/a.rpm",
		"//acme/tools/releases/download/v1/a.rpm",
		"%2Facme/tools/releases/download/v1/a.rpm",
		"%41cme/tools/releases/download/v1/a.rpm",
		"%61cme/tools/releases/download/v1/a.rpm",
		"ACME/TOOLS/releases/download/v1/a.rpm",
		"Acme/T%4fols/Releases/Download/v1/a.rpm?x=1",
		"acme/tools/releases/download/v1/a.rpm",
		"acme%2Ftools/releases/download/v1/a.rpm",
	}
	keep := []string{
		"acme/tools2/releases/download/v1/a.rpm",
		"acme/tool/releases/download/v1/a.rpm",
		"other/tools/releases/download/v1/a.rpm",
		"acme/tools/archive/v1.tar.gz",
		"x/acme/tools/releases/download/v1/a.rpm",
		"/x/acme/tools/releases/download/v1/a.rpm",
	}
	for _, p := range append(append([]string{}, match...), keep...) {
		if err := testDB.UpsertArtifact(ctx(), "rel-gh", p, hash, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := testDB.UpsertArtifact(ctx(), "rel-other", "acme/tools/releases/download/v1/a.rpm", hash, ""); err != nil {
		t.Fatal(err)
	}

	got, err := testDB.ReleaseDownloadPaths(ctx(), "rel-gh", "Acme/Tools", 100)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	sort.Strings(match)
	if !reflect.DeepEqual(got, match) {
		t.Fatalf("paths = %q, want %q", got, match)
	}
	if got, err := testDB.ReleaseDownloadPaths(ctx(), "rel-gh", "acme/tools", 2); err != nil || len(got) != 2 {
		t.Fatalf("limited paths = %q, %v; want 2", got, err)
	}
	if got, err := testDB.ReleaseDownloadPaths(ctx(), "rel-gh", "acme.tools/x", 100); err != nil || len(got) != 0 {
		t.Fatalf("dot must not match any byte: %q, %v", got, err)
	}
}
