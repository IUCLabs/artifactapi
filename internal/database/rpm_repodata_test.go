package database

import (
	"slices"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func seedCachedRPMRemote(t *testing.T, name string) *models.Remote {
	t.Helper()
	r := &models.Remote{
		Name: name, PackageType: models.PackageGitHubRPM, RepoType: models.RepoTypeRemote,
		BaseURL: "https://api.github.com/repos/acme/tools", ReleasesRemote: "github", MutableTTL: 3600,
		CacheRepodata: true,
	}
	if err := testDB.CreateRemote(ctx(), r); err != nil {
		t.Fatalf("seed remote: %v", err)
	}
	return r
}

func insertRPMRow(t *testing.T, repo, name string) {
	t.Helper()
	if err := testDB.InsertRPMMetadata(ctx(), &provider.RPMMetadata{
		RepoName: repo, FilePath: name + ".rpm", ContentHash: "sha256:" + name, Name: name, Version: "1", Release: "1", Arch: "noarch",
	}); err != nil {
		t.Fatal(err)
	}
}

func repodataSet(t *testing.T, tag string, count, maxID int64) provider.RPMRepodataIndex {
	t.Helper()
	return provider.RPMRepodataIndex{
		Count: count, MaxID: maxID,
		Repomd: seedBlob(t, tag+"-repomd"), Primary: seedBlob(t, tag+"-primary"),
		Filelists: seedBlob(t, tag+"-filelists"), Other: seedBlob(t, tag+"-other"),
	}
}

func mustClaimBuild(t *testing.T, name, owner string, lease time.Duration, want bool) {
	t.Helper()
	got, err := testDB.ClaimRPMRepodataBuild(ctx(), name, owner, lease)
	if err != nil {
		t.Fatalf("claim by %s: %v", owner, err)
	}
	if got != want {
		t.Fatalf("claim by %s = %v, want %v", owner, got, want)
	}
}

func fingerprint(t *testing.T, name string) (int64, int64) {
	t.Helper()
	c, m, err := testDB.RPMMetadataFingerprint(ctx(), name)
	if err != nil {
		t.Fatal(err)
	}
	return c, m
}

// TestRPMRepodataBuildLease runs the real SQL: no build before the first scan
// stores rows, one builder per remote, a claim only when rpm_metadata moved
// since the published build, and expiry of a dead owner's lease.
func TestRPMRepodataBuildLease(t *testing.T) {
	requireDB(t)
	name := "rd-lease-" + time.Now().Format("150405.000000")
	seedCachedRPMRemote(t, name)
	const lease = time.Minute

	if cur, err := testDB.RPMRepodata(ctx(), name); err != nil || cur != nil {
		t.Fatalf("unbuilt remote: %+v %v", cur, err)
	}
	mustClaimBuild(t, name, "a", lease, false)
	insertRPMRow(t, name, "pkg1")
	mustClaimBuild(t, name, "a", lease, true)
	mustClaimBuild(t, name, "b", lease, false)
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatal("a claim alone must not look published")
	}

	c, m := fingerprint(t, name)
	set1 := repodataSet(t, name+"-1", c, m)
	if ok, err := testDB.PublishRPMRepodata(ctx(), name, "b", set1); err != nil || ok {
		t.Fatalf("non-owner publish: ok=%v err=%v", ok, err)
	}
	if ok, err := testDB.PublishRPMRepodata(ctx(), name, "a", set1); err != nil || !ok {
		t.Fatalf("owner publish: ok=%v err=%v", ok, err)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != set1 {
		t.Fatalf("published = %+v, want %+v", cur, set1)
	}
	mustClaimBuild(t, name, "b", lease, false)

	insertRPMRow(t, name, "pkg2")
	mustClaimBuild(t, name, "b", lease, true)
	if err := testDB.ReleaseRPMRepodataBuild(ctx(), name, "b"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != set1 {
		t.Fatal("a released build must keep the published set")
	}

	mustClaimBuild(t, name, "dead", -time.Second, true)
	mustClaimBuild(t, name, "c", lease, true)
	c, m = fingerprint(t, name)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "dead", repodataSet(t, name+"-dead", c, m)); ok {
		t.Fatal("an expired owner published over its successor")
	}
	set2 := repodataSet(t, name+"-2", c, m)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "c", set2); !ok {
		t.Fatal("successor could not publish")
	}
	mustClaimBuild(t, name, "d", lease, false)

	if err := testDB.InvalidateRPMRepodata(ctx(), name); err != nil {
		t.Fatal(err)
	}
	cur, _ := testDB.RPMRepodata(ctx(), name)
	if cur == nil || cur.Count != -1 || cur.Repomd != set2.Repomd {
		t.Fatalf("invalidated set = %+v, want served with count -1", cur)
	}
	mustClaimBuild(t, name, "d", lease, true)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "d", set2); !ok {
		t.Fatal("republish")
	}

	if _, err := testDB.Pool.Exec(ctx(), `DELETE FROM rpm_metadata WHERE repo_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	mustClaimBuild(t, name, "e", lease, true)
}

func TestRPMRepodataClaimRequiresCacheRepodata(t *testing.T) {
	requireDB(t)
	name := "rd-off-" + time.Now().Format("150405.000000")
	seedGitHubRPMRemote(t, name)
	mustClaimBuild(t, name, "a", time.Minute, false)
	mustClaimBuild(t, "rd-no-such-remote", "a", time.Minute, false)
}

// TestFindOrphanedBlobsKeepsLiveRepodata checks gc keeps the published set,
// collects a superseded one, and collects all of a remote that turned
// cache_repodata off or was deleted.
func TestFindOrphanedBlobsKeepsLiveRepodata(t *testing.T) {
	requireDB(t)
	name := "rd-gc-" + time.Now().Format("150405.000000")
	r := seedCachedRPMRemote(t, name)
	orphaned := func(set provider.RPMRepodataIndex) []bool {
		t.Helper()
		blobs, err := testDB.FindOrphanedBlobs(ctx(), -time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return []bool{containsHash(blobs, set.Repomd), containsHash(blobs, set.Primary), containsHash(blobs, set.Filelists), containsHash(blobs, set.Other)}
	}
	none, all := []bool{false, false, false, false}, []bool{true, true, true, true}
	equal := slices.Equal[[]bool]

	insertRPMRow(t, name, "pkg1")
	mustClaimBuild(t, name, "a", time.Minute, true)
	set1 := repodataSet(t, name+"-1", 0, 0)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "a", set1); !ok {
		t.Fatal("publish set1")
	}
	if got := orphaned(set1); !equal(got, none) {
		t.Fatalf("live set orphaned: %v", got)
	}

	insertRPMRow(t, name, "pkg2")
	mustClaimBuild(t, name, "a", time.Minute, true)
	set2 := repodataSet(t, name+"-2", 1, 0)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "a", set2); !ok {
		t.Fatal("publish set2")
	}
	if got := orphaned(set1); !equal(got, all) {
		t.Fatalf("superseded set not collectable: %v", got)
	}
	if got := orphaned(set2); !equal(got, none) {
		t.Fatalf("new set orphaned: %v", got)
	}

	r.CacheRepodata = false
	if err := testDB.UpdateRemote(ctx(), r); err != nil {
		t.Fatal(err)
	}
	if got := orphaned(set2); !equal(got, all) {
		t.Fatalf("set of a remote with cache_repodata off not collectable: %v", got)
	}

	r.CacheRepodata = true
	if err := testDB.UpdateRemote(ctx(), r); err != nil {
		t.Fatal(err)
	}
	if err := testDB.DeleteRemote(ctx(), name); err != nil {
		t.Fatal(err)
	}
	if got := orphaned(set2); !equal(got, all) {
		t.Fatalf("set of a deleted remote not collectable: %v", got)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatal("repodata row survived its remote")
	}
}
