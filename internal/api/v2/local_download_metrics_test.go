package v2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	_ "github.com/IUCLabs/artifactapi/internal/provider/pypi"
	"github.com/IUCLabs/artifactapi/internal/storage"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func artifactSizeCount(t *testing.T, pt models.PackageType) uint64 {
	t.Helper()
	m := &dto.Metric{}
	if err := metrics.ArtifactSize.WithLabelValues(string(pt), "immutable", metrics.SourceLocal).(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func localDownloadFixture(t *testing.T) (*database.DB, *storage.S3) {
	t.Helper()
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	ctx := context.Background()
	db, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	conn, termMinio, err := testsupport.StartMinio(ctx)
	if err != nil {
		t.Skip("minio unavailable")
	}
	t.Cleanup(termMinio)
	var store *storage.S3
	for i := 0; i < 20; i++ {
		if store, err = storage.NewS3(conn.Endpoint, conn.AccessKey, conn.SecretKey, "served", false, ""); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	return db, store
}

func storeLocalFile(t *testing.T, db *database.DB, store *storage.S3, repo, body string, paths ...string) {
	t.Helper()
	ctx := context.Background()
	res, err := storage.NewCAS(store).Store(ctx, strings.NewReader(body), "application/zip")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertBlob(ctx, res.ContentHash, res.S3Key, res.SizeBytes, "application/zip"); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if err := db.CreateLocalFile(ctx, repo, p, res.ContentHash); err != nil {
			t.Fatal(err)
		}
	}
}

func localDownloadRouter(db *database.DB, store *storage.S3) chi.Router {
	h := NewLocalHandler(db, store)
	router := chi.NewRouter()
	router.Route("/remotes/{name}/files", func(r chi.Router) {
		r.Get("/*", h.Routes().ServeHTTP)
	})
	return router
}

func TestLocalDownloadObservesServed(t *testing.T) {
	db, store := localDownloadFixture(t)
	ctx := context.Background()

	repo := fmt.Sprintf("served-pypi-%d", time.Now().UnixNano())
	if err := db.CreateRemote(ctx, &models.Remote{Name: repo, PackageType: models.PackagePyPI, RepoType: models.RepoTypeLocal}); err != nil {
		t.Fatal(err)
	}
	const body = "wheel-bytes"
	storeLocalFile(t, db, store, repo, body, "foo-1.0-py3-none-any.whl", "foo-1.0-py3-none-any.whl.metadata")
	router := localDownloadRouter(db, store)
	get := func(path string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/remotes/"+repo+"/files/"+path, nil))
		if w.Code != http.StatusOK || w.Body.String() != body {
			t.Fatalf("GET %s = %d %q", path, w.Code, w.Body)
		}
	}
	served := func() float64 {
		return testutil.ToFloat64(metrics.ServedBytes.WithLabelValues(repo, string(models.PackagePyPI), "immutable", metrics.SourceLocal))
	}

	sizes := artifactSizeCount(t, models.PackagePyPI)
	get("foo-1.0-py3-none-any.whl")
	if got := served(); got != float64(len(body)) {
		t.Errorf("served bytes after wheel = %v, want %d", got, len(body))
	}
	if got := artifactSizeCount(t, models.PackagePyPI) - sizes; got != 1 {
		t.Errorf("artifact size samples after wheel = %d, want 1", got)
	}

	get("foo-1.0-py3-none-any.whl.metadata")
	if got := served(); got != float64(2*len(body)) {
		t.Errorf("served bytes after metadata = %v, want %d", got, 2*len(body))
	}
	if got := artifactSizeCount(t, models.PackagePyPI) - sizes; got != 1 {
		t.Errorf("metadata observed as artifact: %d samples, want 1", got)
	}
}

func TestLocalDownloadServesWithoutRemoteRow(t *testing.T) {
	db, store := localDownloadFixture(t)
	repo := fmt.Sprintf("served-orphan-%d", time.Now().UnixNano())
	const body = "orphan-bytes"
	storeLocalFile(t, db, store, repo, body, "pkg.bin")

	w := httptest.NewRecorder()
	localDownloadRouter(db, store).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/remotes/"+repo+"/files/pkg.bin", nil))
	if w.Code != http.StatusOK || w.Body.String() != body {
		t.Fatalf("GET without remote row = %d %q, want 200 %q", w.Code, w.Body, body)
	}
	if got := testutil.ToFloat64(metrics.ServedBytes.WithLabelValues(repo, "", "immutable", metrics.SourceLocal)); got != float64(len(body)) {
		t.Errorf("served bytes = %v, want %d", got, len(body))
	}
}
