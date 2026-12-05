package v2

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

type hookBlobs []byte

func (b hookBlobs) Download(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

type hookDB struct{ rpms []*provider.RPMMetadata }

func (d *hookDB) InsertRPMMetadata(_ context.Context, m *provider.RPMMetadata) error {
	d.rpms = append(d.rpms, m)
	return nil
}

func (d *hookDB) InsertDebMetadata(context.Context, *provider.DebMetadata) error { return nil }

func TestRunUploadHookRecoversMalformedRPM(t *testing.T) {
	// Provides names without flags make rpmlib's Provides() panic.
	malformed := testsupport.BuildRPM("broken", append(testsupport.NEVRATags("broken", "1", "1", "x86_64"),
		testsupport.StringArrayTag(1047, "broken"),
	))
	db := &hookDB{}
	runUploadHook(&rpm.Provider{}, "rpm-local", "Packages/broken-1-1.x86_64.rpm", "sha256:00", hookBlobs(malformed), db)
	if len(db.rpms) != 0 {
		t.Fatalf("malformed rpm recorded metadata: %+v", db.rpms)
	}

	valid := testsupport.BuildRPM("demo", testsupport.NEVRATags("demo", "1", "1", "x86_64"))
	runUploadHook(&rpm.Provider{}, "rpm-local", "Packages/demo-1-1.x86_64.rpm", "sha256:01", hookBlobs(valid), db)
	if len(db.rpms) != 1 || db.rpms[0].Name != "demo" {
		t.Fatalf("valid rpm after recovered panic: got %+v", db.rpms)
	}
}
