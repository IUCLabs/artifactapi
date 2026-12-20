package rpm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// sharedStore is an in-memory SyncStore plus RepodataIndex whose claim mirrors
// the SQL: due when the stored fingerprint differs from rpm_metadata's and no
// live lease is held.
type sharedStore struct {
	*fakeSyncStore

	imu        sync.Mutex
	seq        int64
	lists      int
	fps        int
	published  *provider.RPMRepodataIndex
	leaseOwner string
	leaseExp   time.Time
	builds     int
	readErr    error
	listGate   chan struct{}
}

func newSharedStore() *sharedStore {
	return &sharedStore{fakeSyncStore: newFakeSyncStore()}
}

func (s *sharedStore) InsertRPMMetadata(ctx context.Context, m *provider.RPMMetadata) error {
	s.fakeStore.mu.Lock()
	_, exists := s.rows[m.FilePath]
	s.fakeStore.mu.Unlock()
	if err := s.fakeStore.InsertRPMMetadata(ctx, m); err != nil || exists {
		return err
	}
	s.imu.Lock()
	s.seq++
	s.imu.Unlock()
	return nil
}

func (s *sharedStore) ListRPMMetadataEntries(ctx context.Context, name string) ([]provider.RPMMetadata, error) {
	s.imu.Lock()
	s.lists++
	gate := s.listGate
	s.imu.Unlock()
	if gate != nil {
		<-gate
	}
	return s.fakeStore.ListRPMMetadataEntries(ctx, name)
}

func (s *sharedStore) fingerprintLocked() (int64, int64) {
	s.fakeStore.mu.Lock()
	n := int64(len(s.rows))
	s.fakeStore.mu.Unlock()
	return n, s.seq
}

func (s *sharedStore) RPMMetadataFingerprint(_ context.Context, _ string) (int64, int64, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	s.fps++
	c, m := s.fingerprintLocked()
	return c, m, nil
}

func (s *sharedStore) RPMRepodata(_ context.Context, _ string) (*provider.RPMRepodataIndex, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.readErr != nil {
		return nil, s.readErr
	}
	if s.published == nil {
		return nil, nil
	}
	cp := *s.published
	return &cp, nil
}

func (s *sharedStore) ClaimRPMRepodataBuild(_ context.Context, _, owner string, lease time.Duration) (bool, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.leaseOwner != "" && time.Now().Before(s.leaseExp) {
		return false, nil
	}
	c, m := s.fingerprintLocked()
	if s.published == nil && c == 0 {
		return false, nil
	}
	if s.published != nil && s.published.Count == c && s.published.MaxID == m {
		return false, nil
	}
	s.leaseOwner, s.leaseExp = owner, time.Now().Add(lease)
	return true, nil
}

func (s *sharedStore) PublishRPMRepodata(_ context.Context, _, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.leaseOwner != owner {
		return false, nil
	}
	s.published = &idx
	s.leaseOwner = ""
	s.builds++
	return true, nil
}

func (s *sharedStore) ReleaseRPMRepodataBuild(_ context.Context, _, owner string) error {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.leaseOwner == owner {
		s.leaseOwner = ""
	}
	return nil
}

func (s *sharedStore) InvalidateRPMRepodata(_ context.Context, _ string) error {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.published != nil {
		s.published.Count, s.published.MaxID = -1, -1
	}
	return nil
}

func (s *sharedStore) counts() (lists, fps, builds int) {
	s.imu.Lock()
	defer s.imu.Unlock()
	return s.lists, s.fps, s.builds
}

// memBlobs is a content-addressed RepodataBlobs shared by every replica in a test.
type memBlobs struct {
	mu     sync.Mutex
	data   map[string][]byte
	putErr error
}

func newMemBlobs() *memBlobs { return &memBlobs{data: map[string][]byte{}} }

func (b *memBlobs) Put(_ context.Context, data []byte, _ string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.putErr != nil {
		return "", b.putErr
	}
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])
	b.data[h] = append([]byte(nil), data...)
	return h, nil
}

