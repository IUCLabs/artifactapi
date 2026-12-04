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

	if private, err := testDB.GitHubRepoPrivate(ctx(), r.PackageType, r.Name); err != nil || private {
		t.Fatalf("unsynced remote private = %v, %v", private, err)
	}
	if err := testDB.SetGitHubRepoPrivate(ctx(), r.PackageType, r.Name, true); err != nil {
		t.Fatal(err)
	}
	if private, err := testDB.GitHubRepoPrivate(ctx(), r.PackageType, r.Name); err != nil || !private {
		t.Fatalf("private = %v, %v; want true", private, err)
	}

	if err := testDB.InsertRPMMetadata(ctx(), &provider.RPMMetadata{RepoName: r.Name, FilePath: "a/x.rpm", Name: "x"}); err != nil {
		t.Fatal(err)
	}
	if missing, err := testDB.HasMissingGitHubAssetIDs(ctx(), r.PackageType, r.Name); err != nil || !missing {
		t.Fatalf("missing = %v, %v; want true", missing, err)
	}
	if err := testDB.SetGitHubAssetID(ctx(), r.PackageType, r.Name, "a/x.rpm", 42); err != nil {
		t.Fatal(err)
	}
	if id, err := testDB.RPMAssetID(ctx(), r.Name, "a/x.rpm"); err != nil || id != 42 {
		t.Fatalf("asset id = %d, %v; want 42", id, err)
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
		var e string
		if err := testDB.Pool.QueryRow(ctx(), `SELECT etag FROM github_rpm_sync_state WHERE remote_name = $1`, r.Name).Scan(&e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	if _, err := testDB.Pool.Exec(ctx(), `INSERT INTO github_rpm_sync_state (remote_name, etag) VALUES ($1, 'W/"1"')`, r.Name); err != nil {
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
