package virtual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// fakeHelmStore mirrors the virtual_helm_index SQL in memory.
type fakeHelmStore struct {
	mu       sync.Mutex
	virtuals []models.Virtual
	remotes  map[string]*models.Remote
	localFP  map[string]string
	row      map[string]*fakeHelmRow
	claims   int
	releases int
}

type fakeHelmRow struct {
	fp, hash, owner string
	builtAt         time.Time
	retryAt         time.Time
	failures        int
}

func newFakeHelmStore(virt models.Virtual, remotes ...*models.Remote) *fakeHelmStore {
	s := &fakeHelmStore{virtuals: []models.Virtual{virt}, remotes: map[string]*models.Remote{}, localFP: map[string]string{}, row: map[string]*fakeHelmRow{}}
	for _, r := range remotes {
		s.remotes[r.Name] = r
	}
	return s
}

func (s *fakeHelmStore) ListVirtuals(context.Context) ([]models.Virtual, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]models.Virtual(nil), s.virtuals...), nil
}

func (s *fakeHelmStore) GetRemote(_ context.Context, name string) (*models.Remote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.remotes[name]; ok {
		return r, nil
	}
	return nil, errors.New("no rows")
}

func (s *fakeHelmStore) HelmMetadataFingerprint(_ context.Context, repo string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localFP[repo], nil
}

func (s *fakeHelmStore) VirtualHelmIndex(_ context.Context, name string) (*database.VirtualHelmIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil {
		return nil, nil
	}
	return &database.VirtualHelmIndex{Hash: r.hash, Fingerprint: r.fp, BuiltAt: r.builtAt, BuildFailures: r.failures}, nil
}

func (s *fakeHelmStore) ClaimVirtualHelmIndexBuild(_ context.Context, name, fp, owner string, _, maxAge time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil {
		r = &fakeHelmRow{}
		s.row[name] = r
	} else if r.owner != "" || time.Now().Before(r.retryAt) || (r.fp == fp && r.hash != "" && time.Since(r.builtAt) < maxAge) {
		return false, nil
	}
	r.owner = owner
	s.claims++
	return true, nil
}

func (s *fakeHelmStore) PublishVirtualHelmIndex(_ context.Context, name, owner, fp, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil || r.owner != owner {
		return false, nil
	}
	r.fp, r.hash, r.owner, r.builtAt, r.retryAt, r.failures = fp, hash, "", time.Now(), time.Time{}, 0
	return true, nil
}

func (s *fakeHelmStore) ReleaseVirtualHelmIndexBuild(_ context.Context, name, owner string, backoff, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.owner == owner {
		r.owner, r.retryAt = "", time.Now().Add(backoff)
		r.failures++
		s.releases++
	}
	return nil
}

func (s *fakeHelmStore) AbandonVirtualHelmIndexBuild(_ context.Context, name, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.owner == owner {
		r.owner = ""
	}
	return nil
}

func (s *fakeHelmStore) InvalidateVirtualHelmIndex(_ context.Context, name, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.hash == hash {
		r.fp = ""
		return true, nil
	}
	return false, nil
}

func (s *fakeHelmStore) clearBackoff(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.row[name].retryAt = time.Time{}
}

type fakeIndexBlobs struct {
	mu    sync.Mutex
	data  map[string][]byte
	opens atomic.Int32
	fail  atomic.Bool
}

func (b *fakeIndexBlobs) Put(_ context.Context, data []byte, _ string) (string, error) {
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data == nil {
		b.data = map[string][]byte{}
	}
	b.data[h] = bytes.Clone(data)
	return h, nil
}