func (b *memBlobs) Open(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.data[hash]
	if !ok {
		return nil, 0, errRepodataBlobMissing
	}
	return io.NopCloser(bytes.NewReader(d)), int64(len(d)), nil
}

func (b *memBlobs) drop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = map[string][]byte{}
}

const sharedRemote = "cached-rpm"

// replica is one pod: its own provider and syncer over the shared store and blobs.
type replica struct {
	p *GitHubProvider
	s *Syncer
}

func newReplica(store *sharedStore, blobs RepodataBlobs) replica {
	p := newGitHubProvider()
	p.coldWait = 0
	s := newSyncer(store, p, SyncConfig{RatePerSec: 1000, Burst: 100, Workers: 1, PollInterval: time.Hour, Repodata: blobs})
	return replica{p: p, s: s}
}

func newSharedFixture(t *testing.T) (*sharedStore, *memBlobs, models.Remote) {
	t.Helper()
	remote := models.Remote{Name: sharedRemote, PackageType: models.PackageGitHubRPM, MutableTTL: 3600, CacheRepodata: true}
	store := newSharedStore()
	// A fresh last sync keeps the scan lease unclaimable; these tests drive rows directly.
	store.lastSynced[remote.Name] = time.Now()
	addPkg(t, store, "alpha")
	return store, newMemBlobs(), remote
}

type rpmInserter interface {
	InsertRPMMetadata(ctx context.Context, m *provider.RPMMetadata) error
}

func addPkg(t *testing.T, store rpmInserter, name string) {
	t.Helper()
	if err := store.InsertRPMMetadata(context.Background(), &provider.RPMMetadata{
		RepoName: sharedRemote, FilePath: name + "-1-1.noarch.rpm", ContentHash: "sha256:" + name,
		Name: name, Version: "1", Release: "1", Arch: "noarch", Group: "Unspecified",
		Files: []provider.RPMFile{{Path: "/usr/bin/" + name}},
	}); err != nil {
		t.Fatal(err)
	}
}

func serveReq(t *testing.T, p *GitHubProvider, remote models.Remote, store provider.RemoteMetadataStore, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	if !p.ServeRemote(rec, httptest.NewRequest(http.MethodGet, "/x", nil), remote, path, "https://proxy.example", store) {
		t.Errorf("%s not handled", path)
	}
	return rec
}

