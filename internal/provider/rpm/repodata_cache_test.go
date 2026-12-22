package rpm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// fakeSets is a name-keyed RepodataSets whose claim, like a virtual's, is due
// when the claimed fingerprint differs from the published one.
type fakeSets struct {
	mu          sync.Mutex
	fp          map[string]string
	fpErr       error
	fpReads     int
	claims      int
	pub         map[string]*provider.RPMRepodataIndex
	stored      map[string]string
	lease       map[string]string
	loseLease   bool
	released    []string
	abandoned   []string
	invalidated []string
}

var _ RepodataSets = (*fakeSets)(nil)

func newFakeSets() *fakeSets {
	return &fakeSets{fp: map[string]string{}, pub: map[string]*provider.RPMRepodataIndex{}, stored: map[string]string{}, lease: map[string]string{}}
}

func (s *fakeSets) RPMRepodata(_ context.Context, name string) (*provider.RPMRepodataIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pub[name]; p != nil {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

// fingerprint is the RepodataFingerprintFunc reading name's current fingerprint.
func (s *fakeSets) fingerprint(_ context.Context, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fpReads++
	return s.fp[name], s.fpErr
}

func (s *fakeSets) ClaimRPMRepodataBuild(_ context.Context, name, fingerprint, owner string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims++
	if s.lease[name] != "" || (s.pub[name] != nil && s.stored[name] == fingerprint) {
		return false, nil
	}
	s.lease[name] = owner
	return true, nil
}

func (s *fakeSets) PublishRPMRepodata(_ context.Context, name, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loseLease || s.lease[name] != owner {
		return false, nil
	}
	if old := s.pub[name]; old != nil {
		idx.PrevPrimary, idx.PrevFilelists, idx.PrevOther = old.Primary, old.Filelists, old.Other
	}
	s.pub[name] = &idx
	s.stored[name] = idx.Fingerprint
	delete(s.lease, name)
	return true, nil
}

func (s *fakeSets) ReleaseRPMRepodataBuild(_ context.Context, name, owner string, _, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease[name] == owner {
		delete(s.lease, name)
		s.released = append(s.released, name)
	}
	return nil
}

func (s *fakeSets) AbandonRPMRepodataBuild(_ context.Context, name, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease[name] == owner {
		delete(s.lease, name)
		s.abandoned = append(s.abandoned, name)
	}
	return nil
}

func (s *fakeSets) InvalidateRPMRepodata(_ context.Context, name, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pub[name]
	if p == nil || (hash != p.Repomd && hash != p.Primary && hash != p.Filelists && hash != p.Other) {
		return false, nil
	}
	s.stored[name] = ""
	s.invalidated = append(s.invalidated, name)
	return true, nil
}

// fakeBuild renders a set from the fingerprint it is given and counts calls.
type fakeBuild struct {
	calls int
	err   error
}

func (b *fakeBuild) build(_ context.Context, name, fp string) (RepodataFiles, error) {
	b.calls++
	if b.err != nil {
		return RepodataFiles{}, b.err
	}
	return RepodataFiles{
		Repomd:    []byte("repomd " + name + " " + fp),
		Primary:   []byte("primary " + name + " " + fp),
		Filelists: []byte("filelists " + name + " " + fp),
		Other:     []byte("other " + name + " " + fp),
	}, nil
}

func cacheGet(c *RepodataCache, sets RepodataSets, name, tail string, hooks RepodataHooks) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/"+name+"/repodata/"+tail, nil)
	c.Serve(rec, req, req.Context(), sets, name, tail, 0, hooks)
	return rec
}

func dataTail(hash, kind string) string {
	return strings.TrimPrefix(hash, "sha256:") + "-" + kind + ".xml.gz"
}

func TestRepodataCacheRefreshAndServeByName(t *testing.T) {
	sets, blobs := newFakeSets(), newMemBlobs()
	b := &fakeBuild{}
	c := NewRepodataCache(blobs, "a")
	sets.fp["v1"], sets.fp["v2"] = "fp1", "other"

	c.Refresh(context.Background(), sets, "v1", sets.fingerprint, b.build)
	c.Refresh(context.Background(), sets, "v1", sets.fingerprint, b.build)
	if b.calls != 1 {
		t.Fatalf("builds at an unchanged fingerprint = %d, want 1", b.calls)
	}
	first, _ := sets.RPMRepodata(context.Background(), "v1")
	if first == nil || first.Fingerprint != "fp1" {
		t.Fatalf("published = %+v, want fingerprint fp1", first)
	}
	if got := cacheGet(c, sets, "v1", "repomd.xml", RepodataHooks{}).Body.String(); got != "repomd v1 fp1" {
		t.Fatalf("repomd = %q", got)
	}
	if !c.Unpublished(context.Background(), sets, "v2") || c.Unpublished(context.Background(), sets, "v1") {
		t.Fatal("Unpublished must track each name separately")
	}

	sets.fp["v1"] = "fp2"
	c.Refresh(context.Background(), sets, "v1", sets.fingerprint, b.build)
	if b.calls != 2 {
		t.Fatalf("builds after a fingerprint change = %d, want 2", b.calls)
	}
	for tail, want := range map[string]string{
		"repomd.xml":                           "repomd v1 fp2",
		dataTail(first.Primary, "primary"):     "primary v1 fp1",
		dataTail(first.Other, "other"):         "other v1 fp1",
		dataTail(first.Filelists, "filelists"): "filelists v1 fp1",
	} {
		rec := cacheGet(c, sets, "v1", tail, RepodataHooks{})
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("%s = %d %q, want %q", tail, rec.Code, rec.Body.String(), want)
		}
	}
	if rec := cacheGet(c, sets, "v1", dataTail("sha256:"+strings.Repeat("0", 64), "primary"), RepodataHooks{}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown hash = %d, want 404", rec.Code)
	}
	if rec := cacheGet(c, sets, "v1", "comps.xml", RepodataHooks{}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown file = %d, want 404", rec.Code)
	}
}

