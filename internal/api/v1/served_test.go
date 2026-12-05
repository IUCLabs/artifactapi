package v1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	_ "github.com/IUCLabs/artifactapi/internal/provider/cargo"
	_ "github.com/IUCLabs/artifactapi/internal/provider/docker"
	"github.com/IUCLabs/artifactapi/internal/virtual"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

var cacheResultValues = []string{"hit", "coalesced", "revalidated", "stale", "miss", "denied", "notfound", "client_error", "circuit_open", "canceled", "error"}

func servedBytes(repo string, pt models.PackageType, mutability, source string) float64 {
	return testutil.ToFloat64(metrics.ServedBytes.WithLabelValues(repo, string(pt), mutability, source))
}

func cacheResults(repo string, pt models.PackageType) float64 {
	var n float64
	for _, m := range []string{"mutable", "immutable"} {
		for _, res := range cacheResultValues {
			n += testutil.ToFloat64(metrics.CacheResults.WithLabelValues(repo, string(pt), m, res))
		}
	}
	return n
}

func sizeCount(t *testing.T, pt models.PackageType, mutability, source string) uint64 {
	t.Helper()
	m := &dto.Metric{}
	if err := metrics.ArtifactSize.WithLabelValues(string(pt), mutability, source).(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func serve(t *testing.T, h http.Handler, method, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w
}

type failingWriter struct{ *httptest.ResponseRecorder }

func (f failingWriter) Write(p []byte) (int, error) { return 0, errors.New("client went away") }

func TestServedWriterObserve(t *testing.T) {
	const repo = "served-writer"
	get := httptest.NewRequest(http.MethodGet, "/", nil)

	ok := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = ok.Write([]byte("hello"))
	ok.observe(get, repo, models.PackageGeneric, "mutable", metrics.SourceLocal, true)

	head := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = head.Write([]byte("ignored"))
	head.observe(httptest.NewRequest(http.MethodHead, "/", nil), repo, models.PackageGeneric, "mutable", metrics.SourceLocal, true)

	redirect := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	http.Redirect(redirect, get, "/elsewhere", http.StatusFound)
	redirect.observe(get, repo, models.PackageGeneric, "mutable", metrics.SourceLocal, true)

	sizes := sizeCount(t, models.PackageGeneric, "mutable", "local")
	index := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = index.Write([]byte("idx"))
	index.observe(get, repo, models.PackageGeneric, "mutable", metrics.SourceLocal, false)
	if got := sizeCount(t, models.PackageGeneric, "mutable", "local") - sizes; got != 0 {
		t.Errorf("index body observed %d artifact sizes, want 0", got)
	}

	if got := servedBytes(repo, models.PackageGeneric, "mutable", "local"); got != 8 {
		t.Errorf("served = %v, want 8 (artifact and index bodies; HEAD and redirect bodies are not counted)", got)
	}

	before := sizeCount(t, models.PackageGeneric, "immutable", "virtual")
	aborted := &servedWriter{ResponseWriter: failingWriter{httptest.NewRecorder()}}
	_, _ = aborted.Write([]byte("partial"))
	aborted.observe(get, repo, models.PackageGeneric, "immutable", metrics.SourceVirtual, true)
	if got := sizeCount(t, models.PackageGeneric, "immutable", "virtual"); got != before {
		t.Errorf("aborted write observed a size (%d -> %d)", before, got)
	}
}

const countingType models.PackageType = "served-counting"

type countingProvider struct {
	provider.Provider
	calls atomic.Int64
}

func (p *countingProvider) Type() models.PackageType { return countingType }

func (p *countingProvider) Classify(string) provider.Mutability {
	p.calls.Add(1)
	return provider.Immutable
}

var counting = &countingProvider{}

func init() { provider.Register(counting) }

func TestServedWriterObservePathClassifiesOnlyCounted(t *testing.T) {
	repo := models.Remote{Name: "served-path", PackageType: countingType, MutablePatterns: []string{`\.json$`}}
	get := httptest.NewRequest(http.MethodGet, "/", nil)
	start := counting.calls.Load()

	head := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = head.Write([]byte("ignored"))
	head.observePath(httptest.NewRequest(http.MethodHead, "/", nil), repo, metrics.SourceLocal, "a.bin")

	missing := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	http.NotFound(missing, get)
	missing.observePath(get, repo, metrics.SourceLocal, "a.bin")

	if got := counting.calls.Load() - start; got != 0 {
		t.Errorf("HEAD and 404 classified %d times, want 0", got)
	}

	ok := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = ok.Write([]byte("bytes"))
	ok.observePath(get, repo, metrics.SourceLocal, "a.bin")
	if got := counting.calls.Load() - start; got == 0 {
		t.Error("200 GET was not classified")
	}
	if got := servedBytes(repo.Name, countingType, "immutable", "local"); got != 5 {
		t.Errorf("immutable served = %v, want 5", got)
	}

	meta := &servedWriter{ResponseWriter: httptest.NewRecorder()}
	_, _ = meta.Write([]byte("{}"))
	meta.observePath(get, repo, metrics.SourceLocal, "a.json")
	if got := servedBytes(repo.Name, countingType, "mutable", "local"); got != 2 {
		t.Errorf("pattern-mutable served = %v, want 2", got)
	}
}

func TestFetchHeadNotServed(t *testing.T) {
	h, _ := npmTestServer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "apiVersion: v1\nentries: {}\n")
	}))
	t.Cleanup(upstream.Close)
	repo := remoteRepo(t, h, models.PackageHelm, upstream.URL, "")

	serve(t, h.Routes(), http.MethodHead, "/remote/"+repo+"/index.yaml", "", http.StatusOK)
	if got := servedBytes(repo, models.PackageHelm, "mutable", "upstream") + servedBytes(repo, models.PackageHelm, "mutable", "cache"); got != 0 {
		t.Errorf("HEAD served %v bytes, want 0", got)
	}
	get := serve(t, h.Routes(), http.MethodGet, "/remote/"+repo+"/index.yaml", "", http.StatusOK)
	got := servedBytes(repo, models.PackageHelm, "mutable", "upstream") + servedBytes(repo, models.PackageHelm, "mutable", "cache")
	if got != float64(get.Body.Len()) {
		t.Errorf("served = %v, want GET body %d", got, get.Body.Len())
	}
	if n := cacheResults(repo, models.PackageHelm); n != 2 {
		t.Errorf("cache results = %v, want 2 (HEAD and GET)", n)
	}
}

