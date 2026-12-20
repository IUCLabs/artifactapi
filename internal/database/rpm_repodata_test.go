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

// withPrev is want as read back after it replaced prev.
func withPrev(want, prev provider.RPMRepodataIndex) provider.RPMRepodataIndex {
	want.PrevPrimary, want.PrevFilelists, want.PrevOther = prev.Primary, prev.Filelists, prev.Other
	return want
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

func mustPublish(t *testing.T, name, owner string, set provider.RPMRepodataIndex) {
	t.Helper()
	if ok, err := testDB.PublishRPMRepodata(ctx(), name, owner, set); err != nil || !ok {
		t.Fatalf("publish by %s: ok=%v err=%v", owner, ok, err)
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

// buildBackoff returns the failure count and how far off the retry gate is.
func buildBackoff(t *testing.T, name string) (int, time.Duration) {
	t.Helper()
	var failures int
	var wait float64
	if err := testDB.Pool.QueryRow(ctx(), `
		SELECT build_failures, COALESCE(extract(epoch FROM build_retry_at - now())::float8, 0)
		  FROM github_rpm_repodata WHERE remote_name = $1`, name).Scan(&failures, &wait); err != nil {
		t.Fatal(err)
	}
	return failures, time.Duration(wait * float64(time.Second))
}

func expireBuildBackoff(t *testing.T, name string) {
	t.Helper()
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE github_rpm_repodata SET build_retry_at = now() - interval '1 second' WHERE remote_name = $1`, name); err != nil {
		t.Fatal(err)
	}
}

// TestRPMRepodataBuildLease runs the real SQL: no build before the first scan
// stores rows, one builder per remote, a claim only when rpm_metadata moved
// since the published build, backoff after a failed build, and expiry of a dead
// owner's lease.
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
	mustPublish(t, name, "a", set1)
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != set1 {
		t.Fatalf("published = %+v, want %+v", cur, set1)
	}
	mustClaimBuild(t, name, "b", lease, false)

	insertRPMRow(t, name, "pkg2")
	mustClaimBuild(t, name, "b", lease, true)
	if err := testDB.ReleaseRPMRepodataBuild(ctx(), name, "b", time.Minute, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != set1 {
		t.Fatal("a released build must keep the published set")
	}
	if n, wait := buildBackoff(t, name); n != 1 || wait < 55*time.Second || wait > time.Minute {
		t.Fatalf("after one failure: failures=%d retry in %v, want 1 and ~1m", n, wait)
	}
	mustClaimBuild(t, name, "c", lease, false)
	expireBuildBackoff(t, name)
	mustClaimBuild(t, name, "c", lease, true)
	if err := testDB.ReleaseRPMRepodataBuild(ctx(), name, "c", time.Minute, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if n, wait := buildBackoff(t, name); n != 2 || wait < 85*time.Second || wait > 90*time.Second {
		t.Fatalf("after two failures: failures=%d retry in %v, want 2 and capped at 90s", n, wait)
	}
	expireBuildBackoff(t, name)

	mustClaimBuild(t, name, "dead", -time.Second, true)
	mustClaimBuild(t, name, "c", lease, true)
	c, m = fingerprint(t, name)
	if ok, _ := testDB.PublishRPMRepodata(ctx(), name, "dead", repodataSet(t, name+"-dead", c, m)); ok {
		t.Fatal("an expired owner published over its successor")
	}
	set2 := repodataSet(t, name+"-2", c, m)
	mustPublish(t, name, "c", set2)
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != withPrev(set2, set1) {
		t.Fatalf("published = %+v, want set2 with set1 as previous", cur)
	}
	if n, wait := buildBackoff(t, name); n != 0 || wait != 0 {
		t.Fatalf("publish left failures=%d retry in %v", n, wait)
	}
	mustClaimBuild(t, name, "d", lease, false)

	if ok, err := testDB.InvalidateRPMRepodata(ctx(), name, set1.Primary); err != nil || ok {
		t.Fatalf("invalidate by a previous set's hash: ok=%v err=%v", ok, err)
	}
	mustClaimBuild(t, name, "d", lease, false)
	if ok, err := testDB.InvalidateRPMRepodata(ctx(), name, set2.Other); err != nil || !ok {
		t.Fatalf("invalidate by a current hash: ok=%v err=%v", ok, err)
	}
	cur, _ := testDB.RPMRepodata(ctx(), name)
	if cur == nil || cur.Count != -1 || cur.Repomd != set2.Repomd {
		t.Fatalf("invalidated set = %+v, want served with count -1", cur)
	}
	mustClaimBuild(t, name, "d", lease, true)
	mustPublish(t, name, "d", set2)
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != withPrev(set2, set1) {
		t.Fatalf("republishing the same set must keep the previous one: %+v", cur)
	}

	insertRPMRow(t, name, "pkg3")
	mustClaimBuild(t, name, "d", lease, true)
	c, m = fingerprint(t, name)
	set3 := set2
	set3.Count, set3.MaxID = c, m
	set3.Repomd, set3.Primary = seedBlob(t, name+"-3-repomd"), seedBlob(t, name+"-3-primary")
	mustPublish(t, name, "d", set3)
	want := set3
	want.PrevPrimary, want.PrevFilelists, want.PrevOther = set2.Primary, set1.Filelists, set1.Other
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur == nil || *cur != want {
		t.Fatalf("primary-only publish = %+v, want %+v", cur, want)
	}

	insertRPMRow(t, name, "pkg4")
	mustClaimBuild(t, name, "f", lease, true)
	if err := testDB.AbandonRPMRepodataBuild(ctx(), name, "f"); err != nil {
		t.Fatal(err)
	}
	if n, wait := buildBackoff(t, name); n != 0 || wait != 0 {
		t.Fatalf("abandoned build left failures=%d retry in %v", n, wait)
	}
	mustClaimBuild(t, name, "g", lease, true)
	mustPublish(t, name, "g", set3)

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

// TestFindOrphanedBlobsKeepsLiveRepodata checks gc keeps the published set and
// the data files of the one it replaced, collects older ones, and collects all
// of a remote that turned cache_repodata off or was deleted.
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
	onlyRepomd := []bool{true, false, false, false}
	equal := slices.Equal[[]bool]
	publish := func(row string, n int64) provider.RPMRepodataIndex {
		t.Helper()
		insertRPMRow(t, name, row)
		mustClaimBuild(t, name, "a", time.Minute, true)
		set := repodataSet(t, name+"-"+row, n, 0)
		mustPublish(t, name, "a", set)
		return set
	}

	set1 := publish("pkg1", 0)
	if got := orphaned(set1); !equal(got, none) {
		t.Fatalf("live set orphaned: %v", got)
	}

	set2 := publish("pkg2", 1)
	if got := orphaned(set1); !equal(got, onlyRepomd) {
		t.Fatalf("previous set: orphaned %v, want only its repomd", got)
	}
	if got := orphaned(set2); !equal(got, none) {
		t.Fatalf("new set orphaned: %v", got)
	}

	set3 := publish("pkg3", 2)
	if got := orphaned(set1); !equal(got, all) {
		t.Fatalf("set two generations old not collectable: %v", got)
	}
	if got := orphaned(set2); !equal(got, onlyRepomd) {
		t.Fatalf("previous set: orphaned %v, want only its repomd", got)
	}

	r.CacheRepodata = false
	if err := testDB.UpdateRemote(ctx(), r); err != nil {
		t.Fatal(err)
	}
	if got := orphaned(set3); !equal(got, all) {
		t.Fatalf("set of a remote with cache_repodata off not collectable: %v", got)
	}
	if got := orphaned(set2); !equal(got, all) {
		t.Fatalf("previous set of a remote with cache_repodata off not collectable: %v", got)
	}

	r.CacheRepodata = true
	if err := testDB.UpdateRemote(ctx(), r); err != nil {
		t.Fatal(err)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatalf("re-enabled remote still names the reapable set: %+v", cur)
	}
	mustClaimBuild(t, name, "a", time.Minute, true)
	set4 := repodataSet(t, name+"-4", 0, 0)
	mustPublish(t, name, "a", set4)

	if err := testDB.DeleteRemote(ctx(), name); err != nil {
		t.Fatal(err)
	}
	if got := orphaned(set4); !equal(got, all) {
		t.Fatalf("set of a deleted remote not collectable: %v", got)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatal("repodata row survived its remote")
	}
}

func TestUpsertRecentBlobRestartsGrace(t *testing.T) {
	requireDB(t)
	hash := "sha256:recent-" + time.Now().Format("150405.000000")
	age := func() time.Duration {
		t.Helper()
		var secs float64
		if err := testDB.Pool.QueryRow(ctx(), `SELECT extract(epoch FROM now() - created_at)::float8 FROM blobs WHERE content_hash = $1`, hash).Scan(&secs); err != nil {
			t.Fatal(err)
		}
		return time.Duration(secs * float64(time.Second))
	}
	if err := testDB.UpsertRecentBlob(ctx(), hash, "blobs/recent", 3, "application/gzip"); err != nil {
		t.Fatal(err)
	}
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE blobs SET created_at = now() - interval '2 hours' WHERE content_hash = $1`, hash); err != nil {
		t.Fatal(err)
	}

	if err := testDB.UpsertBlob(ctx(), hash, "blobs/recent", 3, "application/gzip"); err != nil {
		t.Fatal(err)
	}
	if a := age(); a < time.Hour {
		t.Fatalf("UpsertBlob changed an existing blob's age to %v", a)
	}
	if err := testDB.UpsertRecentBlob(ctx(), hash, "blobs/recent", 3, "application/gzip"); err != nil {
		t.Fatal(err)
	}
	if a := age(); a > time.Minute {
		t.Fatalf("re-put blob is %v old, want its grace restarted", a)
	}
	blobs, err := testDB.FindOrphanedBlobs(ctx(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if containsHash(blobs, hash) {
		t.Fatal("re-put blob reapable inside the grace period")
	}
}

// TestRPMRepodataClaimRacesCacheRepodataOff turns cache_repodata off in an open
// transaction shaped like UpdateRemote and claims a first build concurrently:
// the claim must wait for the remote's row and then see the flag off, so no row
// is left naming blobs that gc reaps while the flag is off.
func TestRPMRepodataClaimRacesCacheRepodataOff(t *testing.T) {
	requireDB(t)
	name := "rd-race-" + time.Now().Format("150405.000000")
	seedCachedRPMRemote(t, name)
	insertRPMRow(t, name, "pkg1")

	tx, err := testDB.Pool.Begin(ctx())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx()) }()
	for _, q := range []string{
		`SELECT 1 FROM remotes WHERE name = $1 FOR UPDATE`,
		`UPDATE remotes SET cache_repodata = false WHERE name = $1`,
		`DELETE FROM github_rpm_repodata WHERE remote_name = $1`,
	} {
		if _, err := tx.Exec(ctx(), q, name); err != nil {
			t.Fatal(err)
		}
	}

	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		ok, err := testDB.ClaimRPMRepodataBuild(ctx(), name, "a", time.Minute)
		done <- result{ok, err}
	}()
	var early *result
	select {
	case r := <-done:
		early = &r
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(ctx()); err != nil {
		t.Fatal(err)
	}
	got := early
	if got == nil {
		r := <-done
		got = &r
	}
	if got.err != nil {
		t.Fatal(got.err)
	}
	c, m := fingerprint(t, name)
	published, err := testDB.PublishRPMRepodata(ctx(), name, "a", repodataSet(t, name+"-1", c, m))
	if err != nil {
		t.Fatal(err)
	}
	if got.ok || published {
		t.Fatalf("claim=%v publish=%v while cache_repodata turned off, want both false", got.ok, published)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatalf("remote with cache_repodata off names a set gc reaps: %+v", cur)
	}
}

// TestRPMRepodataPublishRequiresCacheRepodata checks a build that won its claim
// before cache_repodata went off cannot publish afterwards.
func TestRPMRepodataPublishRequiresCacheRepodata(t *testing.T) {
	requireDB(t)
	name := "rd-pub-off-" + time.Now().Format("150405.000000")
	seedCachedRPMRemote(t, name)
	insertRPMRow(t, name, "pkg1")
	mustClaimBuild(t, name, "a", time.Minute, true)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE remotes SET cache_repodata = false WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
	c, m := fingerprint(t, name)
	if ok, err := testDB.PublishRPMRepodata(ctx(), name, "a", repodataSet(t, name+"-1", c, m)); err != nil || ok {
		t.Fatalf("publish with cache_repodata off: ok=%v err=%v", ok, err)
	}
}

// TestUpdateRemoteCacheRepodataOnDropsRow checks turning cache_repodata on
// drops a row left from before, whose blobs gc may have reaped while it was off.
func TestUpdateRemoteCacheRepodataOnDropsRow(t *testing.T) {
	requireDB(t)
	name := "rd-on-" + time.Now().Format("150405.000000")
	r := seedCachedRPMRemote(t, name)
	insertRPMRow(t, name, "pkg1")
	mustClaimBuild(t, name, "a", time.Minute, true)
	c, m := fingerprint(t, name)
	mustPublish(t, name, "a", repodataSet(t, name+"-1", c, m))
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE remotes SET cache_repodata = false WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
	if err := testDB.UpdateRemote(ctx(), r); err != nil {
		t.Fatal(err)
	}
	if cur, _ := testDB.RPMRepodata(ctx(), name); cur != nil {
		t.Fatalf("turning cache_repodata on kept a stale set: %+v", cur)
	}
	mustClaimBuild(t, name, "a", time.Minute, true)
}