func TestRepodataCacheColdServeRetriesLater(t *testing.T) {
	sets := newFakeSets()
	c := NewRepodataCache(newMemBlobs(), "a")
	var unpublished bool
	rec := cacheGet(c, sets, "cold", "repomd.xml", RepodataHooks{AfterRead: func(u bool) { unpublished = u }})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("cold serve = %d Retry-After %q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if !unpublished {
		t.Fatal("AfterRead not told the name is unpublished")
	}
	if rec := cacheGet(c, sets, "cold", "repomd.xml", RepodataHooks{}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cold serve with nil hooks = %d", rec.Code)
	}
}

func TestRepodataCacheFailedBuildReleasesWithBackoff(t *testing.T) {
	sets := newFakeSets()
	b := &fakeBuild{err: errors.New("member unreachable")}
	c := NewRepodataCache(newMemBlobs(), "a")
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	if len(sets.released) != 1 || len(sets.abandoned) != 0 || len(sets.lease) != 0 {
		t.Fatalf("released %v abandoned %v lease %v, want one release", sets.released, sets.abandoned, sets.lease)
	}
}

func TestRepodataCacheCancelledBuildAbandons(t *testing.T) {
	sets := newFakeSets()
	ctx, cancel := context.WithCancel(context.Background())
	c := NewRepodataCache(newMemBlobs(), "a")
	c.Refresh(ctx, sets, "v", sets.fingerprint, func(ctx context.Context, _, _ string) (RepodataFiles, error) {
		cancel()
		return RepodataFiles{}, ctx.Err()
	})
	if len(sets.abandoned) != 1 || len(sets.released) != 0 {
		t.Fatalf("released %v abandoned %v, want one abandon", sets.released, sets.abandoned)
	}
}

func TestRepodataCacheLostLeaseKeepsPublished(t *testing.T) {
	sets := newFakeSets()
	b := &fakeBuild{}
	c := NewRepodataCache(newMemBlobs(), "a")
	sets.fp["v"] = "fp1"
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	before, _ := sets.RPMRepodata(context.Background(), "v")
	if before == nil {
		t.Fatal("first build not published")
	}

	sets.loseLease = true
	sets.fp["v"] = "fp2"
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	if b.calls != 2 {
		t.Fatalf("builds = %d, want 2", b.calls)
	}
	if cur, _ := sets.RPMRepodata(context.Background(), "v"); cur == nil || *cur != *before {
		t.Fatalf("published %+v after losing the lease, want %+v", cur, before)
	}
	if got := cacheGet(c, sets, "v", "repomd.xml", RepodataHooks{}).Body.String(); got != "repomd v fp1" {
		t.Fatalf("repomd after losing the lease = %q, want the fp1 set", got)
	}
}