func (b *fakeIndexBlobs) Open(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	b.opens.Add(1)
	if b.fail.Load() {
		return nil, 0, errors.New("blob missing")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.data[hash]
	if !ok {
		return nil, 0, errors.New("blob missing")
	}
	return io.NopCloser(bytes.NewReader(d)), int64(len(d)), nil
}

const (
	remoteIndex = `apiVersion: v1
entries:
  nginx:
    - name: nginx
      version: "1.0.0"
      digest: abc
      urls:
        - https://charts-a.example.com/charts/nginx-1.0.0.tgz
        - https://mirror.example.org/nginx-1.0.0.tgz
`
	localIndex = `apiVersion: v1
entries:
  internal:
    - name: internal
      version: "0.1.0"
      urls:
        - internal-0.1.0.tgz
`
)

func helmTestMembers() []MemberIndex {
	long := strings.Repeat("x", 300)
	return []MemberIndex{
		{RemoteName: "rem", RepoType: models.RepoTypeRemote, BaseURL: "https://charts-a.example.com", Body: []byte(remoteIndex + `  long:
    - name: long
      version: "1.0.0"
      description: "` + long + `"
      urls:
        - https://charts-a.example.com/charts/` + long + `-1.0.0.tgz
`)},
		{RemoteName: "loc", RepoType: models.RepoTypeLocal, Body: []byte(localIndex)},
	}
}

type helmFixture struct {
	h       *HelmIndex
	store   *fakeHelmStore
	blobs   *fakeIndexBlobs
	builds  atomic.Int32
	members atomic.Pointer[[]MemberIndex]
	virt    models.Virtual
}

func newHelmFixture() *helmFixture {
	f := &helmFixture{virt: models.Virtual{Name: "hv", PackageType: models.PackageHelm, Members: []string{"rem", "loc"}}}
	f.store = newFakeHelmStore(f.virt,
		&models.Remote{Name: "rem", RepoType: models.RepoTypeRemote, PackageType: models.PackageHelm, BaseURL: "https://charts-a.example.com"},
		&models.Remote{Name: "loc", RepoType: models.RepoTypeLocal, PackageType: models.PackageHelm})
	f.blobs = &fakeIndexBlobs{}
	m := helmTestMembers()
	f.members.Store(&m)
	f.h = newHelmIndex(f.store, f.blobs, "me", func(context.Context, models.Virtual) ([]MemberIndex, error) {
		f.builds.Add(1)
		return *f.members.Load(), nil
	})
	f.h.coldWait, f.h.pollEvery = 300*time.Millisecond, 10*time.Millisecond
	return f
}

// The stored index, rendered for a host, is byte-for-byte the index a
// per-request merge for that host produced.
func TestHelmIndexRenderMatchesDirectMerge(t *testing.T) {
	f := newHelmFixture()
	f.h.Refresh(context.Background(), f.virt)
	for _, base := range []string{"https://aa.example", "http://aa.example:8443", "http://[::1]:8080", "https://aa.example/"} {
		got, err := f.h.Serve(context.Background(), "hv", base)
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		want, err := (&HelmMerger{}).MergeIndexes(helmTestMembers(), base)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: rendered index differs from direct merge\n got: %s\nwant: %s", base, got, want)
		}
		if bytes.Contains(got, []byte(helmIndexBase)) {
			t.Errorf("%s: placeholder base leaked", base)
		}
	}
	if !bytes.Contains(f.blobs.data[f.store.row["hv"].hash], []byte("https://mirror.example.org/nginx-1.0.0.tgz")) {
		t.Error("foreign-host url was rewritten")
	}
}

