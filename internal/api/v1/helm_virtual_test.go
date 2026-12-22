package v1

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/virtual"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

type memIndexBlobs struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (b *memIndexBlobs) Put(_ context.Context, data []byte, _ string) (string, error) {
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data[h] = bytes.Clone(data)
	return h, nil
}

func (b *memIndexBlobs) Open(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.data[hash]
	if !ok {
		return nil, 0, errors.New("missing")
	}
	return io.NopCloser(bytes.NewReader(d)), int64(len(d)), nil
}

// TestHelmVirtualIndexFromSharedStore serves a helm virtual's index.yaml from
// the background-built shared index, against the real SQL, and picks up a
// local upload once the builder refreshes.
func TestHelmVirtualIndexFromSharedStore(t *testing.T) {
	h, _ := npmTestServer(t)
	h.virtualEngine = virtual.NewEngine(h.db, nil)
	hi := h.virtualEngine.EnableHelmIndex(h.db, &memIndexBlobs{data: map[string][]byte{}}, "test")
	ctx := context.Background()

	member := npmRepo(t, h, models.PackageHelm)
	addChart := func(version string) {
		t.Helper()
		meta := &provider.HelmMetadata{RepoName: member, FilePath: "hello-" + version + ".tgz", ContentHash: "sha256:" + version, Name: "hello", Version: version, ChartYAML: "name: hello\nversion: " + version + "\n"}
		if err := h.db.InsertHelmMetadata(ctx, meta); err != nil {
			t.Fatal(err)
		}
	}
	addChart("1.0.0")
	virt := models.Virtual{Name: "v" + member, PackageType: models.PackageHelm, Members: []string{member}}
	if err := h.db.CreateVirtual(ctx, &virt); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hi.Run(runCtx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	get := serve(t, h.Routes(), http.MethodGet, "/virtual/"+virt.Name+"/index.yaml", "", http.StatusOK)
	if ct := get.Header().Get("Content-Type"); ct != "text/yaml" {
		t.Errorf("content-type = %q", ct)
	}
	if want := "http://example.com/api/v1/local/" + member + "/hello-1.0.0.tgz"; !strings.Contains(get.Body.String(), want) {
		t.Fatalf("index missing %s:\n%s", want, get.Body)
	}

	addChart("1.1.0")
	hi.Refresh(ctx, virt)
	get = serve(t, h.Routes(), http.MethodGet, "/virtual/"+virt.Name+"/index.yaml", "", http.StatusOK)
	if !strings.Contains(get.Body.String(), "/hello-1.1.0.tgz") {
		t.Fatalf("index missing uploaded chart after refresh:\n%s", get.Body)
	}
}
