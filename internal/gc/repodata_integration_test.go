package gc

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// TestSweepKeepsPublishedRepodata drives shared repodata through real S3 and
// Postgres, for a cache_repodata github_rpm remote and for a local rpm repo:
// the published set and the data files of the set it replaced survive a sweep
// past the grace period, and older sets are reaped.
func TestSweepKeepsPublishedRepodata(t *testing.T) {
	if testDB == nil {
		t.Skip("Docker unavailable")
	}
	for kind, remote := range map[string]models.Remote{
		"github_rpm": {
			PackageType: models.PackageGitHubRPM, RepoType: models.RepoTypeRemote,
			BaseURL: "https://api.github.com/repos/acme/tools", ReleasesRemote: "github", MutableTTL: 3600, CacheRepodata: true,
		},
		"local rpm": {PackageType: models.PackageRPM, RepoType: models.RepoTypeLocal},
	} {
		t.Run(kind, func(t *testing.T) { sweepKeepsPublishedRepodata(t, remote) })
	}
}

func sweepKeepsPublishedRepodata(t *testing.T, remote models.Remote) {
	ctx := context.Background()
	name := "gc-repodata-" + time.Now().Format("150405.000000")
	remote.Name = name
	if err := testDB.CreateRemote(ctx, &remote); err != nil {
		t.Fatal(err)
	}
	blobs := rpm.NewS3RepodataBlobs(testStore, testDB)
	addRow := func(file string) {
		t.Helper()
		if err := testDB.InsertRPMMetadata(ctx, &provider.RPMMetadata{RepoName: name, FilePath: file, Name: file}); err != nil {
			t.Fatal(err)
		}
	}

	publish := func(tag string) provider.RPMRepodataIndex {
		t.Helper()
		if ok, err := testDB.ClaimRPMRepodataBuild(ctx, name, "builder", time.Minute); err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", tag, ok, err)
		}
		count, maxID, err := testDB.RPMMetadataFingerprint(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		idx := provider.RPMRepodataIndex{Count: count, MaxID: maxID}
		for _, f := range []*string{&idx.Repomd, &idx.Primary, &idx.Filelists, &idx.Other} {
			if *f, err = blobs.Put(ctx, []byte(tag+"-"+name+"-"+time.Now().String()), "application/gzip"); err != nil {
				t.Fatal(err)
			}
		}
		if ok, err := testDB.PublishRPMRepodata(ctx, name, "builder", idx); err != nil || !ok {
			t.Fatalf("publish %s: ok=%v err=%v", tag, ok, err)
		}
		if _, err := testDB.Pool.Exec(ctx, `UPDATE blobs SET created_at = now() - interval '2 hours' WHERE content_hash = ANY($1)`,
			[]string{idx.Repomd, idx.Primary, idx.Filelists, idx.Other}); err != nil {
			t.Fatal(err)
		}
		return idx
	}
	readable := func(hashes ...string) int {
		n := 0
		for _, h := range hashes {
			if rc, _, err := blobs.Open(ctx, h); err == nil {
				_, _ = io.Copy(io.Discard, rc)
				_ = rc.Close()
				n++
			}
		}
		return n
	}
	all := func(idx provider.RPMRepodataIndex) []string {
		return []string{idx.Repomd, idx.Primary, idx.Filelists, idx.Other}
	}

	addRow("a.rpm")
	set1 := publish("one")
	New(testDB, testStore, time.Hour).sweep(ctx)
	if n := readable(all(set1)...); n != 4 {
		t.Fatalf("published set readable after sweep: %d/4", n)
	}

	addRow("b.rpm")
	set2 := publish("two")
	New(testDB, testStore, time.Hour).sweep(ctx)
	if n := readable(set1.Primary, set1.Filelists, set1.Other); n != 3 {
		t.Fatalf("previous set's data files readable after sweep: %d/3", n)
	}
	if n := readable(set1.Repomd); n != 0 {
		t.Fatal("previous set's repomd still readable after sweep")
	}
	if n := readable(all(set2)...); n != 4 {
		t.Fatalf("current set readable after sweep: %d/4", n)
	}

	addRow("c.rpm")
	set3 := publish("three")
	New(testDB, testStore, time.Hour).sweep(ctx)
	if n := readable(all(set1)...); n != 0 {
		t.Fatalf("set two generations old still readable after sweep: %d/4", n)
	}
	if n := readable(set2.Primary, set2.Filelists, set2.Other); n != 3 {
		t.Fatalf("previous set's data files readable after sweep: %d/3", n)
	}
	if n := readable(all(set3)...); n != 4 {
		t.Fatalf("current set readable after sweep: %d/4", n)
	}
}