func TestLocalDockerServesCounted(t *testing.T) {
	h, _ := npmTestServer(t)
	repo := npmRepo(t, h, models.PackageDocker)
	v2 := h.DockerV2Routes()

	blob := "layer-bytes"
	sum := sha256.Sum256([]byte(blob))
	blobDigest := "sha256:" + hex.EncodeToString(sum[:])
	serve(t, v2, http.MethodPost, "/"+repo+"/app/blobs/uploads/?digest="+blobDigest, blob, http.StatusCreated)
	manifest := `{"schemaVersion":2,"layers":[{"digest":"` + blobDigest + `"}]}`
	put := serve(t, v2, http.MethodPut, "/"+repo+"/app/manifests/latest", manifest, http.StatusCreated)
	manifestDigest := put.Header().Get("Docker-Content-Digest")

	immutableSizes := sizeCount(t, models.PackageDocker, "immutable", "local")
	mutableSizes := sizeCount(t, models.PackageDocker, "mutable", "local")
	serve(t, v2, http.MethodGet, "/"+repo+"/app/blobs/"+blobDigest, "", http.StatusOK)
	serve(t, v2, http.MethodHead, "/"+repo+"/app/blobs/"+blobDigest, "", http.StatusOK)
	serve(t, v2, http.MethodGet, "/"+repo+"/app/manifests/"+manifestDigest, "", http.StatusOK)
	serve(t, v2, http.MethodGet, "/"+repo+"/app/manifests/latest", "", http.StatusOK)
	tags := serve(t, v2, http.MethodGet, "/"+repo+"/app/tags/list", "", http.StatusOK)

	if got := sizeCount(t, models.PackageDocker, "immutable", "local") - immutableSizes; got != 1 {
		t.Errorf("immutable size observations = %d, want 1 (blob only, not the digest manifest)", got)
	}
	if got := sizeCount(t, models.PackageDocker, "mutable", "local") - mutableSizes; got != 0 {
		t.Errorf("mutable size observations = %d, want 0 (tag manifest and tag list are metadata)", got)
	}

	if got, want := servedBytes(repo, models.PackageDocker, "immutable", "local"), float64(len(blob)+len(manifest)); got != want {
		t.Errorf("immutable local = %v, want %v (blob and digest manifest)", got, want)
	}
	if got, want := servedBytes(repo, models.PackageDocker, "mutable", "local"), float64(len(manifest)+tags.Body.Len()); got != want {
		t.Errorf("mutable local = %v, want %v (tag manifest and tag list)", got, want)
	}
	if n := cacheResults(repo, models.PackageDocker); n != 0 {
		t.Errorf("local serves counted %v cache results, want 0", n)
	}

	before := servedBytes(repo, models.PackageDocker, "immutable", "local")
	get := serve(t, h.Routes(), http.MethodGet, "/local/"+repo+"/app/blobs/"+blobDigest, "", http.StatusOK)
	serve(t, h.Routes(), http.MethodHead, "/local/"+repo+"/app/blobs/"+blobDigest, "", http.StatusOK)
	if got := servedBytes(repo, models.PackageDocker, "immutable", "local") - before; got != float64(get.Body.Len()) {
		t.Errorf("local file serve = %v, want %d", got, get.Body.Len())
	}
}