// Serving never merges: many concurrent requests read the stored bytes, and
// the blob is read once per replica.
func TestHelmIndexServeNeverBuilds(t *testing.T) {
	f := newHelmFixture()
	f.h.Refresh(context.Background(), f.virt)
	if f.builds.Load() != 1 {
		t.Fatalf("builds = %d, want 1", f.builds.Load())
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.h.Serve(context.Background(), "hv", "https://aa.example"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f.builds.Load() != 1 {
		t.Errorf("serving merged: builds = %d", f.builds.Load())
	}
	if n := f.blobs.opens.Load(); n != 1 {
		t.Errorf("blob opened %d times, want 1", n)
	}
}

func TestHelmIndexRefreshRebuildsOnlyWhenStale(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	f.h.Refresh(ctx, f.virt)
	if f.builds.Load() != 1 {
		t.Fatalf("unchanged virtual rebuilt: builds = %d", f.builds.Load())
	}
	first := f.store.row["hv"].hash

	f.store.localFP["loc"] = "uploaded"
	m := helmTestMembers()
	m[1].Body = []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.2.0"))
	f.members.Store(&m)
	f.h.Refresh(ctx, f.virt)
	if f.builds.Load() != 2 {
		t.Fatalf("local upload not rebuilt: builds = %d", f.builds.Load())
	}
	body, err := f.h.Serve(ctx, "hv", "https://aa.example")
	if err != nil || !bytes.Contains(body, []byte("internal-0.2.0.tgz")) {
		t.Fatalf("served index missing new chart: err=%v", err)
	}
	if f.store.row["hv"].hash == first {
		t.Fatal("hash unchanged after rebuild")
	}

	f.h.maxAge = 0
	f.h.Refresh(ctx, f.virt)
	if f.builds.Load() != 3 {
		t.Fatalf("aged index not rebuilt: builds = %d", f.builds.Load())
	}

	f.h.maxAge = time.Hour
	f.virt.Members = []string{"loc", "rem"}
	f.h.Refresh(ctx, f.virt)
	if f.builds.Load() != 4 {
		t.Fatalf("member reorder not rebuilt: builds = %d", f.builds.Load())
	}
}

// A member that drops out keeps the recent full index serving rather than
// publishing one missing its charts; with nothing published, the partial
// index is better than none.
func TestHelmIndexPartialMembers(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Refresh(ctx, f.virt)
	if f.store.row["hv"].hash == "" {
		t.Fatal("first build with one member down published nothing")
	}

	full := helmTestMembers()
	f.members.Store(&full)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	good := f.store.row["hv"].hash

	f.members.Store(&only)
	f.store.localFP["loc"] = "v3"
	f.h.Refresh(ctx, f.virt)
	if got := f.store.row["hv"].hash; got != good {
		t.Fatal("partial build replaced a recent full index")
	}
	if f.store.releases != 1 {
		t.Fatalf("releases = %d, want 1 (failed build backs off)", f.store.releases)
	}

	none := []MemberIndex{}
	f.members.Store(&none)
	f.store.clearBackoff("hv")
	f.h.Refresh(ctx, f.virt)
	if got := f.store.row["hv"].hash; got != good {
		t.Fatal("build with no members replaced the index")
	}
}

func TestHelmIndexColdServe(t *testing.T) {
	f := newHelmFixture()
	if _, err := f.h.Serve(context.Background(), "hv", "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("cold serve without a builder: err = %v, want ErrIndexPending", err)
	}
	if f.builds.Load() != 0 {
		t.Fatal("cold serve built on the request path")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.h.every = time.Hour
	f.h.coldWait = 5 * time.Second
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.h.Run(ctx)
	}()
	body, err := f.h.Serve(context.Background(), "hv", "https://aa.example")
	if err != nil || !bytes.Contains(body, []byte("https://aa.example/api/v1/local/loc/internal-0.1.0.tgz")) {
		t.Fatalf("cold serve with a builder: err=%v body=%s", err, body)
	}
	cancel()
	<-done
}

// A virtual whose first build failed answers an error at once instead of
// holding every request for the cold wait.
func TestHelmIndexColdServeAfterFailedBuild(t *testing.T) {
	f := newHelmFixture()
	none := []MemberIndex{}
	f.members.Store(&none)
	f.h.Refresh(context.Background(), f.virt)
	f.h.coldWait = time.Minute
	start := time.Now()
	_, err := f.h.Serve(context.Background(), "hv", "https://aa.example")
	if err == nil || errors.Is(err, ErrIndexPending) {
		t.Fatalf("err = %v, want a build failure", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("failed virtual held the request %v", time.Since(start))
	}
}

func TestHelmIndexServeBlobFailure(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	first, err := f.h.Serve(ctx, "hv", "https://aa.example")
	if err != nil {
		t.Fatal(err)
	}

	f.blobs.fail.Store(true)
	f.store.localFP["loc"] = "v2"
	m := helmTestMembers()
	m[1].Body = []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.2.0"))
	f.members.Store(&m)
	f.h.Refresh(ctx, f.virt)
	got, err := f.h.Serve(ctx, "hv", "https://aa.example")
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("unreadable new index did not fall back to the cached one: err=%v", err)
	}
	if fp := f.store.row["hv"].fp; fp != "" {
		t.Fatalf("unreadable current index not invalidated: fp=%q", fp)
	}

	cold := newHelmFixture()
	cold.h.Refresh(ctx, cold.virt)
	cold.blobs.fail.Store(true)
	if _, err := cold.h.Serve(ctx, "hv", "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("unreadable index with nothing cached: err = %v, want ErrIndexPending", err)
	}
}

func TestHelmIndexRenderBoundsHosts(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	for i := range maxHelmIndexBases + 3 {
		if _, err := f.h.Serve(ctx, "hv", "https://h"+string(rune('a'+i))+".example"); err != nil {
			t.Fatal(err)
		}
	}
	if s := f.h.cached("hv"); len(s.bases) != maxHelmIndexBases || len(s.order) != maxHelmIndexBases {
		t.Fatalf("kept %d renderings, want %d", len(s.bases), maxHelmIndexBases)
	}
}

func TestEngineFetchServesSharedHelmIndex(t *testing.T) {
	f := newHelmFixture()
	f.h.Refresh(context.Background(), f.virt)
	e := &Engine{helmIndex: f.h}
	body, ct, err := e.Fetch(context.Background(), f.virt, "index.yaml", "https://aa.example")
	if err != nil || ct != "text/yaml" || !bytes.Contains(body, []byte("https://aa.example/api/v1/remote/rem/charts/nginx-1.0.0.tgz")) {
		t.Fatalf("Fetch: ct=%q err=%v body=%s", ct, err, body)
	}
	if f.builds.Load() != 1 {
		t.Fatalf("Fetch merged on the request path: builds = %d", f.builds.Load())
	}
	for _, p := range []string{"index.yaml", "./index.yaml", "/index.yaml"} {
		if !isHelmIndexPath(p) {
			t.Errorf("isHelmIndexPath(%q) = false", p)
		}
	}
	for _, p := range []string{"charts/index.yaml", "index.yml", "nginx-1.0.0.tgz"} {
		if isHelmIndexPath(p) {
			t.Errorf("isHelmIndexPath(%q) = true", p)
		}
	}
}
