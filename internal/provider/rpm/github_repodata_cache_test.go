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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// sharedStore is an in-memory SyncStore plus RepodataIndex whose claim mirrors
// the SQL: due when the stored fingerprint differs from rpm_metadata's, no live
// lease is held and any failure backoff has passed.
type sharedStore struct {
	*fakeSyncStore

	imu          sync.Mutex
	seq          int64
	lists        int
	fps          int
	published    *provider.RPMRepodataIndex
	leaseOwner   string
	leaseExp     time.Time
	buildFails   int
	buildRetryAt time.Time
	builds       int
	readErr      error
	listGate     chan struct{}
	events       []string
	releases     []releaseArgs
	abandons     int
}

type releaseArgs struct{ backoff, maxBackoff time.Duration }

var _ RepodataIndex = (*sharedStore)(nil)

func (s *sharedStore) event(e string) {
	s.imu.Lock()
	defer s.imu.Unlock()
	s.events = append(s.events, e)
}

func (s *sharedStore) ClaimGitHubSyncLease(ctx context.Context, name, owner string, freshness, lease, interval, phase time.Duration) (bool, string, error) {
	s.event("scan")
	return s.fakeSyncStore.ClaimGitHubSyncLease(ctx, name, owner, freshness, lease, interval, phase)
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

func (s *sharedStore) DeleteRPMMetadata(ctx context.Context, repo, path string) error {
	s.fakeStore.mu.Lock()
	_, exists := s.rows[path]
	s.fakeStore.mu.Unlock()
	if err := s.fakeStore.DeleteRPMMetadata(ctx, repo, path); err != nil || !exists {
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
	if s.leaseOwner != "" && time.Now().Before(s.leaseExp) || time.Now().Before(s.buildRetryAt) {
		return false, nil
	}
	c, m := s.fingerprintLocked()
	if s.published == nil && c == 0 {
		return false, nil
	}
	if s.published != nil && s.published.Generation == m {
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
	if old := s.published; old != nil {
		idx.PrevPrimary, idx.PrevFilelists, idx.PrevOther = old.PrevPrimary, old.PrevFilelists, old.PrevOther
		if old.Primary != idx.Primary {
			idx.PrevPrimary = old.Primary
		}
		if old.Filelists != idx.Filelists {
			idx.PrevFilelists = old.Filelists
		}
		if old.Other != idx.Other {
			idx.PrevOther = old.Other
		}
	}
	s.published = &idx
	s.leaseOwner = ""
	s.buildFails, s.buildRetryAt = 0, time.Time{}
	s.builds++
	s.events = append(s.events, "publish")
	return true, nil
}

// ReleaseRPMRepodataBuild records its arguments; the backoff arithmetic is the
// SQL's and is tested against Postgres.
func (s *sharedStore) ReleaseRPMRepodataBuild(_ context.Context, _, owner string, backoff, maxBackoff time.Duration) error {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.leaseOwner == owner {
		s.leaseOwner = ""
		s.buildRetryAt = time.Now().Add(time.Hour)
		s.buildFails++
		s.releases = append(s.releases, releaseArgs{backoff, maxBackoff})
	}
	return nil
}

func (s *sharedStore) AbandonRPMRepodataBuild(_ context.Context, _, owner string) error {
	s.imu.Lock()
	defer s.imu.Unlock()
	if s.leaseOwner == owner {
		s.leaseOwner = ""
		s.abandons++
	}
	return nil
}

func (s *sharedStore) InvalidateRPMRepodata(_ context.Context, _, hash string) (bool, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	cur := s.published
	if cur == nil || !slices.Contains([]string{cur.Repomd, cur.Primary, cur.Filelists, cur.Other}, hash) {
		return false, nil
	}
	cur.Generation = -1
	return true, nil
}

func (s *sharedStore) expireBackoff() {
	s.imu.Lock()
	defer s.imu.Unlock()
	s.buildRetryAt = time.Time{}
}

func (s *sharedStore) counts() (lists, fps, builds int) {
	s.imu.Lock()
	defer s.imu.Unlock()
	return s.lists, s.fps, s.builds
}

// memBlobs is a content-addressed RepodataBlobs shared by every replica in a test.
type memBlobs struct {
	mu      sync.Mutex
	data    map[string][]byte
	putErr  error
	openCtx context.Context
	opened  []string
}

func newMemBlobs() *memBlobs { return &memBlobs{data: map[string][]byte{}} }

func (b *memBlobs) Put(ctx context.Context, data []byte, _ string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.putErr != nil {
		return "", b.putErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	h := "sha256:" + hex.EncodeToString(sum[:])
	b.data[h] = append([]byte(nil), data...)
	return h, nil
}

func (b *memBlobs) Open(ctx context.Context, hash string) (io.ReadCloser, int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.openCtx = ctx
	b.opened = append(b.opened, hash)
	d, ok := b.data[hash]
	if !ok {
		return nil, 0, errRepodataBlobMissing
	}
	return io.NopCloser(bytes.NewReader(d)), int64(len(d)), nil
}

func (b *memBlobs) drop(hashes ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(hashes) == 0 {
		b.data = map[string][]byte{}
	}
	for _, h := range hashes {
		delete(b.data, h)
	}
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
	// A pending retry keeps the scan lease unclaimable, even for a prime; these tests drive rows directly.
	store.lastSynced[remote.Name] = time.Now()
	store.retryAt[remote.Name] = time.Now().Add(time.Hour)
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

var hrefRE = regexp.MustCompile(`href="(repodata/[0-9a-f]{64}-(primary|filelists|other)\.xml\.gz)"`)

// repomdHrefs maps each data file kind to the path repomd references.
func repomdHrefs(t *testing.T, repomd []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range hrefRE.FindAllStringSubmatch(string(repomd), -1) {
		out[m[2]] = m[1]
	}
	if len(out) != 3 {
		t.Fatalf("repomd hrefs = %v", out)
	}
	return out
}

// serveAll fetches repomd and every file it references, keyed by kind.
func serveAll(t *testing.T, p *GitHubProvider, remote models.Remote, store provider.RemoteMetadataStore) map[string]string {
	t.Helper()
	repomd := serve(t, p, remote, store, "repodata/repomd.xml")
	out := map[string]string{"repomd": string(repomd)}
	for kind, path := range repomdHrefs(t, repomd) {
		out[kind] = string(serve(t, p, remote, store, path))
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
	for kind, body := range map[string][]byte{
		"repomd": want.repomd, "primary": want.primary, "filelists": want.filelists, "other": want.other,
	} {
		if got[kind] != string(body) {
			t.Errorf("%s differs from a direct build", kind)
		}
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
	if !strings.Contains(gunzip(t, []byte(serveAll(t, r.p, remote, store)["primary"])), "<name>beta</name>") {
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
	serve(t, r.p, remote, store, "repodata/repomd.xml")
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

func TestSharedRepodataFailedBuildKeepsPreviousAndBacksOff(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	ctx := context.Background()
	r.s.refreshRepodata(ctx, remote)
	before := serve(t, r.p, remote, store, "repodata/repomd.xml")

	addPkg(t, store, "beta")
	blobs.putErr = errors.New("s3 down")
	r.s.refreshRepodata(ctx, remote)
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); !bytes.Equal(before, after) {
		t.Fatal("failed build replaced the published repodata")
	}
	want := []releaseArgs{{repodataRetryBase, repodataRetryMax}}
	if !slices.Equal(store.releases, want) {
		t.Fatalf("failed build released with %v, want %v", store.releases, want)
	}

	blobs.putErr = nil
	other := newReplica(store, blobs)
	other.s.refreshRepodata(ctx, remote)
	if _, _, b := store.counts(); b != 1 {
		t.Fatalf("a replica rebuilt inside the failure backoff: builds=%d", b)
	}

	store.expireBackoff()
	blobs.putErr = errors.New("s3 down")
	other.s.refreshRepodata(ctx, remote)
	if want = append(want, want[0]); !slices.Equal(store.releases, want) {
		t.Fatalf("second failed build released with %v, want %v", store.releases, want)
	}

	blobs.putErr = nil
	store.expireBackoff()
	other.s.refreshRepodata(ctx, remote)
	if after := serve(t, r.p, remote, store, "repodata/repomd.xml"); bytes.Equal(before, after) {
		t.Fatal("failed build kept its lease: another replica could not rebuild after the backoff")
	}
	if store.buildFails != 0 {
		t.Fatalf("a successful build left %d failures recorded", store.buildFails)
	}
}

// TestSharedRepodataServesPreviousSetByHash covers a client that fetched repomd
// just before a new set was published: its hrefs must still return the bytes
// that repomd's checksums describe.
func TestSharedRepodataServesPreviousSetByHash(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	ctx := context.Background()
	r.s.refreshRepodata(ctx, remote)
	old := serveAll(t, r.p, remote, store)
	oldHrefs := repomdHrefs(t, []byte(old["repomd"]))

	addPkg(t, store, "beta")
	r.s.refreshRepodata(ctx, remote)
	cur := serveAll(t, r.p, remote, store)
	if cur["primary"] == old["primary"] {
		t.Fatal("new set did not change primary")
	}
	for kind, path := range oldHrefs {
		if got := serve(t, r.p, remote, store, path); string(got) != old[kind] {
			t.Errorf("previous %s href served other bytes", kind)
		}
		if sha256Hex([]byte(old[kind])) != strings.TrimSuffix(strings.TrimPrefix(path, "repodata/"), "-"+kind+".xml.gz") {
			t.Errorf("previous %s bytes do not match their href checksum", kind)
		}
	}

	addPkg(t, store, "gamma")
	r.s.refreshRepodata(ctx, remote)
	blobs.opened = nil
	for kind, path := range oldHrefs {
		if rec := serveReq(t, r.p, remote, store, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s two sets old: code %d, want 404", kind, rec.Code)
		}
	}
	if rec := serveReq(t, r.p, remote, store, "repodata/"+strings.Repeat("0", 64)+"-primary.xml.gz"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown hash: code %d, want 404", rec.Code)
	}
	if len(blobs.opened) != 0 {
		t.Fatalf("opened blobs by a requested hash outside the current and previous sets: %v", blobs.opened)
	}
}

// TestSharedRepodataColdStartPrimesSyncIntervalRemote covers a sync_interval
// remote created inside its current slot: its regular scan is not due until the
// next slot, so the first request must queue a prime that ignores the slot.
func TestSharedRepodataColdStartPrimesSyncIntervalRemote(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	if err := store.DeleteRPMMetadata(context.Background(), remote.Name, "alpha-1-1.noarch.rpm"); err != nil {
		t.Fatal(err)
	}
	remote.SyncInterval = 3600
	r := newReplica(store, blobs)

	if rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cold code %d, want 503", rec.Code)
	}
	job := <-r.s.jobs
	if !job.prime {
		t.Fatal("cold request queued a slot-gated scan instead of a prime")
	}
	r.s.process(context.Background(), job)
	if store.interval != 0 || store.freshness != 0 {
		t.Fatalf("prime claimed with interval %v freshness %v, want both 0", store.interval, store.freshness)
	}

	addPkg(t, store, "alpha")
	r.s.refreshRepodata(context.Background(), remote)
	serve(t, r.p, remote, store, "repodata/repomd.xml")
	if job := <-r.s.jobs; job.prime {
		t.Fatal("request for a published set queued a prime")
	}
}

// TestSharedRepodataUnpublishedWithRowsDoesNotPrime covers a remote whose rows
// are stored but whose build is failing: requests must not force GitHub scans.
func TestSharedRepodataUnpublishedWithRowsDoesNotPrime(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	store.buildRetryAt = time.Now().Add(time.Hour)

	if rec := serveReq(t, r.p, remote, store, "repodata/repomd.xml"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unpublished code %d, want 503", rec.Code)
	}
	job := <-r.s.jobs
	if job.prime {
		t.Fatal("request for a remote with stored rows queued a prime")
	}
	r.s.process(context.Background(), job)
	if store.freshness == 0 {
		t.Fatal("scan claimed with freshness 0")
	}
}

// TestSharedRepodataShutdownDoesNotBackOff cancels a build mid-flight, as a
// shutdown does: the lease is freed without counting a failure, so another
// replica can build at once.
func TestSharedRepodataShutdownDoesNotBackOff(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	gate := make(chan struct{})
	store.listGate = gate
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.s.refreshRepodata(ctx, remote)
		close(done)
	}()
	waitFor(t, func() bool { l, _, _ := store.counts(); return l == 1 })
	cancel()
	close(gate)
	<-done

	if len(store.releases) != 0 || store.abandons != 1 || store.buildFails != 0 {
		t.Fatalf("cancelled build: releases %v abandons %d failures %d, want none, 1, 0", store.releases, store.abandons, store.buildFails)
	}
	store.listGate = nil
	newReplica(store, blobs).s.refreshRepodata(context.Background(), remote)
	if _, _, b := store.counts(); b != 1 {
		t.Fatalf("another replica could not build after a shutdown: builds=%d", b)
	}
}

func TestEnqueueUpgradesQueuedJobToPrime(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.enqueue(remote, false)
	r.s.enqueue(remote, true)
	if len(r.s.jobs) != 1 {
		t.Fatalf("queued %d jobs, want 1", len(r.s.jobs))
	}
	r.s.process(context.Background(), <-r.s.jobs)
	if store.freshness != 0 {
		t.Fatalf("coalesced prime claimed with freshness %v, want 0", store.freshness)
	}
	if len(r.s.jobs) != 0 {
		t.Fatal("a prime consumed by the queued job was queued again")
	}
}

func TestEnqueuePrimeDuringInFlightJobRunsAfter(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.enqueue(remote, false)
	job := <-r.s.jobs
	gate := make(chan struct{})
	store.listGate = gate
	done := make(chan struct{})
	go func() {
		r.s.process(context.Background(), job)
		close(done)
	}()
	waitFor(t, func() bool { l, _, _ := store.counts(); return l == 1 })
	r.s.enqueue(remote, true)
	close(gate)
	<-done

	select {
	case next := <-r.s.jobs:
		if !next.prime {
			t.Fatal("prime requested during an in-flight job was queued as a plain job")
		}
	default:
		t.Fatal("prime requested during an in-flight job was dropped")
	}
}

func TestSharedRepodataProcessBuildsBeforeScanWhenUnpublished(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)

	r.s.process(context.Background(), syncJob{remote: remote})
	if want := []string{"publish", "scan"}; !slices.Equal(store.events, want) {
		t.Fatalf("unpublished remote events %v, want %v", store.events, want)
	}

	store.events = nil
	addPkg(t, store, "beta")
	r.s.process(context.Background(), syncJob{remote: remote})
	if want := []string{"scan", "publish"}; !slices.Equal(store.events, want) {
		t.Fatalf("published remote events %v, want %v", store.events, want)
	}
}

func TestSharedRepodataBlobReadHasDeadline(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	serve(t, r.p, remote, store, "repodata/repomd.xml")
	dl, ok := blobs.openCtx.Deadline()
	if !ok {
		t.Fatal("blob read has no deadline")
	}
	if left := time.Until(dl); left > repodataCopyTimeout || left < repodataCopyTimeout-time.Minute {
		t.Fatalf("blob read deadline in %v, want about %v", left, repodataCopyTimeout)
	}
}

func TestSharedRepodataMissingSupersededBlobKeepsCurrent(t *testing.T) {
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	ctx := context.Background()
	r.s.refreshRepodata(ctx, remote)
	oldHrefs := repomdHrefs(t, serve(t, r.p, remote, store, "repodata/repomd.xml"))
	prev, _ := store.RPMRepodata(ctx, remote.Name)
	addPkg(t, store, "beta")
	r.s.refreshRepodata(ctx, remote)
	blobs.drop(prev.Primary)

	if rec := serveReq(t, r.p, remote, store, oldHrefs["primary"]); rec.Code != http.StatusNotFound || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("missing previous blob code %d Retry-After %q, want 404 without Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if cur, _ := store.RPMRepodata(ctx, remote.Name); cur.Generation == -1 {
		t.Fatal("a missing blob of the previous set invalidated the current set")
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
	if cur, _ := store.RPMRepodata(context.Background(), remote.Name); cur.Generation != -1 {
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
		"no blob store":      func(rp *replica, _ *models.Remote) { rp.p.repodata = nil },
	} {
		t.Run(name, func(t *testing.T) {
			rp := newReplica(store, blobs)
			rm := remote
			setup(&rp, &rm)
			lists, _, _ := store.counts()
			if got := serveAll(t, rp.p, rm, store); !maps.Equal(got, cached) {
				t.Fatal("per-request repodata differs from the shared build")
			}
			if l, _, _ := store.counts(); l-lists != len(cached) {
				t.Fatalf("per-request reads = %d, want %d", l-lists, len(cached))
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

func TestSharedRepodataPublishNotifies(t *testing.T) {
	var mu sync.Mutex
	var got []string
	unregister := OnPublish(func(repo string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, repo)
	})
	t.Cleanup(unregister)
	store, blobs, remote := newSharedFixture(t)
	r := newReplica(store, blobs)
	r.s.refreshRepodata(context.Background(), remote)
	r.s.refreshRepodata(context.Background(), remote)
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, ",") != remote.Name {
		t.Fatalf("notified %v, want %s once for the one publish", got, remote.Name)
	}
}
