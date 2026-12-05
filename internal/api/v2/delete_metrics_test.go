package v2

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func exposed(name string) bool {
	for _, r := range metrics.KnownRemotes() {
		if r == name {
			return true
		}
	}
	return false
}

func TestDeleteForgetsMetricSeries(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	db, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	ctx := context.Background()
	suffix := time.Now().UnixNano()

	remote := &models.Remote{Name: fmt.Sprintf("met-del-remote-%d", suffix), PackageType: models.PackageGeneric, RepoType: models.RepoTypeRemote, BaseURL: "http://127.0.0.1:1"}
	if err := db.CreateRemote(ctx, remote); err != nil {
		t.Fatal(err)
	}
	virt := &models.Virtual{Name: fmt.Sprintf("met-del-virtual-%d", suffix), PackageType: models.PackageGeneric, Members: []string{remote.Name}}
	if err := db.CreateVirtual(ctx, virt); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{remote.Name, virt.Name} {
		metrics.ServedBytes.WithLabelValues(name, "generic", "immutable", "cache").Add(1)
	}

	if c := do(t, NewVirtualsHandler(db).Routes(), "DELETE", "/"+virt.Name, ""); c != 204 {
		t.Fatalf("delete virtual = %d, want 204", c)
	}
	if exposed(virt.Name) {
		t.Error("virtual series survived delete")
	}
	if !exposed(remote.Name) {
		t.Error("deleting the virtual dropped its member's series")
	}

	if c := do(t, NewRemotesHandler(db, nil, nil).Routes(), "DELETE", "/"+remote.Name, ""); c != 204 {
		t.Fatalf("delete remote = %d, want 204", c)
	}
	if exposed(remote.Name) {
		t.Error("remote series survived delete")
	}
}
