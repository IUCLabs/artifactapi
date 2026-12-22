package database

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/migrations"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func seedVirtual(t *testing.T, name string, pt models.PackageType) *models.Virtual {
	t.Helper()
	v := &models.Virtual{Name: name, PackageType: pt, Members: []string{"m1", "m2"}}
	if err := testDB.CreateVirtual(ctx(), v); err != nil {
		t.Fatalf("seed virtual: %v", err)
	}
	return v
}

// mustClaimVirtual claims as a refresh does, against the set it just read.
func mustClaimVirtual(t *testing.T, name, fp, owner string, lease time.Duration, want bool) {
	t.Helper()
	var published string
	if cur, err := testDB.VirtualRPMRepodata(ctx(), name); err != nil {
		t.Fatal(err)
	} else if cur != nil {
		published = cur.Fingerprint
	}
	got, err := testDB.ClaimVirtualRPMRepodataBuild(ctx(), name, fp, published, owner, lease)
	if err != nil {
		t.Fatalf("claim by %s: %v", owner, err)
	}
	if got != want {
		t.Fatalf("claim by %s at %q = %v, want %v", owner, fp, got, want)
	}
}

func virtualSet(t *testing.T, tag, fp string) provider.RPMRepodataIndex {
	t.Helper()
	set := repodataSet(t, tag, 0)
	set.Fingerprint = fp
	return set
}

func mustPublishVirtual(t *testing.T, name, owner string, set provider.RPMRepodataIndex) {
	t.Helper()
	if ok, err := testDB.PublishVirtualRPMRepodata(ctx(), name, owner, set); err != nil || !ok {
		t.Fatalf("publish by %s: ok=%v err=%v", owner, ok, err)
	}
}

func virtualBackoff(t *testing.T, name string) (int, time.Duration) {
	t.Helper()
	var failures int
	var wait float64
	if err := testDB.Pool.QueryRow(ctx(), `
		SELECT build_failures, COALESCE(extract(epoch FROM build_retry_at - now())::float8, 0)
		  FROM virtual_rpm_repodata WHERE virtual_name = $1`, name).Scan(&failures, &wait); err != nil {
		t.Fatal(err)
	}
	return failures, time.Duration(wait * float64(time.Second))
}

func mustVirtualSet(t *testing.T, name string, want *provider.RPMRepodataIndex) {
	t.Helper()
	cur, err := testDB.VirtualRPMRepodata(ctx(), name)
	if err != nil {
		t.Fatal(err)
	}
	if (cur == nil) != (want == nil) || (cur != nil && *cur != *want) {
		t.Fatalf("virtual set = %+v, want %+v", cur, want)
	}
}