func serve(t *testing.T, p *GitHubProvider, remote models.Remote, store provider.RemoteMetadataStore, path string) []byte {
	t.Helper()
	rec := serveReq(t, p, remote, store, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: code %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

var repodataPaths = []string{
	"repodata/repomd.xml",
	"repodata/x-primary.xml.gz",
	"repodata/x-filelists.xml.gz",
	"repodata/x-other.xml.gz",
}

func serveAll(t *testing.T, p *GitHubProvider, remote models.Remote, store provider.RemoteMetadataStore) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, path := range repodataPaths {
		out[path] = string(serve(t, p, remote, store, path))
	}
	return out
}

func TestSharedRepodataNewReplicaServesWithoutBuilding(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	newReplica(store, blobs).s.refreshRepodata(context.Background(), remote)
	lists, fps, _ := store.counts()

	fresh := newReplica(store, blobs)
	got := serveAll(t, fresh.p, remote, store)

	if l, f, _ := store.counts(); l != lists || f != fps {
		t.Fatalf("serving read rpm_metadata: lists %d->%d fingerprints %d->%d", lists, l, fps, f)
	}
	metas, _ := store.fakeStore.ListRPMMetadataEntries(context.Background(), remote.Name)
	want := buildRepodata(metas)
	for path, body := range map[string][]byte{
		repodataPaths[0]: want.repomd, repodataPaths[1]: want.primary,
		repodataPaths[2]: want.filelists, repodataPaths[3]: want.other,
	} {
		if got[path] != string(body) {
			t.Errorf("%s differs from a direct build", path)
		}
	}
	if !strings.Contains(got[repodataPaths[0]], sha256Hex([]byte(got[repodataPaths[1]]))+"-primary.xml.gz") {
		t.Fatal("served repomd does not reference served primary")
	}
}

func TestSharedRepodataRebuildsOnlyWhenFingerprintMoves(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	ctx := context.Background()

	r.s.refreshRepodata(ctx, remote)
	r.s.refreshRepodata(ctx, remote)
	if _, _, b := store.counts(); b != 1 {
		t.Fatalf("builds with unchanged rows = %d, want 1", b)
	}

	addPkg(t, store, "alpha") // conflicting insert leaves the fingerprint alone
	r.s.refreshRepodata(ctx, remote)
	if _, _, b := store.counts(); b != 1 {
		t.Fatalf("builds after conflicting insert = %d, want 1", b)
	}

	if err := store.DeleteRPMMetadata(ctx, remote.Name, "alpha-1-1.noarch.rpm"); err != nil {
		t.Fatal(err)
	}
	addPkg(t, store, "alpha")
	r.s.refreshRepodata(ctx, remote)
	if _, _, b := store.counts(); b != 2 {
		t.Fatalf("builds after same-count reinsert = %d, want 2", b)
	}

	addPkg(t, store, "beta")
	r.s.refreshRepodata(ctx, remote)
	if !strings.Contains(gunzip(t, serve(t, r.p, remote, store, "repodata/x-primary.xml.gz")), "<name>beta</name>") {
		t.Fatal("rebuilt primary missing new package")
	}
}

func TestSharedRepodataServesStaleUntilBackgroundRebuild(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	before := serve(t, r.p, remote, store, "repodata/repomd.xml")
	<-r.s.jobs
	r.s.mu.Lock()
	delete(r.s.active, remote.Name)
	r.s.mu.Unlock()
	lists, _, _ := store.counts()

	addPkg(t, store, "beta")
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); !bytes.Equal(before, after) {
		t.Fatal("request path rebuilt repodata")
	}
	if l, _, _ := store.counts(); l != lists {
		t.Fatalf("request path read rpm_metadata %d times", l-lists)
	}

	r.s.process(context.Background(), <-r.s.jobs)
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); bytes.Equal(before, after) {
		t.Fatal("queued job did not rebuild changed repodata")
	}
}

func TestSharedRepodataColdStartReturns503AndQueuesBuild(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)

	rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("cold code %d Retry-After %q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if l, _, _ := store.counts(); l != 0 {
		t.Fatalf("cold request read rpm_metadata %d times", l)
	}

	r.s.process(context.Background(), <-r.s.jobs)
	serve(t, r.p, remote, store, "repodata/repomd.xml")
}

func TestSharedRepodataNotBuiltBeforeFirstScan(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	if err := store.DeleteRPMMetadata(context.Background(), remote.Name, "alpha-1-1.noarch.rpm"); err != nil {
		t.Fatal(err)
	}
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	if rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("remote with no rows served %d, want 503 rather than an empty index", rec.Code)
	}
}

func TestSharedRepodataColdWaitPicksUpBuild(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.p.coldWait = 10 * time.Second
	go func() { r.s.process(context.Background(), <-r.s.jobs) }()
	serve(t, r.p, remote, store, "repodata/x-other.xml.gz")
}

func TestSharedRepodataLeaseHeldElsewhereSkipsBuild(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	a, b := newReplica(store, blobs), newReplica(store, blobs)
	gate := make(chan struct{})
	store.listGate = gate
	done := make(chan struct{})
	go func() {
		a.s.refreshRepodata(context.Background(), remote)
		close(done)
	}()
	waitFor(t, func() bool { l, _, _ := store.counts(); return l == 1 })

	b.s.refreshRepodata(context.Background(), remote)
	if l, _, _ := store.counts(); l != 1 {
		t.Fatalf("second replica built while the lease was held: lists=%d", l)
	}
	close(gate)
	<-done
	if _, _, n := store.counts(); n != 1 {
		t.Fatalf("builds = %d, want 1", n)
	}
}