func TestRepodataCacheReadsFingerprintOnce(t *testing.T) {
	sets := newFakeSets()
	c := NewRepodataCache(newMemBlobs(), "a")
	sets.fp["v"] = "fp1"
	var got []string
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, func(_ context.Context, _, fp string) (RepodataFiles, error) {
		got = append(got, fp)
		return RepodataFiles{}, nil
	})
	if sets.fpReads != 1 || len(got) != 1 || got[0] != "fp1" {
		t.Fatalf("fingerprint reads %d, build given %v; want one read handed to the build", sets.fpReads, got)
	}
	if cur, _ := sets.RPMRepodata(context.Background(), "v"); cur == nil || cur.Fingerprint != "fp1" {
		t.Fatalf("published %+v, want fingerprint fp1", cur)
	}
}

func TestRepodataCacheFingerprintErrorSkipsClaim(t *testing.T) {
	sets := newFakeSets()
	b := &fakeBuild{}
	c := NewRepodataCache(newMemBlobs(), "a")
	sets.fpErr = errors.New("member unreachable")
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	if sets.claims != 0 || b.calls != 0 || len(sets.lease) != 0 || len(sets.released) != 0 {
		t.Fatalf("claims %d builds %d lease %v released %v, want nothing", sets.claims, b.calls, sets.lease, sets.released)
	}
}

func TestRepodataCacheNilFingerprintClaimsEmpty(t *testing.T) {
	sets := newFakeSets()
	c := NewRepodataCache(newMemBlobs(), "a")
	var got []string
	c.Refresh(context.Background(), sets, "v", nil, func(_ context.Context, _, fp string) (RepodataFiles, error) {
		got = append(got, fp)
		return RepodataFiles{Generation: 7}, nil
	})
	cur, _ := sets.RPMRepodata(context.Background(), "v")
	if len(got) != 1 || got[0] != "" || cur == nil || cur.Generation != 7 {
		t.Fatalf("build given %v, published %+v; want an empty fingerprint and generation 7", got, cur)
	}
}

func TestRepodataCacheMissingBlobInvalidates(t *testing.T) {
	sets, blobs := newFakeSets(), newMemBlobs()
	b := &fakeBuild{}
	c := NewRepodataCache(blobs, "a")
	sets.fp["v"] = "fp1"
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	first, _ := sets.RPMRepodata(context.Background(), "v")
	sets.fp["v"] = "fp2"
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	cur, _ := sets.RPMRepodata(context.Background(), "v")

	blobs.drop(first.Primary)
	woken := 0
	hooks := RepodataHooks{Invalidated: func() { woken++ }}
	if rec := cacheGet(c, sets, "v", dataTail(first.Primary, "primary"), hooks); rec.Code != http.StatusNotFound || woken != 0 || len(sets.invalidated) != 0 {
		t.Fatalf("missing previous blob = %d, woken %d, invalidated %v; want 404 and no rebuild", rec.Code, woken, sets.invalidated)
	}

	blobs.drop(cur.Primary)
	if rec := cacheGet(c, sets, "v", dataTail(cur.Primary, "primary"), hooks); rec.Code != http.StatusServiceUnavailable || woken != 1 {
		t.Fatalf("missing current blob = %d, woken %d; want 503 and one wake", rec.Code, woken)
	}
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	if b.calls != 3 {
		t.Fatalf("builds after invalidation = %d, want 3", b.calls)
	}
	if rec := cacheGet(c, sets, "v", dataTail(cur.Primary, "primary"), RepodataHooks{}); rec.Code != http.StatusOK {
		t.Fatalf("rebuilt blob = %d, want 200", rec.Code)
	}
}

func TestRepodataCacheMissingBlobNilHooksInvalidates(t *testing.T) {
	sets, blobs := newFakeSets(), newMemBlobs()
	b := &fakeBuild{}
	c := NewRepodataCache(blobs, "a")
	sets.fp["v"] = "fp1"
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	cur, _ := sets.RPMRepodata(context.Background(), "v")

	blobs.drop(cur.Primary)
	if rec := cacheGet(c, sets, "v", dataTail(cur.Primary, "primary"), RepodataHooks{}); rec.Code != http.StatusServiceUnavailable || len(sets.invalidated) != 1 {
		t.Fatalf("missing current blob with nil hooks = %d, invalidated %v; want 503 and the set invalidated", rec.Code, sets.invalidated)
	}
	c.Refresh(context.Background(), sets, "v", sets.fingerprint, b.build)
	if b.calls != 2 {
		t.Fatalf("builds after invalidation = %d, want 2", b.calls)
	}
}