func TestVirtualServesCounted(t *testing.T) {
	h, _ := npmTestServer(t)
	h.virtualEngine = virtual.NewEngine(h.db, nil)
	member := npmRepo(t, h, models.PackagePuppet)
	meta := &provider.PuppetMetadata{RepoName: member, FilePath: "v3/files/myorg-hello-0.1.0.tar.gz", ContentHash: "sha256:00", Slug: "myorg-hello", Version: "0.1.0", MetadataJSON: `{"name":"myorg-hello","version":"0.1.0"}`}
	if err := h.db.InsertPuppetMetadata(context.Background(), meta); err != nil {
		t.Fatal(err)
	}
	virt := "v" + member
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{Name: virt, PackageType: models.PackagePuppet, Members: []string{member}}); err != nil {
		t.Fatal(err)
	}

	sizes := sizeCount(t, models.PackagePuppet, "mutable", "virtual")
	get := serve(t, h.Routes(), http.MethodGet, "/virtual/"+virt+"/v3/modules/myorg-hello", "", http.StatusOK)
	serve(t, h.Routes(), http.MethodHead, "/virtual/"+virt+"/v3/modules/myorg-hello", "", http.StatusOK)
	if got := servedBytes(virt, models.PackagePuppet, "mutable", "virtual"); got != float64(get.Body.Len()) || got == 0 {
		t.Errorf("virtual served = %v, want %d", got, get.Body.Len())
	}
	if got := sizeCount(t, models.PackagePuppet, "mutable", "virtual") - sizes; got != 0 {
		t.Errorf("virtual index observed %d artifact sizes, want 0", got)
	}
}

func TestSynthesizedServesCounted(t *testing.T) {
	h, _ := npmTestServer(t)
	repo := remoteRepo(t, h, models.PackageCargo, "http://127.0.0.1:1", "")

	sizes := sizeCount(t, models.PackageCargo, "mutable", "synthesized")
	get := serve(t, h.Routes(), http.MethodGet, "/remote/"+repo+"/config.json", "", http.StatusOK)
	serve(t, h.Routes(), http.MethodHead, "/remote/"+repo+"/config.json", "", http.StatusOK)
	if got := servedBytes(repo, models.PackageCargo, "mutable", "synthesized"); got != float64(get.Body.Len()) || got == 0 {
		t.Errorf("synthesized served = %v, want %d", got, get.Body.Len())
	}
	if got := sizeCount(t, models.PackageCargo, "mutable", "synthesized") - sizes; got != 0 {
		t.Errorf("synthesized config observed %d artifact sizes, want 0", got)
	}
	if n := cacheResults(repo, models.PackageCargo); n != 0 {
		t.Errorf("synthesized serves counted %v cache results, want 0", n)
	}
}