func TestSharedRepodataFailedBuildKeepsPreviousAndFreesLease(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	before := serve(t, r.p, remote, store, "repodata/repomd.xml")

	addPkg(t, store, "beta")
	blobs.putErr = errors.New("s3 down")
	r.s.refreshRepodata(context.Background(), remote)
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); !bytes.Equal(before, after) {
		t.Fatal("failed build replaced the published repodata")
	}

	blobs.putErr = nil
	newReplica(store, blobs).s.refreshRepodata(context.Background(), remote)
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); bytes.Equal(before, after) {
		t.Fatal("failed build kept its lease: another replica could not rebuild")
	}
}

func TestSharedRepodataMissingBlobInvalidatesAndRebuilds(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	blobs.drop()

	rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing blob code %d, want 503", rec.Code)
	}
	if cur, _ := store.RPMRepodata(context.Background(), remote.Name); cur.Count != -1 {
		t.Fatal("missing blob did not invalidate the published fingerprint")
	}

	r.s.process(context.Background(), <-r.s.jobs)
	serveAll(t, r.p, remote, store)
}

func TestSharedRepodataErrors(t *testing.T) {
	secret := errors.New("pq: password authentication failed for user secret")
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"read", secret, http.StatusInternalServerError},
		{"read deadline", context.DeadlineExceeded, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, blobs, remote := newSharedFixture(t)
			r := newReplica(store, blobs)
			store.readErr = tc.err
			rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml")
			if rec.Code != tc.code {
				t.Fatalf("code %d, want %d", rec.Code, tc.code)
			}
			if strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("DB error leaked: %q", rec.Body.String())
			}
		})
	}
}

func TestSharedRepodataUnknownTail404sWithoutDB(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	store.readErr = errors.New("must not be read")
	if rec := serveReq(t, r.p, remote, store, "repodata/bogus.txt"); rec.Code != http.StatusNotFound {
		t.Fatalf("code %d, want 404", rec.Code)
	}
}

func TestRepodataWithoutSharedCacheMatchesAndReadsEveryTime(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	newReplica(store, blobs).s.refreshRepodata(context.Background(), remote)
	cached := serveAll(t, newReplica(store, blobs).p, remote, store)

	for name, setup := range map[string]func(*replica, *models.Remote){
		"cache_repodata off": func(_ *replica, rm *models.Remote) { rm.CacheRepodata = false },
		"no blob store":      func(rp *replica, _ *models.Remote) { rp.p.blobs = nil },
	} {
		t.Run(name, func(t *testing.T) {
			rp := newReplica(store, blobs)
			rm := remote
			setup(&rp, &rm)
			lists, _, _ := store.counts()
			if got := serveAll(t, rp.p, rm, store); !maps.Equal(got, cached) {
				t.Fatal("per-request repodata differs from the shared build")
			}
			if l, _, _ := store.counts(); l-lists != len(repodataPaths) {
				t.Fatalf("per-request reads = %d, want %d", l-lists, len(repodataPaths))
			}
		})
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// fpStore adds a fingerprint and a full-read counter to fakeStore.
type fpStore struct {
	*fakeStore
	lists int
	fpErr error
}

func (s *fpStore) ListRPMMetadataEntries(ctx context.Context, name string) ([]provider.RPMMetadata, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.fakeStore.ListRPMMetadataEntries(ctx, name)
}

func (s *fpStore) RPMMetadataFingerprint(_ context.Context, _ string) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.rows)), 0, s.fpErr
}

func TestCacheEmptyUsesFingerprint(t *testing.T) {
	p := newGitHubProvider()
	store := &fpStore{fakeStore: newFakeStore()}
	if !p.cacheEmpty(context.Background(), store, sharedRemote) {
		t.Fatal("empty store not reported empty")
	}
	addPkg(t, store, "alpha")
	if p.cacheEmpty(context.Background(), store, sharedRemote) {
		t.Fatal("populated store reported empty")
	}
	store.fpErr = errors.New("db down")
	if p.cacheEmpty(context.Background(), store, sharedRemote) {
		t.Fatal("fingerprint error must not report empty")
	}
	if store.lists != 0 {
		t.Fatalf("cacheEmpty did full reads: %d", store.lists)
	}
}
