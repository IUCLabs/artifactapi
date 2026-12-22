package database

import (
	"strings"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func mustClaimHelm(t *testing.T, name, fp, owner string, lease, maxAge time.Duration, want bool) {
	t.Helper()
	got, err := testDB.ClaimVirtualHelmIndexBuild(ctx(), name, fp, owner, lease, maxAge)
	if err != nil {
		t.Fatalf("claim by %s: %v", owner, err)
	}
	if got != want {
		t.Fatalf("claim by %s at %q = %v, want %v", owner, fp, got, want)
	}
}

func mustPublishHelm(t *testing.T, name, owner, fp, hash string) {
	t.Helper()
	if ok, err := testDB.PublishVirtualHelmIndex(ctx(), name, owner, fp, hash, nil); err != nil || !ok {
		t.Fatalf("publish by %s: ok=%v err=%v", owner, ok, err)
	}
}

func helmIndexHash(t *testing.T, name string) string {
	t.Helper()
	cur, err := testDB.VirtualHelmIndex(ctx(), name)
	if err != nil {
		t.Fatal(err)
	}
	if cur == nil {
		return ""
	}
	return cur.Hash
}

// TestVirtualHelmIndexBuildLease runs the real SQL: one builder per virtual, a
// claim only when the fingerprint moved or the index aged out, backoff after a
// failure, abandon, and invalidate only by the current hash.
func TestVirtualHelmIndexBuildLease(t *testing.T) {
	requireDB(t)
	name := "vhi-lease-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	const lease, age = time.Minute, time.Hour

	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur != nil {
		t.Fatalf("unclaimed virtual: %+v err %v, want nil", cur, err)
	}
	mustClaimHelm(t, name, "fp1", "a", lease, age, true)
	mustClaimHelm(t, name, "fp2", "b", lease, age, false)
	if got := helmIndexHash(t, name); got != "" {
		t.Fatalf("claimed but unbuilt virtual has index %q", got)
	}
	if ok, err := testDB.PublishVirtualHelmIndex(ctx(), name, "b", "fp1", "sha256:x", nil); err != nil || ok {
		t.Fatalf("non-owner publish: ok=%v err=%v", ok, err)
	}
	if _, err := testDB.PublishVirtualHelmIndex(ctx(), name, "a", "", "sha256:x", nil); err == nil {
		t.Fatal("publish with empty fingerprint succeeded")
	}
	h1 := seedBlob(t, name+"-1")
	mustPublishHelm(t, name, "a", "fp1", h1)
	if got := helmIndexHash(t, name); got != h1 {
		t.Fatalf("index = %q, want %q", got, h1)
	}
	mustClaimHelm(t, name, "fp1", "b", lease, age, false)

	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET built_at = now() - interval '2 hours' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fp1", "b", lease, age, true)
	if err := testDB.ReleaseVirtualHelmIndexBuild(ctx(), name, "b", "fp1", time.Minute, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.Hash != h1 || cur.BuildFailures != 1 {
		t.Fatalf("after failed build: %+v err %v, want index %q with one failure", cur, err, h1)
	}
	mustClaimHelm(t, name, "fp1", "c", lease, age, false)
	mustClaimHelm(t, name, "fp2", "c", lease, age, true)
	if err := testDB.AbandonVirtualHelmIndexBuild(ctx(), name, "c"); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fp2", "d", lease, age, true)
	h2 := seedBlob(t, name+"-2")
	mustPublishHelm(t, name, "d", "fp2", h2)
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.BuildFailures != 0 || cur.Fingerprint != "fp2" || cur.BuiltAt.IsZero() {
		t.Fatalf("after publish: %+v err %v", cur, err)
	}
	var prev string
	if err := testDB.Pool.QueryRow(ctx(), `SELECT prev_index_hash FROM virtual_helm_index WHERE virtual_name = $1`, name).Scan(&prev); err != nil || prev != h1 {
		t.Fatalf("prev = %q, err %v, want %q", prev, err, h1)
	}

	if ok, err := testDB.InvalidateVirtualHelmIndex(ctx(), name, h1); err != nil || ok {
		t.Fatalf("invalidate by previous hash: ok=%v err=%v", ok, err)
	}
	mustClaimHelm(t, name, "fp2", "e", lease, age, false)
	if ok, err := testDB.InvalidateVirtualHelmIndex(ctx(), name, h2); err != nil || !ok {
		t.Fatalf("invalidate by current hash: ok=%v err=%v", ok, err)
	}
	if ok, err := testDB.InvalidateVirtualHelmIndex(ctx(), name, h2); err != nil || ok {
		t.Fatalf("second invalidate reported invalidated: ok=%v err=%v", ok, err)
	}
	if got := helmIndexHash(t, name); got != h2 {
		t.Fatalf("invalidated index stopped serving: %q", got)
	}
	mustClaimHelm(t, name, "fp2", "e", lease, age, true)
}

func TestVirtualHelmIndexRequiresHelmVirtual(t *testing.T) {
	requireDB(t)
	name := "vhi-rpm-" + time.Now().Format("150405.000000")
	v := seedVirtual(t, name, models.PackageRPM)
	mustClaimHelm(t, name, "fp", "a", time.Minute, time.Hour, false)
	mustClaimHelm(t, "vhi-no-such-virtual", "fp", "a", time.Minute, time.Hour, false)

	v.PackageType = models.PackageHelm
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fp", "a", time.Minute, time.Hour, true)
	mustPublishHelm(t, name, "a", "fp", seedBlob(t, name))
	v.PackageType = models.PackagePyPI
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := testDB.Pool.QueryRow(ctx(), `SELECT count(*) FROM virtual_helm_index WHERE virtual_name = $1`, name).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows after leaving helm = %d, err %v", rows, err)
	}
}

// TestFindOrphanedBlobsKeepsVirtualHelmIndex checks gc keeps the current and
// previous index, reaps older ones, and reaps all once the virtual is deleted.
func TestFindOrphanedBlobsKeepsVirtualHelmIndex(t *testing.T) {
	requireDB(t)
	name := "vhi-gc-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	orphaned := func(hash string) bool {
		t.Helper()
		blobs, err := testDB.FindOrphanedBlobs(ctx(), -time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return containsHash(blobs, hash)
	}
	publish := func(fp string) string {
		t.Helper()
		mustClaimHelm(t, name, fp, "a", time.Minute, time.Hour, true)
		h := seedBlob(t, name+"-"+fp)
		mustPublishHelm(t, name, "a", fp, h)
		return h
	}
	h1 := publish("fp1")
	h2 := publish("fp2")
	if orphaned(h1) || orphaned(h2) {
		t.Fatal("current or previous index orphaned")
	}
	h3 := publish("fp3")
	if !orphaned(h1) || orphaned(h2) || orphaned(h3) {
		t.Fatalf("after three builds: orphaned h1=%v h2=%v h3=%v, want only h1", orphaned(h1), orphaned(h2), orphaned(h3))
	}
	if err := testDB.DeleteVirtual(ctx(), name); err != nil {
		t.Fatal(err)
	}
	if !orphaned(h3) {
		t.Fatal("index of a deleted virtual not collectable")
	}
}

func TestHelmMetadataFingerprint(t *testing.T) {
	requireDB(t)
	repo := "vhi-local-" + time.Now().Format("150405.000000")
	fp := func() string {
		t.Helper()
		got, err := testDB.HelmMetadataFingerprint(ctx(), repo)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := fp(); got != "" {
		t.Fatalf("empty repo fingerprint = %q", got)
	}
	meta := &provider.HelmMetadata{RepoName: repo, FilePath: "a-1.0.0.tgz", ContentHash: "sha256:a", Name: "a", Version: "1.0.0", ChartYAML: "name: a"}
	if err := testDB.InsertHelmMetadata(ctx(), meta); err != nil {
		t.Fatal(err)
	}
	one := fp()
	if one == "" || fp() != one {
		t.Fatalf("one chart fingerprint unstable or empty: %q", one)
	}
	meta.FilePath, meta.ContentHash, meta.Version = "a-1.1.0.tgz", "sha256:b", "1.1.0"
	if err := testDB.InsertHelmMetadata(ctx(), meta); err != nil {
		t.Fatal(err)
	}
	two := fp()
	if two == one {
		t.Fatal("upload left fingerprint unchanged")
	}
	if err := testDB.DeleteHelmMetadata(ctx(), repo, "a-1.1.0.tgz"); err != nil {
		t.Fatal(err)
	}
	if got := fp(); got != one {
		t.Fatalf("delete fingerprint = %q, want %q", got, one)
	}
}

func helmRetryIn(t *testing.T, name string) time.Duration {
	t.Helper()
	var secs float64
	if err := testDB.Pool.QueryRow(ctx(), `SELECT COALESCE(EXTRACT(EPOCH FROM build_retry_at - now()), 0) FROM virtual_helm_index WHERE virtual_name = $1`, name).Scan(&secs); err != nil {
		t.Fatal(err)
	}
	return time.Duration(secs * float64(time.Second))
}

// TestVirtualHelmIndexLeaseTakeover checks an expired lease is taken over and
// the old owner can then neither publish, release, hold nor abandon it.
func TestVirtualHelmIndexLeaseTakeover(t *testing.T) {
	requireDB(t)
	name := "vhi-takeover-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	mustClaimHelm(t, name, "fp1", "a", time.Minute, time.Hour, true)
	mustClaimHelm(t, name, "fp1", "b", time.Minute, time.Hour, false)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET build_lease_expires = now() - interval '1 second' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fp1", "b", time.Minute, time.Hour, true)

	if ok, err := testDB.PublishVirtualHelmIndex(ctx(), name, "a", "fp1", seedBlob(t, name+"-a"), nil); err != nil || ok {
		t.Fatalf("old owner publish after takeover: ok=%v err=%v", ok, err)
	}
	if err := testDB.ReleaseVirtualHelmIndexBuild(ctx(), name, "a", "fp1", time.Minute, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := testDB.HoldVirtualHelmIndexBuild(ctx(), name, "a", "fp1", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := testDB.AbandonVirtualHelmIndexBuild(ctx(), name, "a"); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fp2", "c", time.Minute, time.Hour, false)
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.BuildFailures != 0 || helmRetryIn(t, name) != 0 {
		t.Fatalf("old owner changed the row: %+v err %v", cur, err)
	}
	h := seedBlob(t, name+"-b")
	mustPublishHelm(t, name, "b", "fp1", h)
	if got := helmIndexHash(t, name); got != h {
		t.Fatalf("index = %q, want the new owner's %q", got, h)
	}
}

// TestVirtualHelmIndexBackoff checks failures back off exponentially up to
// the cap, gate only the failed fingerprint, and a hold delays without
// counting a failure; publish records the included members and clears both.
func TestVirtualHelmIndexBackoff(t *testing.T) {
	requireDB(t)
	name := "vhi-backoff-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	const base, maxBackoff = 10 * time.Second, 35 * time.Second
	fail := func(fp string) {
		t.Helper()
		if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET build_retry_at = NULL WHERE virtual_name = $1`, name); err != nil {
			t.Fatal(err)
		}
		mustClaimHelm(t, name, fp, "a", time.Minute, time.Hour, true)
		if err := testDB.ReleaseVirtualHelmIndexBuild(ctx(), name, "a", fp, base, maxBackoff); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second, 35 * time.Second, 35 * time.Second} {
		fail("fp1")
		if got := helmRetryIn(t, name); got > want || got < want-5*time.Second {
			t.Fatalf("failure %d: retry in %v, want about %v", i+1, got, want)
		}
	}
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.BuildFailures != 4 {
		t.Fatalf("failures = %+v err %v, want 4", cur, err)
	}
	mustClaimHelm(t, name, "fp1", "a", time.Minute, time.Hour, false)
	mustClaimHelm(t, name, "fp2", "a", time.Minute, time.Hour, true)
	if err := testDB.HoldVirtualHelmIndexBuild(ctx(), name, "a", "fp2", time.Minute); err != nil {
		t.Fatal(err)
	}
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.BuildFailures != 0 || cur.AttemptFingerprint != "fp2" {
		t.Fatalf("hold of a new fingerprint kept the old failures: %+v err %v", cur, err)
	}
	if got := helmRetryIn(t, name); got < 55*time.Second {
		t.Fatalf("hold retry in %v, want about a minute", got)
	}
	mustClaimHelm(t, name, "fp2", "a", time.Minute, time.Hour, false)
	mustClaimHelm(t, name, "fp1", "a", time.Minute, time.Hour, true)

	h := seedBlob(t, name)
	if ok, err := testDB.PublishVirtualHelmIndex(ctx(), name, "a", "fp1", h, []string{"m1", "m2"}); err != nil || !ok {
		t.Fatalf("publish: ok=%v err=%v", ok, err)
	}
	cur, err := testDB.VirtualHelmIndex(ctx(), name)
	if err != nil || cur.BuildFailures != 0 || strings.Join(cur.Included, ",") != "m1,m2" || helmRetryIn(t, name) != 0 {
		t.Fatalf("after publish: %+v err %v", cur, err)
	}
	mustClaimHelm(t, name, "fp3", "a", time.Minute, time.Hour, true)
	mustPublishHelm(t, name, "a", "fp3", h)
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || len(cur.Included) != 0 || cur.Included == nil {
		t.Fatalf("publish without members kept included: %+v err %v", cur, err)
	}
}

// TestVirtualHelmIndexFailuresPerAttempt checks a failure of a new fingerprint
// starts the count and backoff afresh instead of inheriting the old ones.
func TestVirtualHelmIndexFailuresPerAttempt(t *testing.T) {
	requireDB(t)
	name := "vhi-attempt-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	const base, maxBackoff = 10 * time.Second, time.Hour
	fail := func(fp string) {
		t.Helper()
		if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET build_retry_at = NULL WHERE virtual_name = $1`, name); err != nil {
			t.Fatal(err)
		}
		mustClaimHelm(t, name, fp, "a", time.Minute, time.Hour, true)
		if err := testDB.ReleaseVirtualHelmIndexBuild(ctx(), name, "a", fp, base, maxBackoff); err != nil {
			t.Fatal(err)
		}
	}
	fail("fp1")
	fail("fp1")
	fail("fp1")
	fail("fp2")
	cur, err := testDB.VirtualHelmIndex(ctx(), name)
	if err != nil || cur.BuildFailures != 1 || cur.AttemptFingerprint != "fp2" {
		t.Fatalf("after a new fingerprint failed: %+v err %v, want one failure of fp2", cur, err)
	}
	if got := helmRetryIn(t, name); got > base || got < base-5*time.Second {
		t.Fatalf("retry in %v, want about %v", got, base)
	}
}

// TestVirtualHelmIndexOtherAttemptBackoff checks a failed build of another
// state does not delay refreshing the published one once it ages out.
func TestVirtualHelmIndexOtherAttemptBackoff(t *testing.T) {
	requireDB(t)
	name := "vhi-other-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	mustClaimHelm(t, name, "fpA", "a", time.Minute, time.Hour, true)
	mustPublishHelm(t, name, "a", "fpA", seedBlob(t, name))
	mustClaimHelm(t, name, "fpB", "a", time.Minute, time.Hour, true)
	if err := testDB.ReleaseVirtualHelmIndexBuild(ctx(), name, "a", "fpB", time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fpB", "a", time.Minute, time.Hour, false)
	mustClaimHelm(t, name, "fpA", "a", time.Minute, time.Hour, false)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET built_at = now() - interval '2 hours' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	mustClaimHelm(t, name, "fpA", "a", time.Minute, time.Hour, true)
}

// TestVirtualHelmIndexRecordState checks the record reports the database's
// age of the index and whether a live lease is held.
func TestVirtualHelmIndexRecordState(t *testing.T) {
	requireDB(t)
	name := "vhi-state-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	mustClaimHelm(t, name, "fp1", "a", time.Minute, time.Hour, true)
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || !cur.Building || cur.Age != 0 {
		t.Fatalf("claimed: %+v err %v, want building with no age", cur, err)
	}
	if ok, err := testDB.PublishVirtualHelmIndex(ctx(), name, "a", "fp1", seedBlob(t, name), []string{"m1", "m2"}); err != nil || !ok {
		t.Fatalf("publish: ok=%v err=%v", ok, err)
	}
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET built_at = now() - interval '90 minutes' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	cur, err := testDB.VirtualHelmIndex(ctx(), name)
	if err != nil || cur.Building || cur.Age < 89*time.Minute || cur.Age > 91*time.Minute {
		t.Fatalf("published: %+v err %v, want idle and about 90m old", cur, err)
	}
	mustClaimHelm(t, name, "fp2", "b", time.Minute, time.Hour, true)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_helm_index SET build_lease_expires = now() - interval '1 second' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	if cur, err := testDB.VirtualHelmIndex(ctx(), name); err != nil || cur.Building {
		t.Fatalf("expired lease reported building: %+v err %v", cur, err)
	}
}