// TestVirtualRPMRepodataBuildLease runs the real SQL: a claim only when the
// fingerprint moved, one builder per virtual, backoff after failure, expiry of
// a dead owner's lease, rotation of the previous set, abandon and invalidate.
func TestVirtualRPMRepodataBuildLease(t *testing.T) {
	requireDB(t)
	name := "vrd-lease-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	const lease = time.Minute

	mustVirtualSet(t, name, nil)
	mustClaimVirtual(t, name, "fp1", "a", lease, true)
	mustClaimVirtual(t, name, "fp1", "b", lease, false)
	mustClaimVirtual(t, name, "fp2", "b", lease, false)
	mustVirtualSet(t, name, nil)

	set1 := virtualSet(t, name+"-1", "fp1")
	if ok, err := testDB.PublishVirtualRPMRepodata(ctx(), name, "b", set1); err != nil || ok {
		t.Fatalf("non-owner publish: ok=%v err=%v", ok, err)
	}
	mustPublishVirtual(t, name, "a", set1)
	mustVirtualSet(t, name, &set1)
	mustClaimVirtual(t, name, "fp1", "b", lease, false)

	mustClaimVirtual(t, name, "fp2", "b", lease, true)
	if err := testDB.ReleaseVirtualRPMRepodataBuild(ctx(), name, "b", time.Minute, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	mustVirtualSet(t, name, &set1)
	if n, wait := virtualBackoff(t, name); n != 1 || wait < 55*time.Second || wait > time.Minute {
		t.Fatalf("after one failure: failures=%d retry in %v", n, wait)
	}
	mustClaimVirtual(t, name, "fp2", "c", lease, false)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_rpm_repodata SET build_retry_at = now() - interval '1 second' WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}
	mustClaimVirtual(t, name, "fp2", "c", lease, true)
	if err := testDB.ReleaseVirtualRPMRepodataBuild(ctx(), name, "c", time.Minute, 90*time.Second); err != nil {
		t.Fatal(err)
	}
	if n, wait := virtualBackoff(t, name); n != 2 || wait < 85*time.Second || wait > 90*time.Second {
		t.Fatalf("after two failures: failures=%d retry in %v, want capped at 90s", n, wait)
	}
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_rpm_repodata SET build_retry_at = NULL WHERE virtual_name = $1`, name); err != nil {
		t.Fatal(err)
	}

	mustClaimVirtual(t, name, "fp2", "dead", -time.Second, true)
	mustClaimVirtual(t, name, "fp2", "d", lease, true)
	if ok, _ := testDB.PublishVirtualRPMRepodata(ctx(), name, "dead", virtualSet(t, name+"-dead", "fp2")); ok {
		t.Fatal("an expired owner published over its successor")
	}
	set2 := virtualSet(t, name+"-2", "fp2")
	mustPublishVirtual(t, name, "d", set2)
	want := withPrev(set2, set1)
	mustVirtualSet(t, name, &want)
	if n, wait := virtualBackoff(t, name); n != 0 || wait != 0 {
		t.Fatalf("publish left failures=%d retry in %v", n, wait)
	}
	mustClaimVirtual(t, name, "fp2", "e", lease, false)

	mustClaimVirtual(t, name, "fp3", "e", lease, true)
	if err := testDB.AbandonVirtualRPMRepodataBuild(ctx(), name, "e"); err != nil {
		t.Fatal(err)
	}
	if n, wait := virtualBackoff(t, name); n != 0 || wait != 0 {
		t.Fatalf("abandoned build left failures=%d retry in %v", n, wait)
	}
	mustClaimVirtual(t, name, "fp3", "f", lease, true)
	if err := testDB.AbandonVirtualRPMRepodataBuild(ctx(), name, "f"); err != nil {
		t.Fatal(err)
	}

	if ok, err := testDB.InvalidateVirtualRPMRepodata(ctx(), name, set1.Primary); err != nil || ok {
		t.Fatalf("invalidate by a previous set's hash: ok=%v err=%v", ok, err)
	}
	mustClaimVirtual(t, name, "fp2", "g", lease, false)
	if ok, err := testDB.InvalidateVirtualRPMRepodata(ctx(), name, set2.Other); err != nil || !ok {
		t.Fatalf("invalidate by a current hash: ok=%v err=%v", ok, err)
	}
	invalidated := want
	invalidated.Invalidated = true
	mustVirtualSet(t, name, &invalidated)
	mustClaimVirtual(t, name, "fp2", "g", lease, true)
	mustPublishVirtual(t, name, "g", set2)
	mustVirtualSet(t, name, &want)
}

// TestVirtualRPMRepodataClaimRequiresPublishedRead checks a claim judged
// against a set that has since been replaced, or against no set, never wins.
func TestVirtualRPMRepodataClaimRequiresPublishedRead(t *testing.T) {
	requireDB(t)
	name := "vrd-cas-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	claim := func(fp, published string) bool {
		t.Helper()
		ok, err := testDB.ClaimVirtualRPMRepodataBuild(ctx(), name, fp, published, "a", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if err := testDB.AbandonVirtualRPMRepodataBuild(ctx(), name, "a"); err != nil {
				t.Fatal(err)
			}
		}
		return ok
	}
	if claim("fp1", "fp0") {
		t.Fatal("claimed an unbuilt virtual judged against a published set")
	}
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
	mustPublishVirtual(t, name, "a", virtualSet(t, name+"-1", "fp1"))
	mustClaimVirtual(t, name, "fp2", "a", time.Minute, true)
	mustPublishVirtual(t, name, "a", virtualSet(t, name+"-2", "fp2"))
	if claim("fp3", "fp1") {
		t.Fatal("claimed over a set published after the one it judged")
	}
	if claim("fp3", "") {
		t.Fatal("claimed a published virtual judged as unbuilt")
	}
	if !claim("fp3", "fp2") {
		t.Fatal("claim against the current set failed")
	}
}

// TestVirtualRPMRepodataBackoffOnlyGatesFailedFingerprint checks a failed
// build delays a retry of its own fingerprint, while a changed one claims at
// once and starts its failure count afresh.
func TestVirtualRPMRepodataBackoffOnlyGatesFailedFingerprint(t *testing.T) {
	requireDB(t)
	name := "vrd-backoff-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	for range 2 {
		if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtual_rpm_repodata SET build_retry_at = NULL WHERE virtual_name = $1`, name); err != nil {
			t.Fatal(err)
		}
		mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
		if err := testDB.ReleaseVirtualRPMRepodataBuild(ctx(), name, "a", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := virtualBackoff(t, name); n != 2 {
		t.Fatalf("failures=%d, want 2", n)
	}
	mustClaimVirtual(t, name, "fp1", "b", time.Minute, false)
	mustClaimVirtual(t, name, "fp2", "b", time.Minute, true)
	if n, wait := virtualBackoff(t, name); n != 0 || wait != 0 {
		t.Fatalf("a changed fingerprint kept failures=%d retry in %v", n, wait)
	}
	mustPublishVirtual(t, name, "b", virtualSet(t, name+"-2", "fp2"))
}

