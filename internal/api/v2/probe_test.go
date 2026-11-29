package v2

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	_ "github.com/IUCLabs/artifactapi/internal/provider/generic"
	"github.com/IUCLabs/artifactapi/internal/proxy"
	"github.com/IUCLabs/artifactapi/internal/storage"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestProbeLeavesCacheResultsAlone(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	db, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	name := fmt.Sprintf("probe-uncounted-%d", time.Now().UnixNano())
	remote := &models.Remote{Name: name, PackageType: models.PackageGeneric, RepoType: models.RepoTypeRemote, BaseURL: "http://127.0.0.1:1", Blocklist: []string{`\.secret$`}}
	if err := db.CreateRemote(context.Background(), remote); err != nil {
		t.Fatal(err)
	}
	engine := proxy.NewEngine(db, nil, &storage.S3{})
	denied := metrics.CacheResults.WithLabelValues(name, string(models.PackageGeneric), "immutable", "denied")

	h := NewProbeHandler(engine, db).Routes()
	if c := do(t, h, "POST", "/", fmt.Sprintf(`{"remote":%q,"path":"x.secret"}`, name)); c != 200 {
		t.Fatalf("probe = %d, want 200", c)
	}
	if got := testutil.ToFloat64(denied); got != 0 {
		t.Errorf("probe counted %v cache results, want 0", got)
	}

	prov, err := provider.Get(models.PackageGeneric)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = engine.Fetch(context.Background(), *remote, "x.secret", prov)
	if got := testutil.ToFloat64(denied); got != 1 {
		t.Errorf("client fetch counted %v, want 1", got)
	}
}
