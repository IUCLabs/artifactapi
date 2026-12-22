package virtual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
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
	attempts int
	releases int
	holds    int
	listErr  error
	stateErr error
	lostHook func(*fakeHelmRow)
}

type fakeHelmRow struct {
	fp, hash, owner string
	attemptFP       string
	included        []string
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
	if s.listErr != nil {
		return nil, s.listErr
	}
	return append([]models.Virtual(nil), s.virtuals...), nil
}

func (s *fakeHelmStore) GetRemote(_ context.Context, name string) (*models.Remote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stateErr != nil {
		return nil, s.stateErr
	}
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
	idx := &database.VirtualHelmIndex{Hash: r.hash, Fingerprint: r.fp, Included: r.included, BuiltAt: r.builtAt, BuildFailures: r.failures, AttemptFingerprint: r.attemptFP, Building: r.owner != ""}
	if !r.builtAt.IsZero() {
		idx.Age = time.Since(r.builtAt)
	}
	return idx, nil
}

func (s *fakeHelmStore) ClaimVirtualHelmIndexBuild(_ context.Context, name, fp, owner string, _, maxAge time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	r := s.row[name]
	if r == nil {
		r = &fakeHelmRow{}
		s.row[name] = r
	} else if r.owner != "" || (time.Now().Before(r.retryAt) && fp == r.attemptFP) || (r.fp == fp && r.hash != "" && time.Since(r.builtAt) < maxAge) {
		if s.lostHook != nil {
			s.lostHook(r)
		}
		return false, nil
	}
	r.owner = owner
	s.claims++
	return true, nil
}

func (s *fakeHelmStore) PublishVirtualHelmIndex(_ context.Context, name, owner, fp, hash string, included []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.row[name]
	if r == nil || r.owner != owner {
		return false, nil
	}
	r.fp, r.hash, r.owner, r.builtAt, r.retryAt, r.failures, r.attemptFP, r.included = fp, hash, "", time.Now(), time.Time{}, 0, "", included
	return true, nil
}

