package database

import (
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