// genRaceStore commits a new package, bumping the generation, between
// metadataBuild's generation read and its row read.
type genRaceStore struct {
	gen  int64
	rows []provider.RPMMetadata
}

func (s *genRaceStore) RPMMetadataFingerprint(context.Context, string) (int64, int64, error) {
	return int64(len(s.rows)), s.gen, nil
}

func (s *genRaceStore) ListRPMMetadataEntries(context.Context, string) ([]provider.RPMMetadata, error) {
	s.gen++
	s.rows = append(s.rows, provider.RPMMetadata{Name: "late", Version: "1", Release: "1", Arch: "noarch", FilePath: "Packages/late.rpm", ContentHash: "sha256:late"})
	return s.rows, nil
}

// TestMetadataBuildReadsGenerationBeforeRows pins the ordering that makes a
// concurrent upload cost a rebuild rather than a lost package: the recorded
// generation is the one read before the rows, so the newer generation still
// differs from it and the next claim rebuilds.
func TestMetadataBuildReadsGenerationBeforeRows(t *testing.T) {
	s := &genRaceStore{gen: 1}
	files, err := metadataBuild(s, s)(context.Background(), "repo", "")
	if err != nil {
		t.Fatal(err)
	}
	if files.Generation != 1 || s.gen != 2 {
		t.Fatalf("recorded generation %d with store at %d, want 1 so the claim sees 2 as newer", files.Generation, s.gen)
	}
	if !strings.Contains(gunzip(t, files.Primary), "<name>late</name>") {
		t.Fatal("rows read before the generation: the late package is missing")
	}
}

func TestOnPublishUnregisterClearsOnlyItsOwn(t *testing.T) {
	var got []string
	unregisterOld := OnPublish(func(repo string) { got = append(got, "old:"+repo) })
	unregisterNew := OnPublish(func(repo string) { got = append(got, "new:"+repo) })
	t.Cleanup(unregisterNew)

	unregisterOld()
	notifyPublished("a")
	unregisterNew()
	notifyPublished("b")
	if strings.Join(got, ",") != "new:a" {
		t.Fatalf("notified %v, want only the live registration before it unregistered", got)
	}
}

func TestWakeRepodataReachesTheMembersBuilder(t *testing.T) {
	p, err := provider.Get(models.PackageRPM)
	if err != nil {
		t.Fatal(err)
	}
	rp := p.(*Provider)
	b := NewLocalRepodata(nil, nil)
	b.debounce = time.Hour
	rp.local.Store(b)
	t.Cleanup(func() { rp.local.Store(nil) })

	s := &Syncer{jobs: make(chan syncJob, 1), active: map[string]bool{}, primes: map[string]bool{}}
	orig := gitHubProvider.syncer
	gitHubProvider.syncer = s
	t.Cleanup(func() { gitHubProvider.syncer = orig })

	WakeRepodata(models.Remote{Name: "l", RepoType: models.RepoTypeLocal, PackageType: models.PackageRPM})
	WakeRepodata(models.Remote{Name: "u", PackageType: models.PackageGitHubRPM})
	WakeRepodata(models.Remote{Name: "g", PackageType: models.PackageGitHubRPM, CacheRepodata: true})
	WakeRepodata(models.Remote{Name: "r", RepoType: models.RepoTypeRemote, PackageType: models.PackageRPM, CacheRepodata: true})

	if got := b.pendingRepos(); !slices.Equal(got, []string{"l"}) {
		t.Fatalf("local builder woken for %v, want [l]", got)
	}
	select {
	case job := <-s.jobs:
		if job.remote.Name != "g" || job.prime {
			t.Fatalf("syncer job %+v, want a plain sync of g", job)
		}
	default:
		t.Fatal("github_rpm syncer not woken")
	}
	select {
	case job := <-s.jobs:
		t.Fatalf("unexpected syncer job for %q", job.remote.Name)
	default:
	}
}