func TestVirtualRPMRepodataClaimRequiresRPMVirtual(t *testing.T) {
	requireDB(t)
	name := "vrd-helm-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageHelm)
	mustClaimVirtual(t, name, "fp", "a", time.Minute, false)
	mustClaimVirtual(t, "vrd-no-such-virtual", "fp", "a", time.Minute, false)
}

// TestVirtualRPMRepodataTypeChange checks a virtual leaving rpm drops its row,
// a build that won its claim before cannot publish, and an unrelated update
// keeps the set.
func TestVirtualRPMRepodataTypeChange(t *testing.T) {
	requireDB(t)
	name := "vrd-type-" + time.Now().Format("150405.000000")
	v := seedVirtual(t, name, models.PackageRPM)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
	set1 := virtualSet(t, name+"-1", "fp1")
	mustPublishVirtual(t, name, "a", set1)

	v.Description = "renamed"
	v.Members = []string{"m3"}
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	mustVirtualSet(t, name, &set1)

	mustClaimVirtual(t, name, "fp2", "a", time.Minute, true)
	v.PackageType = models.PackageHelm
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := testDB.Pool.QueryRow(ctx(), `SELECT count(*) FROM virtual_rpm_repodata WHERE virtual_name = $1`, name).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows after leaving rpm = %d, err %v", rows, err)
	}
	if ok, err := testDB.PublishVirtualRPMRepodata(ctx(), name, "a", virtualSet(t, name+"-2", "fp2")); err != nil || ok {
		t.Fatalf("publish after leaving rpm: ok=%v err=%v", ok, err)
	}
	mustClaimVirtual(t, name, "fp2", "a", time.Minute, false)

	v.PackageType = models.PackageRPM
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	mustVirtualSet(t, name, nil)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
}

// TestVirtualRPMRepodataPublishRequiresRPM checks a claim won before the type
// changed under it, bypassing UpdateVirtual, still cannot publish.
func TestVirtualRPMRepodataPublishRequiresRPM(t *testing.T) {
	requireDB(t)
	name := "vrd-pub-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtuals SET package_type = 'helm' WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
	if ok, err := testDB.PublishVirtualRPMRepodata(ctx(), name, "a", virtualSet(t, name+"-1", "fp1")); err != nil || ok {
		t.Fatalf("publish on a non-rpm virtual: ok=%v err=%v", ok, err)
	}
}

// TestVirtualRPMRepodataPublishRejectsEmptyFingerprint checks a set with no
// fingerprint, which no claim could ever match again, is refused and the lease
// kept.
func TestVirtualRPMRepodataPublishRejectsEmptyFingerprint(t *testing.T) {
	requireDB(t)
	name := "vrd-nofp-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
	if ok, err := testDB.PublishVirtualRPMRepodata(ctx(), name, "a", virtualSet(t, name+"-1", "")); err == nil || ok {
		t.Fatalf("publish with an empty fingerprint: ok=%v err=%v, want an error", ok, err)
	}
	mustVirtualSet(t, name, nil)
	mustPublishVirtual(t, name, "a", virtualSet(t, name+"-1", "fp1"))
}

