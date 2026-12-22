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

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/helm"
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
	holds    int
}

type fakeHelmRow struct {
	fp, hash, owner string
	attemptFP       string
	missing         []string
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
	return nil, pgx.ErrNoRows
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
	return &database.VirtualHelmIndex{Hash: r.hash, Fingerprint: r.fp, Missing: r.missing, BuiltAt: r.builtAt, BuildFailures: r.failures}, nil
}

func (s *fakeHelmStore) ClaimVirtualHelmIndexBuild(_ context.Context, name, fp, owner string, _, maxAge time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil {
		r = &fakeHelmRow{}
		s.row[name] = r
	} else if r.owner != "" || (time.Now().Before(r.retryAt) && (fp == r.fp || fp == r.attemptFP)) || (r.fp == fp && r.hash != "" && time.Since(r.builtAt) < maxAge) {
		return false, nil
	}
	r.owner = owner
	s.claims++
	return true, nil
}

func (s *fakeHelmStore) PublishVirtualHelmIndex(_ context.Context, name, owner, fp, hash string, missing []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil || r.owner != owner {
		return false, nil
	}
	r.fp, r.hash, r.owner, r.builtAt, r.retryAt, r.failures, r.attemptFP, r.missing = fp, hash, "", time.Now(), time.Time{}, 0, "", missing
	return true, nil
}

func (s *fakeHelmStore) ReleaseVirtualHelmIndexBuild(_ context.Context, name, owner, fp string, backoff, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.owner == owner {
		r.owner, r.retryAt, r.attemptFP = "", time.Now().Add(backoff), fp
		r.failures++
		s.releases++
	}
	return nil
}

