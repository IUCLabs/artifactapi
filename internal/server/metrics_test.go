package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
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
	dbRows, err := testSrv.db.GetRemoteStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := storageMetrics(dbRows)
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

func TestRefreshMetricsForgetsUnconfiguredRemotes(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := models.Remote{Name: "met-configured", PackageType: models.PackageGeneric, RepoType: models.RepoTypeRemote, BaseURL: upstream.URL}
	if err := testSrv.db.CreateRemote(ctx, &r); err != nil {
		t.Fatal(err)
	}
	v := models.Virtual{Name: "met-virtual", PackageType: models.PackageGeneric, Members: []string{r.Name}}
	if err := testSrv.db.CreateVirtual(ctx, &v); err != nil {
		t.Fatal(err)
	}
	metrics.ServedBytes.WithLabelValues(v.Name, "generic", "immutable", "virtual").Add(1)
	metrics.SyncLastSuccess.WithLabelValues("github_rpm", r.Name).SetToCurrentTime()
	metrics.SyncLastSuccess.WithLabelValues("github_rpm", "met-deleted").SetToCurrentTime()
	metrics.UpstreamRequests.WithLabelValues("met-deleted", "2xx").Inc()

	if err := testSrv.refreshMetrics(ctx); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, name := range metrics.KnownRemotes() {
		known[name] = true
	}
	if known["met-deleted"] {
		t.Error("series of an unconfigured remote survived refresh")
	}
	if !known[r.Name] {
		t.Error("series of a configured remote were dropped")
	}
	if !known[v.Name] {
		t.Error("series of a configured virtual were dropped")
	}
}

func TestRemoteStorageIncludesLocalFiles(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	r := models.Remote{Name: "met-local-storage", PackageType: models.PackageGeneric, RepoType: models.RepoTypeLocal}
	if err := testSrv.db.CreateRemote(ctx, &r); err != nil {
		t.Fatal(err)
	}
	if err := testSrv.db.UpsertBlob(ctx, "sha256:metlocal", "blobs/l", 40, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a.bin", "copy-of-a.bin"} {
		if err := testSrv.db.CreateLocalFile(ctx, r.Name, p, "sha256:metlocal"); err != nil {
			t.Fatal(err)
		}
	}
	dbRows, err := testSrv.db.GetRemoteStorage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows := storageMetrics(dbRows)
	for _, row := range rows {
		if row.Remote == r.Name {
			if row.Objects != 2 || row.Bytes != 40 {
				t.Errorf("row = %+v, want 2 objects / 40 bytes (one distinct blob)", row)
			}
			return
		}
	}
	t.Errorf("local repo %s missing from %+v", r.Name, rows)
}

func TestRefreshMetricsForgetsDeletedGitHubApps(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err := testSrv.db.CreateGitHubApp(ctx, &models.GitHubApp{Name: "met-app-kept", AppID: 1, InstallationID: 1, PrivateKey: keyPEM}); err != nil {
		t.Fatal(err)
	}
	metrics.GitHubRateLimitRemaining.WithLabelValues("app/met-app-kept").Set(10)
	metrics.GitHubRateLimitRemaining.WithLabelValues("app/met-app-gone").Set(10)
	metrics.GitHubTokenMints.WithLabelValues("app/met-app-gone", "success").Inc()
	metrics.GitHubRateLimitRemaining.WithLabelValues("anonymous").Set(10)

	if err := testSrv.refreshMetrics(ctx); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, name := range metrics.KnownGitHubApps() {
		known[name] = true
	}
	if known["met-app-gone"] {
		t.Error("series of a deleted app survived refresh")
	}
	if !known["met-app-kept"] {
		t.Error("series of a stored app were dropped")
	}
	if testutil.CollectAndCount(metrics.GitHubRateLimitRemaining, "artifactapi_github_rate_limit_remaining") == 0 {
		t.Error("non-app credential series were dropped")
	}
}
