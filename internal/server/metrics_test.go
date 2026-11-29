package server

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestPublicRouterDoesNotServeMetrics(t *testing.T) {
	requireStack(t)
	resp, err := http.Get(testTS.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("/metrics served on the public router: %s", body)
	}
}

func TestRouterRecordsRoutePattern(t *testing.T) {
	requireStack(t)
	c := metrics.HTTPRequests.WithLabelValues("/api/v1/remote/{remoteName}/*", "GET", "4xx")
	before := testutil.ToFloat64(c)
	resp, err := http.Get(testTS.URL + "/api/v1/remote/no-such-remote/some/file.bin")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := testutil.ToFloat64(c) - before; got != 1 {
		t.Errorf("route pattern counter delta = %v, want 1", got)
	}
}

func TestRemoteStorage(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := models.Remote{Name: "met-storage", PackageType: models.PackageGeneric, RepoType: models.RepoTypeRemote, BaseURL: upstream.URL}
	if err := testSrv.db.CreateRemote(ctx, &r); err != nil {
		t.Fatal(err)
	}
	if err := testSrv.db.UpsertBlob(ctx, "sha256:metstorage", "blobs/x", 123, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if err := testSrv.db.UpsertArtifact(ctx, r.Name, "a.bin", "sha256:metstorage", ""); err != nil {
		t.Fatal(err)
	}
	rows, err := testSrv.remoteStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Remote == r.Name {
			if row.Objects != 1 || row.Bytes != 123 {
				t.Errorf("row = %+v, want 1 object / 123 bytes", row)
			}
			return
		}
	}
	t.Errorf("remote %s missing from %+v", r.Name, rows)
}