func (s *fakeHelmStore) ReleaseVirtualHelmIndexBuild(_ context.Context, name, owner, fp string, backoff, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.row[name]; r != nil && r.owner == owner {
		if r.attemptFP != fp {
			r.failures = 0
		}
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
		if r.attemptFP != fp {
			r.failures = 0
		}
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
	if r := s.row[name]; r != nil && r.hash == hash && r.fp != "" {
		r.fp = ""
		return true, nil
	}
	return false, nil
}

type fakeIndexBlobs struct {
	mu        sync.Mutex
	data      map[string][]byte
	opens     atomic.Int32
	fail      atomic.Bool
	transient atomic.Bool
	hook      func(hash string)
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
	if b.transient.Load() {
		return nil, 0, errors.New("503 SlowDown")
	}
	if b.fail.Load() {
		return nil, 0, fmt.Errorf("%s: %w", hash, rpm.ErrRepodataBlobMissing)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.data[hash]
	if !ok {
		return nil, 0, fmt.Errorf("%s: %w", hash, rpm.ErrRepodataBlobMissing)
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
		got, err := f.h.Serve(context.Background(), f.virt, base)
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
			if _, err := f.h.Serve(context.Background(), f.virt, "https://aa.example"); err != nil {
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
	body, err := f.h.Serve(ctx, f.virt, "https://aa.example")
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
	if r := f.store.row["hv"]; r.hash == "" || strings.Join(r.included, ",") != "loc" {
		t.Fatalf("first build with one member down: hash=%q included=%v", r.hash, r.included)
	}

	full := helmTestMembers()
	f.members.Store(&full)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	good := f.store.row["hv"].hash
	if got := strings.Join(f.store.row["hv"].included, ","); got != "loc,rem" {
		t.Fatalf("full build included %q", got)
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
	if r := f.store.row["hv"]; strings.Join(r.included, ",") != "loc" || time.Since(r.builtAt) > time.Minute {
		t.Fatalf("aged hold not published: included=%v builtAt=%v", r.included, r.builtAt)
	}

	m := []MemberIndex{{RemoteName: "loc", RepoType: models.RepoTypeLocal, Body: []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.3.0"))}}
	f.members.Store(&m)
	f.store.localFP["loc"] = "v3"
	f.h.Refresh(ctx, f.virt)
	body, err := f.h.Serve(ctx, f.virt, "https://aa.example")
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
	body, err := f.h.Serve(ctx, f.virt, "https://aa.example")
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
	if r := f.store.row["hv"]; r.hash == first || strings.Join(r.included, ",") != "loc" || f.store.holds != 0 {
		t.Fatalf("deleted member held the index: changed=%v included=%v holds=%d", r.hash != first, r.included, f.store.holds)
	}
}

// A virtual whose members were all deleted publishes an empty index rather
// than failing every build.
func TestHelmIndexAllMembersDeletedPublishesEmpty(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	first := f.store.row["hv"].hash
	f.store.mu.Lock()
	delete(f.store.remotes, "rem")
	delete(f.store.remotes, "loc")
	f.store.mu.Unlock()
	none := []MemberIndex{}
	f.members.Store(&none)
	f.h.Refresh(ctx, f.virt)
	r := f.store.row["hv"]
	if r.hash == first || len(r.included) != 0 || f.store.releases != 0 || f.store.holds != 0 {
		t.Fatalf("all members deleted: changed=%v included=%v releases=%d holds=%d", r.hash != first, r.included, f.store.releases, f.store.holds)
	}
	body, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil || bytes.Contains(body, []byte("nginx")) || bytes.Contains(body, []byte("internal")) {
		t.Fatalf("empty index not served: err=%v body=%s", err, body)
	}
}

func TestHelmIndexColdServe(t *testing.T) {
	f := newHelmFixture()
	if _, err := f.h.Serve(context.Background(), f.virt, "https://aa.example"); !errors.Is(err, ErrIndexPending) {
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
	body, err := f.h.Serve(context.Background(), f.virt, "https://aa.example")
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
	_, err := f.h.Serve(context.Background(), f.virt, "https://aa.example")
	if err == nil || errors.Is(err, ErrIndexPending) {
		t.Fatalf("err = %v, want a build failure", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("failed virtual held the request %v", time.Since(start))
	}
}

// A failed first build whose member state could not be read on the first
// poll is still recognised once it can, so the request fails fast.
func TestHelmIndexColdServeRechecksAfterStateError(t *testing.T) {
	f := newHelmFixture()
	none := []MemberIndex{}
	f.members.Store(&none)
	f.h.Refresh(context.Background(), f.virt)
	f.h.coldWait = 10 * time.Second
	f.store.mu.Lock()
	f.store.stateErr = errors.New("connection reset")
	f.store.mu.Unlock()
	time.AfterFunc(50*time.Millisecond, func() {
		f.store.mu.Lock()
		f.store.stateErr = nil
		f.store.mu.Unlock()
	})
	start := time.Now()
	_, err := f.h.Serve(context.Background(), f.virt, "https://aa.example")
	if err == nil || errors.Is(err, ErrIndexPending) {
		t.Fatalf("err = %v, want a build failure", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("failed virtual held the request %v", time.Since(start))
	}
}

func TestHelmIndexServeBlobFailure(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	first, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil {
		t.Fatal(err)
	}

	f.blobs.fail.Store(true)
	f.store.localFP["loc"] = "v2"
	m := helmTestMembers()
	m[1].Body = []byte(strings.ReplaceAll(localIndex, "0.1.0", "0.2.0"))
	f.members.Store(&m)
	f.h.Refresh(ctx, f.virt)
	got, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("unreadable new index did not fall back to the cached one: err=%v", err)
	}
	if fp := f.store.row["hv"].fp; fp != "" {
		t.Fatalf("unreadable current index not invalidated: fp=%q", fp)
	}

	cold := newHelmFixture()
	cold.h.Refresh(ctx, cold.virt)
	cold.blobs.fail.Store(true)
	if _, err := cold.h.Serve(ctx, cold.virt, "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("unreadable index with nothing cached: err = %v, want ErrIndexPending", err)
	}
}

// A transient blob read error leaves the index valid, so a later build
// with an included member down still holds it.
func TestHelmIndexServeTransientBlobErrorKeepsHold(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	good := f.store.row["hv"].hash
	f.blobs.transient.Store(true)
	if _, err := f.h.Serve(ctx, f.virt, "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("transient read error with nothing cached: err = %v, want ErrIndexPending", err)
	}
	if fp := f.store.row["hv"].fp; fp == "" {
		t.Fatal("transient read error invalidated the index")
	}

	f.blobs.transient.Store(false)
	first, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	f.store.row["hv"].hash = "sha256:other"
	f.store.mu.Unlock()
	f.blobs.transient.Store(true)
	got, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("transient read error did not serve the cached index: err=%v", err)
	}
	f.store.mu.Lock()
	f.store.row["hv"].hash = good
	f.store.mu.Unlock()
	if fp := f.store.row["hv"].fp; fp == "" {
		t.Fatal("transient read error invalidated the index")
	}

	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.store.localFP["loc"] = "v2"
	f.h.Refresh(ctx, f.virt)
	if r := f.store.row["hv"]; r.hash != good || f.store.holds != 1 {
		t.Fatalf("member down after a transient read error not held: changed=%v holds=%d", r.hash != good, f.store.holds)
	}
}

func TestHelmIndexRenderBoundsHosts(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	for i := range maxHelmIndexBases + 3 {
		if _, err := f.h.Serve(ctx, f.virt, "https://h"+string(rune('a'+i))+".example"); err != nil {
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
	if _, err := f.h.Serve(context.Background(), f.virt, "https://aa.example"); err != nil {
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
		body, err := f.h.Serve(context.Background(), f.virt, "https://aa.example")
		return err == nil && bytes.Contains(body, []byte("internal-0.2.0.tgz"))
	})
}

// A member edit is built on Wake rather than at the next sweep.
func TestHelmIndexWakeRebuildsEditedVirtual(t *testing.T) {
	f := newHelmFixture()
	f.h.every = time.Hour
	f.h.coldWait = 5 * time.Second
	runHelmIndex(t, f.h)
	if _, err := f.h.Serve(context.Background(), f.virt, "https://aa.example"); err != nil {
		t.Fatal(err)
	}
	f.store.mu.Lock()
	f.store.virtuals[0].Members = []string{"loc"}
	f.store.mu.Unlock()
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Wake("hv")
	waitFor(t, "member edit in the served index", func() bool {
		body, err := f.h.Serve(context.Background(), f.virt, "https://aa.example")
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
	if _, err := h.Serve(context.Background(), models.Virtual{Name: "hv", PackageType: models.PackageHelm, Members: []string{"rem", "loc"}}, "https://aa.example"); err != nil {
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

// A member added while unreachable is not in the published index, so it never
// holds the build: the edit, including a removed member, publishes at once.
func TestHelmIndexAddedUnreachableMemberPublishes(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	first := f.store.row["hv"].hash
	f.store.remotes["new"] = &models.Remote{Name: "new", RepoType: models.RepoTypeRemote, PackageType: models.PackageHelm, BaseURL: "https://down.example.com"}
	f.virt.Members = []string{"loc", "new"}
	f.store.virtuals[0] = f.virt
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Refresh(ctx, f.virt)
	r := f.store.row["hv"]
	if f.store.holds != 0 || r.hash == first || strings.Join(r.included, ",") != "loc" {
		t.Fatalf("added unreachable member: holds=%d changed=%v included=%v", f.store.holds, r.hash != first, r.included)
	}
	body, err := f.h.Serve(ctx, f.virt, "https://aa.example")
	if err != nil || bytes.Contains(body, []byte("nginx")) {
		t.Fatalf("removed member still served: err=%v", err)
	}
}

// A woken refresh that loses its claim to another replica's live build tries
// again shortly instead of waiting for a sweep.
func TestHelmIndexWakeRetriesAfterBusyClaim(t *testing.T) {
	f := newHelmFixture()
	f.h.every, f.h.busyRetry = time.Hour, 10*time.Millisecond
	f.store.row["hv"] = &fakeHelmRow{owner: "other"}
	runHelmIndex(t, f.h)
	f.h.Wake("hv")
	waitFor(t, "busy claim retried", func() bool {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		return f.store.attempts >= 4
	})
	f.store.mu.Lock()
	f.store.row["hv"].owner = ""
	f.store.mu.Unlock()
	waitFor(t, "woken build after the other replica's lease", func() bool {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		return f.store.row["hv"].hash != ""
	})
}

// A wake drained while the virtuals cannot be listed is kept and retried.
func TestHelmIndexWakeSurvivesListError(t *testing.T) {
	f := newHelmFixture()
	f.h.every, f.h.busyRetry = time.Hour, 10*time.Millisecond
	f.store.listErr = errors.New("db down")
	runHelmIndex(t, f.h)
	f.h.Wake("hv")
	time.Sleep(50 * time.Millisecond)
	f.store.mu.Lock()
	f.store.listErr = nil
	f.store.mu.Unlock()
	waitFor(t, "wake built after the list error", func() bool { return f.builds.Load() > 0 })
}

// A transient error reading a member's state skips the refresh rather than
// treating the member as gone and rebuilding.
func TestHelmIndexMemberStateErrorSkipsRefresh(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	fp := f.store.row["hv"].fp
	f.store.stateErr = errors.New("connection reset")
	f.store.row["hv"].builtAt = time.Now().Add(-time.Hour)
	f.h.Refresh(ctx, f.virt)
	if f.store.claims != 1 || f.builds.Load() != 1 || f.store.row["hv"].fp != fp {
		t.Fatalf("state error rebuilt: claims=%d builds=%d", f.store.claims, f.builds.Load())
	}
}

// A failed first build only fails requests fast while the member state is
// the one that failed; after a change the request waits for the new build.
func TestHelmIndexColdServeAfterFailedBuildOfOldState(t *testing.T) {
	f := newHelmFixture()
	none := []MemberIndex{}
	f.members.Store(&none)
	f.h.Refresh(context.Background(), f.virt)
	f.store.localFP["loc"] = "v2"
	if _, err := f.h.Serve(context.Background(), f.virt, "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("err = %v, want ErrIndexPending while the new state builds", err)
	}
}

// Against the real SQL: adding an unreachable member to a published virtual
// publishes at once, with no hold, and drops a member removed in that edit.
func TestHelmIndexAddedUnreachableMemberPublishesDB(t *testing.T) {
	ctx := context.Background()
	dsn, terminate, err := testsupport.StartPostgres(ctx)
	if err != nil {
		t.Skip("Docker unavailable")
	}
	defer terminate()
	db, err := database.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, r := range []*models.Remote{
		{Name: "rem", RepoType: models.RepoTypeRemote, PackageType: models.PackageHelm, BaseURL: "https://charts-a.example.com", MutableTTL: 3600},
		{Name: "loc", RepoType: models.RepoTypeLocal, PackageType: models.PackageHelm},
		{Name: "new", RepoType: models.RepoTypeRemote, PackageType: models.PackageHelm, BaseURL: "https://down.example.com", MutableTTL: 3600},
	} {
		if err := db.CreateRemote(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	virt := models.Virtual{Name: "hv", PackageType: models.PackageHelm, Members: []string{"rem", "loc"}}
	if err := db.CreateVirtual(ctx, &virt); err != nil {
		t.Fatal(err)
	}
	var members atomic.Pointer[[]MemberIndex]
	all := helmTestMembers()
	members.Store(&all)
	h := newHelmIndex(db, &fakeIndexBlobs{}, "me", func(context.Context, models.Virtual) ([]MemberIndex, error) {
		return *members.Load(), nil
	})
	h.Refresh(ctx, virt)
	first, err := db.VirtualHelmIndex(ctx, "hv")
	if err != nil || !first.Published() || strings.Join(first.Included, ",") != "loc,rem" {
		t.Fatalf("first build: %+v err %v", first, err)
	}

	virt.Members = []string{"loc", "new"}
	if err := db.UpdateVirtual(ctx, &virt); err != nil {
		t.Fatal(err)
	}
	only := helmTestMembers()[1:]
	members.Store(&only)
	h.Refresh(ctx, virt)
	cur, err := db.VirtualHelmIndex(ctx, "hv")
	if err != nil || cur.Hash == first.Hash || cur.AttemptFingerprint != "" || strings.Join(cur.Included, ",") != "loc" {
		t.Fatalf("edit adding an unreachable member was held: %+v err %v", cur, err)
	}
	body, err := h.Serve(ctx, virt, "https://aa.example")
	if err != nil || bytes.Contains(body, []byte("nginx")) {
		t.Fatalf("removed member still served: err=%v", err)
	}
}

// An index invalidated because its blob is unreadable is not held over a
// missing member: the next build publishes without it.
func TestHelmIndexInvalidatedIndexNotHeld(t *testing.T) {
	f := newHelmFixture()
	ctx := context.Background()
	f.h.Refresh(ctx, f.virt)
	first := f.store.row["hv"].hash
	f.blobs.fail.Store(true)
	if _, err := f.h.Serve(ctx, f.virt, "https://aa.example"); !errors.Is(err, ErrIndexPending) {
		t.Fatalf("unreadable index with nothing cached: err = %v, want ErrIndexPending", err)
	}
	f.blobs.fail.Store(false)
	only := helmTestMembers()[1:]
	f.members.Store(&only)
	f.h.Refresh(ctx, f.virt)
	r := f.store.row["hv"]
	if f.store.holds != 0 || r.hash == first || strings.Join(r.included, ",") != "loc" {
		t.Fatalf("invalidated index held: holds=%d changed=%v included=%v", f.store.holds, r.hash != first, r.included)
	}
	if _, err := f.h.Serve(ctx, f.virt, "https://aa.example"); err != nil {
		t.Fatalf("rebuilt index not served: %v", err)
	}
}

// A woken refresh whose claim loses to a build that then publishes the old
// state before the refresh reads the row still retries.
func TestHelmIndexWakeRetriesAfterOldBuildPublishes(t *testing.T) {
	f := newHelmFixture()
	f.h.every, f.h.busyRetry = time.Hour, 10*time.Millisecond
	f.h.Refresh(context.Background(), f.virt)
	f.store.mu.Lock()
	old := f.store.row["hv"].fp
	f.store.row["hv"].owner = "other"
	f.store.localFP["loc"] = "v2"
	f.store.mu.Unlock()
	runHelmIndex(t, f.h)
	waitFor(t, "startup sweep", func() bool {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		return f.store.attempts >= 2
	})
	f.store.mu.Lock()
	f.store.lostHook = func(r *fakeHelmRow) {
		r.owner, r.builtAt = "", time.Now()
		f.store.lostHook = nil
	}
	f.store.mu.Unlock()
	f.h.Wake("hv")
	waitFor(t, "woken build after the old build published", func() bool {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		return f.store.row["hv"].fp != old
	})
}