func (s *fakeHelmStore) HoldVirtualHelmIndexBuild(_ context.Context, name, owner, fp string, retry time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.owner == owner {
		r.owner, r.retryAt, r.attemptFP = "", time.Now().Add(retry), fp
		s.holds++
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

type fakeIndexBlobs struct {
	mu    sync.Mutex
	data  map[string][]byte
	opens atomic.Int32
	fail  atomic.Bool
	hook  func(hash string)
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
	if b.hook != nil {
		b.hook(hash)
	}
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

// A member that drops out holds the recent fuller index without counting a
// failure; with nothing published, the partial index is better than none.
func TestHelmIndexPartialMembers(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Refresh(ctx, f.virt)
	if r := f.store.row["hv"]; r.hash == "" || strings.Join(r.missing, ",") != "rem" {
		t.Fatalf("first build with one member down: hash=%q missing=%v", r.hash, r.missing)
	}

	full := helmTestMembers()
	f.members.Store(&full)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	good := f.store.row["hv"].hash
	if len(f.store.row["hv"].missing) != 0 {
		t.Fatalf("full build recorded missing %v", f.store.row["hv"].missing)
	}

	f.members.Store(&only)
	f.store.localFP["loc"] = "v3"
	f.h.Refresh(ctx, f.virt)
	if got := f.store.row["hv"].hash; got != good {
		t.Fatal("partial build replaced a recent full index")
	}
	if f.store.releases != 0 || f.store.holds != 1 || f.store.row["hv"].failures != 0 {
		t.Fatalf("hold counted as failure: releases=%d holds=%d failures=%d", f.store.releases, f.store.holds, f.store.row["hv"].failures)
	}

	none := []MemberIndex{}
	f.members.Store(&none)
	f.store.localFP["loc"] = "v4"
	f.h.Refresh(ctx, f.virt)
	if got := f.store.row["hv"].hash; got != good || f.store.releases != 1 {
		t.Fatalf("build with no members: replaced=%v releases=%d", got != good, f.store.releases)
	}
}

// A member that stays down is published without once the hold ends, and then
// later changes publish at once instead of being held again.
func TestHelmIndexPersistentlyMissingMember(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	if f.store.holds != 1 {
		t.Fatalf("holds = %d, want 1", f.store.holds)
	}

	f.store.mu.Lock()
	f.store.row["hv"].builtAt = time.Now().Add(-helmIndexPartialHold)
	f.store.row["hv"].retryAt = time.Time{}
	f.store.mu.Unlock()
	f.h.Refresh(ctx, f.virt)
	if r := f.store.row["hv"]; strings.Join(r.missing, ",") != "rem" || time.Since(r.builtAt) > time.Minute {
		t.Fatalf("aged hold not published: missing=%v builtAt=%v", r.missing, r.builtAt)
	}

	m := []MemberIndex{{RemoteName: "loc", RepoType: models.RepoTypeLocal, Body: []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.3.0"))}}
	f.members.Store(&m)
	f.store.localFP["loc"] = "v3"
	f.h.Refresh(ctx, f.virt)
	body, err := f.h.Serve(ctx, "hv", "https://aa.example")
	if err != nil || !bytes.Contains(body, []byte("internal-0.3.0.tgz")) {
		t.Fatalf("upload with an already-missing member not published: err=%v", err)
	}
	if f.store.holds != 1 || f.store.releases != 0 {
		t.Fatalf("holds=%d releases=%d, want 1 and 0", f.store.holds, f.store.releases)
	}
}

// A fingerprint change gets past the backoff and hold of an earlier attempt.
func TestHelmIndexFingerprintChangeWhileMemberMissing(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	f.h.Refresh(ctx, f.virt)
	if f.store.claims != 2 {
		t.Fatalf("held attempt retried before its delay: claims = %d", f.store.claims)
	}

	full := helmTestMembers()
	full[1].Body = []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.2.0"))
	f.members.Store(&full)
	f.store.localFP["loc"] = "v3"
	f.h.Refresh(ctx, f.virt)
	body, err := f.h.Serve(ctx, "hv", "https://aa.example")
	if err != nil || !bytes.Contains(body, []byte("internal-0.2.0.tgz")) || !bytes.Contains(body, []byte("nginx-1.0.0.tgz")) {
		t.Fatalf("change after a hold not published: err=%v", err)
	}

	none := []MemberIndex{}
	f.members.Store(&none)
	f.store.localFP["loc"] = "v4"
	f.h.Refresh(ctx, f.virt)
	if f.store.releases != 1 {
		t.Fatalf("releases = %d, want 1", f.store.releases)
	}
	f.h.Refresh(ctx, f.virt)
	if f.store.claims != 4 {
		t.Fatalf("failed fingerprint retried inside its backoff: claims = %d", f.store.claims)
	}
	f.members.Store(&full)
	f.store.localFP["loc"] = "v5"
	f.h.Refresh(ctx, f.virt)
	if f.store.claims != 5 || f.store.row["hv"].fp == "" || f.store.row["hv"].failures != 0 {
		t.Fatalf("upload waited out another fingerprint's backoff: claims=%d row=%+v", f.store.claims, f.store.row["hv"])
	}
}

// A member whose remote was deleted is skipped, not held for.
func TestHelmIndexDeletedMemberSkipped(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	f.store.mu.Lock()
	delete(f.store.remotes, "rem")
	f.store.mu.Unlock()
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	first := f.store.row["hv"].hash
	f.h.Refresh(ctx, f.virt)
	if r := f.store.row["hv"]; r.hash == first || len(r.missing) != 0 || f.store.holds != 0 {
		t.Fatalf("deleted member held the index: changed=%v missing=%v holds=%d", r.hash != first, r.missing, f.store.holds)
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

type fakeHelmDeleter struct{}

func (fakeHelmDeleter) DeleteRPMMetadata(context.Context, string, string) error  { return nil }
func (fakeHelmDeleter) DeleteDebMetadata(context.Context, string, string) error  { return nil }
func (fakeHelmDeleter) DeleteHelmMetadata(context.Context, string, string) error { return nil }

func runHelmIndex(t *testing.T, h *HelmIndex) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A chart change in a local member reaches the index through the helm
// provider's hook, without waiting for a sweep.
func TestHelmIndexChartChangeServedWithoutSweep(t *testing.T) {
	f := newHelmFixture()
	f.h.every = time.Hour
	f.h.coldWait = 5 * time.Second
	runHelmIndex(t, f.h)
	if _, err := f.h.Serve(context.Background(), "hv", "https://aa.example"); err != nil {
		t.Fatal(err)
	}

	f.store.mu.Lock()
	f.store.localFP["loc"] = "deleted"
	f.store.mu.Unlock()
	m := helmTestMembers()
	m[1].Body = []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.2.0"))
	f.members.Store(&m)
	p, err := provider.Get(models.PackageHelm)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.(*helm.Provider).AfterDelete(context.Background(), "loc", "internal-0.1.0.tgz", fakeHelmDeleter{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "chart change in the served index", func() bool {
		body, err := f.h.Serve(context.Background(), "hv", "https://aa.example")
		return err == nil && bytes.Contains(body, []byte("internal-0.2.0.tgz"))
	})
}

// A member edit is built on Wake rather than at the next sweep.
func TestHelmIndexWakeRebuildsEditedVirtual(t *testing.T) {
	f := newHelmFixture()
	f.h.every = time.Hour
	f.h.coldWait = 5 * time.Second
	runHelmIndex(t, f.h)
	if _, err := f.h.Serve(context.Background(), "hv", "https://aa.example"); err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	f.store.virtuals[0].Members = []string{"loc"}
	f.store.mu.Unlock()
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Wake("hv")
	waitFor(t, "member edit in the served index", func() bool {
		body, err := f.h.Serve(context.Background(), "hv", "https://aa.example")
		return err == nil && !bytes.Contains(body, []byte("nginx"))
	})
}

// Slow builds filling the sweep workers neither stop the builder handling
// wakes nor hold a cold virtual's first build.
func TestHelmIndexSlowVirtualsDoNotBlockColdServe(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	slow := models.Virtual{PackageType: models.PackageHelm, Members: []string{"rem"}}
	store := &fakeHelmStore{remotes: map[string]*models.Remote{}, localFP: map[string]string{}, row: map[string]*fakeHelmRow{}}
	for i := range helmIndexSweepWorkers + 2 {
		slow.Name = "slow" + string(rune('a'+i))
		store.virtuals = append(store.virtuals, slow)
	}
	store.remotes["rem"] = &models.Remote{Name: "rem", RepoType: models.RepoTypeRemote, PackageType: models.PackageHelm, BaseURL: "https://charts-a.example.com"}
	store.remotes["loc"] = &models.Remote{Name: "loc", RepoType: models.RepoTypeLocal, PackageType: models.PackageHelm}
	h := newHelmIndex(store, &fakeIndexBlobs{}, "me", func(ctx context.Context, virt models.Virtual) ([]MemberIndex, error) {
		if strings.HasPrefix(virt.Name, "slow") {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, errors.New("slow upstream")
		}
		return helmTestMembers(), nil
	})
	h.every, h.coldWait, h.pollEvery = time.Hour, 5*time.Second, 10*time.Millisecond
	runHelmIndex(t, h)
	waitFor(t, "sweep workers busy", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.busy[0] == helmIndexSweepWorkers
	})

	store.mu.Lock()
	store.virtuals = append(store.virtuals, models.Virtual{Name: "hv", PackageType: models.PackageHelm, Members: []string{"rem", "loc"}})
	store.mu.Unlock()
	start := time.Now()
	if _, err := h.Serve(context.Background(), "hv", "https://aa.example"); err != nil {
		t.Fatalf("cold serve behind slow builds: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("cold serve waited %v", d)
	}
}

// A slow read of an older index never replaces a newer one loaded meanwhile.
func TestHelmIndexLoadKeepsNewerIndex(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	old, _ := f.blobs.Put(ctx, []byte("old"), "text/yaml")
	newer, _ := f.blobs.Put(ctx, []byte("new"), "text/yaml")
	opened, finish := make(chan struct{}), make(chan struct{})
	f.blobs.hook = func(hash string) {
		if hash == old {
			close(opened)
			<-finish
		}
	}
	done := make(chan error)
	go func() {
		_, err := f.h.load(ctx, "hv", old)
		done <- err
	}()
	<-opened
	if _, err := f.h.load(ctx, "hv", newer); err != nil {
		t.Fatal(err)
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := f.h.cached("hv").hash; got != newer {
		t.Fatalf("cached index = %q, want the newer %q", got, newer)
	}
}

// Rendering rewrites only the chart url prefix the merger wrote, never the
// placeholder host appearing elsewhere in upstream text.
func TestHelmIndexRenderOnlyRewritesChartPrefix(t *testing.T) {
	f := newHelmFixture()
	raw := []byte("description: see " + helmIndexBase + "/docs\nurls:\n- " + helmIndexURLPrefix + "remote/rem/a-1.tgz\n")
	got := string(f.h.render(&servedHelmIndex{raw: raw, bases: map[string][]byte{}}, "https://aa.example/"))
	if !strings.Contains(got, "https://aa.example/api/v1/remote/rem/a-1.tgz") {
		t.Fatalf("chart url not rewritten: %s", got)
	}
	if !strings.Contains(got, "see "+helmIndexBase+"/docs") {
		t.Fatalf("upstream text rewritten: %s", got)
	}
}
