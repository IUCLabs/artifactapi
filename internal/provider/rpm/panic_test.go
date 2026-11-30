package rpm

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	rpmlib "github.com/cavaliergopher/rpm"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

// longFileSizesRPM mirrors stablyai/orca 1.4.257/1.4.258: file sizes only in
// LONGFILESIZES (5008), no FILESIZES (1028).
func longFileSizesRPM() []byte {
	return testsupport.BuildRPM("orca-ide", append(testsupport.NEVRATags("orca-ide", "1.4.258", "1", "x86_64"),
		testsupport.IntTag(1116, 4, 0, 1),
		testsupport.StringArrayTag(1117, "Orca", "orca-ide"),
		testsupport.StringArrayTag(1118, "/opt/", "/opt/Orca/"),
		testsupport.IntTag(1030, 2, 0o40755, 0o100755),
		testsupport.IntTag(5008, 8, 4096, 1<<20),
	))
}

func TestRPMFilesLongFileSizesHeader(t *testing.T) {
	pkg, err := rpmlib.Read(bytes.NewReader(longFileSizesRPM()))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("rpmlib Files() no longer panics on LONGFILESIZES; rpmFiles may be redundant")
			}
		}()
		pkg.Files()
	}()

	want := []provider.RPMFile{{Path: "/opt/Orca", Type: "dir"}, {Path: "/opt/Orca/orca-ide"}}
	if got := rpmFiles(&pkg.Header); !reflect.DeepEqual(got, want) {
		t.Fatalf("rpmFiles = %+v, want %+v", got, want)
	}
}

func TestRPMFilesInconsistentHeader(t *testing.T) {
	h := &rpmlib.Header{Tags: map[int]*rpmlib.Tag{
		1116: {Value: []int64{0, 5}},
		1117: {Value: []string{"a", "b", "c"}},
		1118: {Value: []string{"/x/"}},
	}}
	want := []provider.RPMFile{{Path: "/x/a"}}
	if got := rpmFiles(h); !reflect.DeepEqual(got, want) {
		t.Fatalf("rpmFiles = %+v, want %+v", got, want)
	}
	if got := rpmFiles(&rpmlib.Header{}); got == nil || len(got) != 0 {
		t.Fatalf("empty header: got %#v, want empty non-nil slice", got)
	}
}

// A LONGFILESIZES asset derives normally, and an asset whose parse panics
// (provides names without flags) is skipped without failing the scan.
func TestGitHubScanSurvivesMalformedHeaders(t *testing.T) {
	fx := newGitHubFixture(t, true)
	fx.rpmBytes["orca-ide-1.4.258.x86_64.rpm"] = longFileSizesRPM()
	fx.rpmBytes["broken-1-1.x86_64.rpm"] = testsupport.BuildRPM("broken", append(testsupport.NEVRATags("broken", "1", "1", "x86_64"),
		testsupport.StringArrayTag(1047, "broken"),
	))
	p := newTestProvider()
	store := newFakeStore()

	if err := p.scan(context.Background(), fx.remote(), store); err != nil {
		t.Fatalf("scan: %v", err)
	}
	rows, _ := store.ListRPMMetadataEntries(context.Background(), "acme-rpm")
	byName := map[string]provider.RPMMetadata{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	if len(rows) != 2 || byName["demo"].Name == "" || len(byName["orca-ide"].Files) != 2 {
		t.Fatalf("want demo + orca-ide (2 files), got %+v", rows)
	}
}

func TestSyncerSurvivesPanickingScan(t *testing.T) {
	fx := newGitHubFixture(t, true)
	store := newFakeSyncStore()
	store.panics = true
	s := newSyncer(store, newTestProvider(), testSyncConfig())
	remote := fx.remote()

	s.process(context.Background(), syncJob{remote: remote, prime: true})

	if !store.lastResult.Failed {
		t.Fatal("panicking scan was not recorded as a failed sync")
	}
	if _, held := store.leaseOwner[remote.Name]; held {
		t.Fatal("lease still held after panicking scan")
	}
	if s.active[remote.Name] {
		t.Fatal("remote still marked active after panicking scan")
	}
}