// TestVirtualRPMRepodataClaimRacesTypeChange runs UpdateVirtual leaving rpm, or
// DeleteVirtual, held mid-transaction after it has locked the virtual's row,
// while a claim runs: the claim must wait for that row and then see the
// virtual gone from rpm, leaving no row naming blobs gc reaps.
func TestVirtualRPMRepodataClaimRacesTypeChange(t *testing.T) {
	requireDB(t)
	leaveRPM := func(v *models.Virtual) error {
		v.PackageType = models.PackageHelm
		return testDB.UpdateVirtual(ctx(), v)
	}
	deleteVirtual := func(v *models.Virtual) error { return testDB.DeleteVirtual(ctx(), v.Name) }
	for _, tc := range []struct {
		name      string
		published bool
		change    func(*models.Virtual) error
	}{
		{"unbuilt", false, leaveRPM},
		{"published", true, leaveRPM},
		{"deleted", true, deleteVirtual},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "vrd-race-" + tc.name + "-" + time.Now().Format("150405.000000")
			v := seedVirtual(t, name, models.PackageRPM)
			if tc.published {
				mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
				mustPublishVirtual(t, name, "a", virtualSet(t, name+"-1", "fp1"))
			}

			// Holding the table stops the change at its repodata delete, after it locked the virtual's row.
			blocker, err := testDB.Pool.Begin(ctx())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(ctx()) }()
			if _, err := blocker.Exec(ctx(), `LOCK TABLE virtual_rpm_repodata IN SHARE ROW EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}

			changed := make(chan error, 1)
			go func() { changed <- tc.change(v) }()
			waitLockWaiters(t, 1)
			type result struct {
				ok  bool
				err error
			}
			claimed := make(chan result, 1)
			go func() {
				ok, err := testDB.ClaimVirtualRPMRepodataBuild(ctx(), name, "fp2", "", "b", time.Minute)
				claimed <- result{ok, err}
			}()
			waitLockWaiters(t, 2)
			if err := blocker.Rollback(ctx()); err != nil {
				t.Fatal(err)
			}
			if err := <-changed; err != nil {
				t.Fatal(err)
			}
			got := <-claimed
			if got.err != nil || got.ok {
				t.Fatalf("claim = %v, err %v; want false once the virtual left rpm", got.ok, got.err)
			}
			var rows int
			if err := testDB.Pool.QueryRow(ctx(), `SELECT count(*) FROM virtual_rpm_repodata WHERE virtual_name = $1`, name).Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("rows after the race = %d, err %v; want none", rows, err)
			}
		})
	}
}

// waitLockWaiters waits until n sessions are queued on virtual_rpm_repodata.
func waitLockWaiters(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		if err := testDB.Pool.QueryRow(ctx(), `
			SELECT count(*) FROM pg_locks WHERE relation = 'virtual_rpm_repodata'::regclass AND NOT granted`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions waiting on virtual_rpm_repodata, want %d", waiting, n)
		}
	}
}

func TestVirtualRPMRepodataClaimRejectsEmptyFingerprint(t *testing.T) {
	requireDB(t)
	name := "vrd-claimnofp-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
	if ok, err := testDB.ClaimVirtualRPMRepodataBuild(ctx(), name, "", "", "a", time.Minute); err == nil || ok {
		t.Fatalf("claim with an empty fingerprint: ok=%v err=%v, want an error", ok, err)
	}
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
}

// TestVirtualRPMRepodataTypeChangeFromNonRPM checks a row left on a non-rpm
// virtual is dropped when it changes type, even into rpm, so an old set is
// never served again.
func TestVirtualRPMRepodataTypeChangeFromNonRPM(t *testing.T) {
	requireDB(t)
	name := "vrd-fromhelm-" + time.Now().Format("150405.000000")
	v := seedVirtual(t, name, models.PackageRPM)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
	mustPublishVirtual(t, name, "a", virtualSet(t, name+"-1", "fp1"))
	if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtuals SET package_type = 'helm' WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
	v.PackageType = models.PackageRPM
	if err := testDB.UpdateVirtual(ctx(), v); err != nil {
		t.Fatal(err)
	}
	mustVirtualSet(t, name, nil)
	mustClaimVirtual(t, name, "fp1", "a", time.Minute, true)
}

func TestUpdateVirtualMissingIsNoop(t *testing.T) {
	requireDB(t)
	if err := testDB.UpdateVirtual(ctx(), &models.Virtual{Name: "vrd-missing", PackageType: models.PackageRPM}); err != nil {
		t.Fatalf("update of a missing virtual: %v", err)
	}
}

// TestFindOrphanedBlobsKeepsVirtualRepodata checks gc keeps a virtual's
// current set and the data files of the one it replaced, reaps older ones, and
// reaps all once the virtual is deleted, which cascades its row.
func TestFindOrphanedBlobsKeepsVirtualRepodata(t *testing.T) {
	requireDB(t)
	name := "vrd-gc-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)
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
	publish := func(fp string) provider.RPMRepodataIndex {
		t.Helper()
		mustClaimVirtual(t, name, fp, "a", time.Minute, true)
		set := virtualSet(t, name+"-"+fp, fp)
		mustPublishVirtual(t, name, "a", set)
		return set
	}

	set1 := publish("fp1")
	if got := orphaned(set1); !equal(got, none) {
		t.Fatalf("live set orphaned: %v", got)
	}
	set2 := publish("fp2")
	if got := orphaned(set1); !equal(got, onlyRepomd) {
		t.Fatalf("previous set: orphaned %v, want only its repomd", got)
	}
	set3 := publish("fp3")
	if got := orphaned(set1); !equal(got, all) {
		t.Fatalf("set two builds old not collectable: %v", got)
	}
	if got := orphaned(set2); !equal(got, onlyRepomd) {
		t.Fatalf("previous set: orphaned %v, want only its repomd", got)
	}
	if got := orphaned(set3); !equal(got, none) {
		t.Fatalf("live set orphaned: %v", got)
	}

	setType := func(pt models.PackageType) {
		t.Helper()
		if _, err := testDB.Pool.Exec(ctx(), `UPDATE virtuals SET package_type = $2 WHERE name = $1`, name, pt); err != nil {
			t.Fatal(err)
		}
	}
	setType(models.PackageHelm)
	if got := orphaned(set3); !equal(got, all) {
		t.Fatalf("set of a non-rpm virtual not collectable: %v", got)
	}
	setType(models.PackageRPM)
	if got := orphaned(set3); !equal(got, none) {
		t.Fatalf("live set orphaned once rpm again: %v", got)
	}

	if err := testDB.DeleteVirtual(ctx(), name); err != nil {
		t.Fatal(err)
	}
	if got := orphaned(set3); !equal(got, all) {
		t.Fatalf("set of a deleted virtual not collectable: %v", got)
	}
	var rows int
	if err := testDB.Pool.QueryRow(ctx(), `SELECT count(*) FROM virtual_rpm_repodata WHERE virtual_name = $1`, name).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("repodata rows after DeleteVirtual = %d, err %v", rows, err)
	}
}

// 0022 and 0024 are re-runnable: drop the table inside a rolled-back
// transaction, apply each twice, and the claim works against the recreated table.
func TestVirtualRPMRepodataMigration(t *testing.T) {
	requireDB(t)
	c := context.Background()
	body, err := migrations.FS.ReadFile("0022_virtual_rpm_repodata.sql")
	if err != nil {
		t.Fatal(err)
	}
	col, err := migrations.FS.ReadFile("0024_virtual_rpm_repodata_build_fingerprint.sql")
	if err != nil {
		t.Fatal(err)
	}
	name := "mig22-" + time.Now().Format("150405.000000")
	seedVirtual(t, name, models.PackageRPM)

	tx, err := testDB.Pool.Begin(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(c) }()
	for _, stmt := range []string{`DROP TABLE virtual_rpm_repodata`, string(body), string(body), string(col), string(col)} {
		if _, err := tx.Exec(c, stmt); err != nil {
			t.Fatalf("%s: %v", strings.SplitN(stmt, "\n", 2)[0], err)
		}
	}
	var fk string
	if err := tx.QueryRow(c, `
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conrelid = 'virtual_rpm_repodata'::regclass AND contype = 'f'`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fk, "REFERENCES virtuals(name) ON DELETE CASCADE") {
		t.Fatalf("foreign key = %q", fk)
	}
	if ok, err := claimVirtualRPMRepodataBuild(c, tx, name, "fp", "", "a", time.Minute); err != nil || !ok {
		t.Fatalf("claim after 0022 = %v, err %v; want true", ok, err)
	}
}
