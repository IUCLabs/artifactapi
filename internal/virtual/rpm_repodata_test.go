package virtual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// vrStore is an in-memory RPMRepodataStore whose claim, like the SQL, is due
// only when the set read is still published, its fingerprint moved or was
// invalidated, and no lease is held.
type vrStore struct {
	mu        sync.Mutex
	virtuals  map[string]models.Virtual
	members   map[string]*provider.RPMRepodataIndex
	set       map[string]*provider.RPMRepodataIndex
	rows      map[string][2]int64
	lease     map[string]string
	claims    int
	publishes int
	released  int
}

func newVRStore(virts ...models.Virtual) *vrStore {
	s := &vrStore{virtuals: map[string]models.Virtual{}, members: map[string]*provider.RPMRepodataIndex{}, set: map[string]*provider.RPMRepodataIndex{}, rows: map[string][2]int64{}, lease: map[string]string{}}
	for _, v := range virts {
		s.virtuals[v.Name] = v
	}
	return s
}

func (s *vrStore) ListVirtuals(context.Context) ([]models.Virtual, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []models.Virtual
	for _, v := range s.virtuals {
		out = append(out, v)
	}
	return out, nil
}

func (s *vrStore) GetVirtual(_ context.Context, name string) (*models.Virtual, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.virtuals[name]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	return &v, nil
}

func (s *vrStore) RPMMetadataFingerprint(_ context.Context, name string) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.rows[name]
	return r[0], r[1], nil
}

func (s *vrStore) RPMRepodata(_ context.Context, name string) (*provider.RPMRepodataIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.members[name]; m != nil {
		cp := *m
		return &cp, nil
	}
	return nil, nil
}

func (s *vrStore) VirtualRPMRepodata(_ context.Context, name string) (*provider.RPMRepodataIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.set[name]; p != nil {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func (s *vrStore) ClaimVirtualRPMRepodataBuild(_ context.Context, name, fp, published, owner string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.set[name]
	var stored string
	if cur != nil {
		stored = cur.Fingerprint
	}
	if s.lease[name] != "" || stored != published || (cur != nil && !cur.Invalidated && cur.Fingerprint == fp) {
		return false, nil
	}
	s.claims++
	s.lease[name] = owner
	return true, nil
}

func (s *vrStore) PublishVirtualRPMRepodata(_ context.Context, name, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease[name] != owner {
		return false, nil
	}
	if old := s.set[name]; old != nil {
		idx.PrevPrimary, idx.PrevFilelists, idx.PrevOther = old.Primary, old.Filelists, old.Other
	}
	s.set[name] = &idx
	s.publishes++
	delete(s.lease, name)
	return true, nil
}

func (s *vrStore) ReleaseVirtualRPMRepodataBuild(_ context.Context, name, owner string, _, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease[name] == owner {
		delete(s.lease, name)
		s.released++
	}
	return nil
}

func (s *vrStore) AbandonVirtualRPMRepodataBuild(_ context.Context, name, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lease[name] == owner {
		delete(s.lease, name)
	}
	return nil
}

func (s *vrStore) InvalidateVirtualRPMRepodata(_ context.Context, name, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.set[name]; p != nil && (hash == p.Repomd || hash == p.Primary || hash == p.Filelists || hash == p.Other) {
		p.Invalidated = true
		return true, nil
	}
	return false, nil
}

func (s *vrStore) InvalidateRPMRepodata(_ context.Context, name, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[name]
	if m == nil || (hash != m.Repomd && hash != m.Primary && hash != m.Filelists && hash != m.Other) {
		return false, nil
	}
	m.Generation = -1
	return true, nil
}

func (s *vrStore) counts() (claims, publishes, released int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claims, s.publishes, s.released
}

func (s *vrStore) setVirtual(v models.Virtual) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.virtuals[v.Name] = v
}

type memBlobs struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (b *memBlobs) Put(_ context.Context, data []byte, _ string) (string, error) {
	sum := sha256.Sum256(data)
	hash := "sha256:" + hex.EncodeToString(sum[:])
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[hash] = bytes.Clone(data)
	return hash, nil
}

func (b *memBlobs) Open(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	data, ok := b.m[hash]
	if !ok {
		return nil, 0, fmt.Errorf("%s: %w", hash, rpm.ErrRepodataBlobMissing)
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

// vrPod is one replica: an engine whose proxied members are served from
// files, bound to a builder over the shared store and blobs.
type vrPod struct {
	t       *testing.T
	store   *vrStore
	blobs   *memBlobs
	e       *Engine
	b       *RPMRepodata
	mu      sync.Mutex
	remotes map[string]*models.Remote
	files   map[string]map[string][]byte
	down    map[string]bool
	gone    map[string]bool
	block   map[string]chan struct{}
	fetches int
}

// sweep runs one sweep and waits for the refreshes it started.
func (p *vrPod) sweep() {
	p.b.sweep(context.Background())
	p.b.wait()
}

func newVRPod(t *testing.T, store *vrStore) *vrPod {
	p := &vrPod{t: t, store: store, blobs: &memBlobs{m: map[string][]byte{}}, remotes: map[string]*models.Remote{}, files: map[string]map[string][]byte{}, down: map[string]bool{}, gone: map[string]bool{}, block: map[string]chan struct{}{}}
	p.e = fakeEngine()
	p.e.getRemote = func(_ context.Context, name string) (*models.Remote, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.gone[name] {
			return nil, pgx.ErrNoRows
		}
		if r := p.remotes[name]; r != nil {
			return r, nil
		}
		return nil, errors.New("no such remote")
	}
	p.e.memberPath = func(_ context.Context, r models.Remote, path string) ([]byte, error) {
		p.mu.Lock()
		block := p.block[r.Name]
		p.mu.Unlock()
		if block != nil {
			<-block
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.fetches++
		if p.down[r.Name] {
			return nil, errors.New("upstream down")
		}
		if body, ok := p.files[r.Name][path]; ok {
			return body, nil
		}
		return nil, fmt.Errorf("%s/%s: %w", r.Name, path, ErrNotFound)
	}
	p.b = NewRPMRepodata(p.e, store, p.blobs)
	p.b.coldWait = 0
	p.b.wakeMember = func(models.Remote) {}
	return p
}

func pkgXML(name, ver string) string {
	return primaryPkgXML(name, ver, name+"-"+ver+"-sum", "Packages/"+name+"-"+ver+".rpm")
}

func repomdFor(primaryGZ []byte, ts int) []byte {
	return []byte(fmt.Sprintf(`<repomd><data type="primary"><location href="repodata/%s-primary.xml.gz"/><timestamp>%d</timestamp></data></repomd>`, sha256Hex(primaryGZ), ts))
}

// proxied adds a remote rpm member serving pkgs from its own route.
func (p *vrPod) proxied(name string, pkgs ...string) {
	gz := gzipDeterministic(primaryXML(pkgs...))
	p.mu.Lock()
	defer p.mu.Unlock()
	p.remotes[name] = &models.Remote{Name: name, RepoType: models.RepoTypeRemote, PackageType: models.PackageRPM, BaseURL: "https://up.example/" + name}
	p.files[name] = map[string][]byte{
		"repodata/repomd.xml":                           repomdFor(gz, 1),
		"repodata/" + sha256Hex(gz) + "-primary.xml.gz": gz,
	}
}

// githubRPM adds a github_rpm member without cache_repodata serving pkgs,
// whose rpm_metadata holds len(pkgs) rows at generation gen.
func (p *vrPod) githubRPM(name string, gen int64, pkgs ...string) {
	p.proxied(name, pkgs...)
	p.mu.Lock()
	p.remotes[name].RepoType, p.remotes[name].PackageType = "", models.PackageGitHubRPM
	p.mu.Unlock()
	p.store.mu.Lock()
	p.store.rows[name] = [2]int64{int64(len(pkgs)), gen}
	p.store.mu.Unlock()
}

func (p *vrPod) setDown(name string, down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down[name] = down
}

func (p *vrPod) memberFetches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fetches
}

// local adds a local rpm member with no published repodata yet.
func (p *vrPod) local(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.remotes[name] = &models.Remote{Name: name, RepoType: models.RepoTypeLocal, PackageType: models.PackageRPM}
}

// publishLocal publishes pkgs as local member name's shared set.
func (p *vrPod) publishLocal(name string, pkgs ...string) {
	p.t.Helper()
	put := func(data []byte) string {
		h, _ := p.blobs.Put(context.Background(), data, "")
		return h
	}
	gz := gzipDeterministic(primaryXML(pkgs...))
	idx := &provider.RPMRepodataIndex{
		Repomd:    put(repomdFor(gz, 2)),
		Primary:   put(gz),
		Filelists: put(gzipDeterministic([]byte(`<filelists packages="0"></filelists>`))),
		Other:     put(gzipDeterministic([]byte(`<otherdata packages="0"></otherdata>`))),
	}
	p.store.mu.Lock()
	p.store.members[name] = idx
	p.store.mu.Unlock()
}

func (p *vrPod) get(virt, path string) *httptest.ResponseRecorder {
	p.t.Helper()
	p.store.mu.Lock()
	v := p.store.virtuals[virt]
	p.store.mu.Unlock()
	rec := httptest.NewRecorder()
	if !p.e.ServeRPM(rec, httptest.NewRequest(http.MethodGet, "/"+path, nil), v, path) {
		p.t.Fatalf("%s: not served", path)
	}
	return rec
}

var primaryHref = regexp.MustCompile(`repodata/[0-9a-f]{64}-primary\.xml\.gz`)

// primary returns the primary href of virt's published repomd and its body.
func (p *vrPod) primary(virt string) (string, string) {
	p.t.Helper()
	md := p.get(virt, "repodata/repomd.xml")
	if md.Code != http.StatusOK {
		p.t.Fatalf("repomd.xml: %d %s", md.Code, md.Body)
	}
	href := primaryHref.FindString(md.Body.String())
	rec := p.get(virt, href)
	if rec.Code != http.StatusOK {
		p.t.Fatalf("%s: %d %s", href, rec.Code, rec.Body)
	}
	return href, string(gunzip(p.t, rec.Body.Bytes()))
}

func rpmVirtual(name string, members ...string) models.Virtual {
	return models.Virtual{Name: name, PackageType: models.PackageRPM, Members: members}
}

func wantLocations(t *testing.T, primary string, want ...string) {
	t.Helper()
	got := regexp.MustCompile(`<location href="([^"]+)"`).FindAllStringSubmatch(primary, -1)
	var hrefs []string
	for _, m := range got {
		hrefs = append(hrefs, m[1])
	}
	if strings.Join(hrefs, " ") != strings.Join(want, " ") {
		t.Fatalf("locations = %v, want %v", hrefs, want)
	}
}

func TestVirtualRPMRepodataColdRequestNeverBuilds(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))

	rec := p.get("v", "repodata/repomd.xml")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("cold repomd = %d Retry-After %q, want a retryable 503", rec.Code, rec.Header().Get("Retry-After"))
	}
	if claims, _, _ := store.counts(); claims != 0 || p.memberFetches() != 0 {
		t.Fatalf("a request built: claims=%d member fetches=%d", claims, p.memberFetches())
	}
	if _, ok := p.b.nextDue(); !ok {
		t.Fatal("a cold request should wake the builder")
	}
}

func TestVirtualRPMRepodataMergesProxiedAndLocalMembers(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))

	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm", "l/Packages/bar-1.rpm")

	p.sweep()
	if claims, publishes, _ := store.counts(); claims != 1 || publishes != 1 {
		t.Fatalf("unchanged members rebuilt: claims=%d publishes=%d", claims, publishes)
	}
}

func TestVirtualRPMRepodataColdStartPublishesReadyMembers(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")

	p.sweep()
	oldHref, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")

	p.publishLocal("l", pkgXML("bar", "1"))
	p.sweep()
	_, primary = p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm", "l/Packages/bar-1.rpm")

	if rec := p.get("v", oldHref); rec.Code != http.StatusOK {
		t.Fatalf("previous set's primary = %d, want it served to clients holding the old repomd", rec.Code)
	}
}

func TestVirtualRPMRepodataNoReadyMemberPublishesNothing(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.setDown("a", true)
	p.local("l")

	p.sweep()
	if claims, _, _ := store.counts(); claims != 0 {
		t.Fatalf("claims=%d, want none with every member cold", claims)
	}
}

func TestVirtualRPMRepodataFailingMemberKeepsLastSet(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))
	p.sweep()

	p.setDown("a", true)
	p.publishLocal("l", pkgXML("bar", "2"))
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm", "l/Packages/bar-1.rpm")
	if claims, _, _ := store.counts(); claims != 1 {
		t.Fatalf("claims=%d, want no rebuild while a member that fed the set is down", claims)
	}

	p.setDown("a", false)
	p.sweep()
	_, primary = p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm", "l/Packages/bar-2.rpm")
}

func TestVirtualRPMRepodataMemberFailingMidBuildKeepsLastSet(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.sweep()

	p.proxied("a", pkgXML("foo", "2"))
	p.mu.Lock()
	for path := range p.files["a"] {
		if path != "repodata/repomd.xml" {
			delete(p.files["a"], path)
		}
	}
	p.mu.Unlock()
	p.sweep()
	if _, publishes, released := store.counts(); publishes != 1 || released != 1 {
		t.Fatalf("publishes=%d released=%d, want the failed build released with the set kept", publishes, released)
	}
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")
}

func TestVirtualRPMRepodataMemberOrderIsPriority(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "b"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.proxied("b", pkgXML("foo", "1"))
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")

	store.setVirtual(rpmVirtual("v", "b", "a"))
	p.sweep()
	_, primary = p.primary("v")
	wantLocations(t, primary, "b/Packages/foo-1.rpm")
}

func TestVirtualRPMRepodataReplicasShareOneBuild(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p1, p2 := newVRPod(t, store), newVRPod(t, store)
	p2.blobs = p1.blobs
	p2.b.blobs, p2.b.cache = p1.b.blobs, p1.b.cache
	for _, p := range []*vrPod{p1, p2} {
		p.proxied("a", pkgXML("foo", "1"))
	}
	p1.sweep()
	p2.sweep()
	if claims, _, _ := store.counts(); claims != 1 {
		t.Fatalf("claims=%d, want one build across replicas", claims)
	}
	_, primary := p2.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")
}

func TestVirtualRPMRepodataWakeBuildsInBackground(t *testing.T) {
	store := newVRStore()
	p := newVRPod(t, store)
	p.b.every, p.b.debounce = time.Hour, time.Millisecond
	p.proxied("a", pkgXML("foo", "1"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.b.Run(ctx) }()
	defer func() { cancel(); <-done }()

	store.setVirtual(rpmVirtual("v", "a"))
	if rec := p.get("v", "repodata/repomd.xml"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("cold repomd = %d, want 503", rec.Code)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if rec := p.get("v", "repodata/repomd.xml"); rec.Code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the woken builder never published")
		}
	}
}

func TestVirtualRPMRepodataLostSince(t *testing.T) {
	snap := rpmSnapshot{{name: "a", state: "s1"}, {name: "b"}, {name: "c"}}
	fed := rpmSnapshot{{name: "a", state: "s0"}, {name: "b", state: "s0"}, {name: "d", state: "s0"}}.fingerprint()
	for _, tc := range []struct {
		name string
		pub  *provider.RPMRepodataIndex
		want []string
	}{
		{"unbuilt", nil, nil},
		{"fed", &provider.RPMRepodataIndex{Fingerprint: fed}, []string{"b"}},
		{"invalidated", &provider.RPMRepodataIndex{Fingerprint: fed, Invalidated: true}, []string{"b"}},
		{"empty", &provider.RPMRepodataIndex{}, []string{"b", "c"}},
		{"older version", &provider.RPMRepodataIndex{Fingerprint: "v0\ns0 a\n"}, []string{"b", "c"}},
		{"cold start", &provider.RPMRepodataIndex{Fingerprint: rpmSnapshot{{name: "a", state: "s0"}, {name: "b"}}.fingerprint()}, nil},
	} {
		if got := snap.lostSince(tc.pub); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: lost %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestVirtualRPMRepodataMemberPublishWakesWithoutSweep drives a member publish
// through the hook Run registers, and checks Run unregisters it on stop.
func TestVirtualRPMRepodataMemberPublishWakesWithoutSweep(t *testing.T) {
	var mu sync.Mutex
	var hook func(string)
	var unregistered bool
	orig := onPublish
	onPublish = func(f func(string)) func() {
		mu.Lock()
		defer mu.Unlock()
		hook = f
		return func() {
			mu.Lock()
			defer mu.Unlock()
			unregistered = true
		}
	}
	t.Cleanup(func() { onPublish = orig })

	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.b.every, p.b.debounce = time.Hour, time.Millisecond
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.b.Run(ctx) }()

	awaitVirtualPrimary(t, p, "l/Packages/bar-1.rpm")
	p.publishLocal("l", pkgXML("bar", "2"))
	mu.Lock()
	published := hook
	mu.Unlock()
	if published == nil {
		t.Fatal("Run registered no publish hook")
	}
	published("l")
	awaitVirtualPrimary(t, p, "l/Packages/bar-2.rpm")

	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if !unregistered {
		t.Fatal("Run left its publish hook registered after stopping")
	}
}

func TestVirtualRPMRepodataMemberPublishedIsWaitedFor(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "l"))
	p := newVRPod(t, store)
	p.b.debounce = time.Hour
	p.b.MemberPublished(context.Background(), "l")
	p.b.wait()
	if _, ok := p.b.nextDue(); !ok {
		t.Fatal("wait returned before the member publish woke its virtual")
	}
}

func TestVirtualRPMRepodataMemberPublishedAfterStopIsDropped(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "l"))
	p := newVRPod(t, store)
	p.b.every, p.b.debounce = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.b.Run(ctx) }()
	cancel()
	<-done

	p.b.MemberPublished(context.Background(), "l")
	p.b.wait()
	if _, ok := p.b.nextDue(); ok {
		t.Fatal("a member publish after Run stopped still woke a virtual")
	}
}

// TestVirtualRPMRepodataInvalidatedKeepsFedMembers checks invalidation keeps
// the record of who fed the set: with a feeding member down the set is kept,
// and it rebuilds once that member is back.
func TestVirtualRPMRepodataInvalidatedKeepsFedMembers(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "b"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.proxied("b", pkgXML("bar", "1"))
	p.sweep()
	before, _ := store.VirtualRPMRepodata(context.Background(), "v")

	if ok, _ := store.InvalidateVirtualRPMRepodata(context.Background(), "v", before.Primary); !ok {
		t.Fatal("invalidate by the current primary failed")
	}
	p.setDown("a", true)
	p.sweep()
	after, _ := store.VirtualRPMRepodata(context.Background(), "v")
	if claims, publishes, _ := store.counts(); claims != 1 || publishes != 1 || after.Primary != before.Primary || after.Fingerprint != before.Fingerprint {
		t.Fatalf("claims=%d publishes=%d; set changed while a member that fed it is down", claims, publishes)
	}
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm", "b/Packages/bar-1.rpm")

	p.setDown("a", false)
	p.sweep()
	rebuilt, _ := store.VirtualRPMRepodata(context.Background(), "v")
	if claims, _, _ := store.counts(); claims != 2 || rebuilt.Invalidated {
		t.Fatalf("claims=%d invalidated=%v, want the invalidated set rebuilt once all members are ready", claims, rebuilt.Invalidated)
	}
}

// TestVirtualRPMRepodataUnreadableFingerprintKeepsSet checks a set published
// under another fingerprint version is not shrunk while any member is down.
func TestVirtualRPMRepodataUnreadableFingerprintKeepsSet(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "b"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.proxied("b", pkgXML("bar", "1"))
	p.sweep()
	store.mu.Lock()
	store.set["v"].Fingerprint = "v0\nold a\nold b\n"
	store.mu.Unlock()

	p.setDown("a", true)
	p.sweep()
	if claims, _, _ := store.counts(); claims != 1 {
		t.Fatalf("claims=%d, want the set kept while a member is down", claims)
	}
	p.setDown("a", false)
	p.sweep()
	if claims, _, _ := store.counts(); claims != 2 {
		t.Fatalf("claims=%d, want a rebuild under the current version once all members are ready", claims)
	}
}

// raceStore publishes another replica's set right after refresh reads the
// published one, before its claim.
type raceStore struct {
	*vrStore
	once sync.Once
}

func (s *raceStore) VirtualRPMRepodata(ctx context.Context, name string) (*provider.RPMRepodataIndex, error) {
	cur, err := s.vrStore.VirtualRPMRepodata(ctx, name)
	s.once.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.set[name] = &provider.RPMRepodataIndex{Fingerprint: "newer", Repomd: "sha256:newer"}
	})
	return cur, err
}

func TestVirtualRPMRepodataClaimRequiresSetItJudged(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.b.store = &raceStore{vrStore: store}

	p.sweep()
	if claims, _, _ := store.counts(); claims != 0 {
		t.Fatalf("claims=%d, want none over a set published after refresh read", claims)
	}
	if got, _ := store.VirtualRPMRepodata(context.Background(), "v"); got.Fingerprint != "newer" {
		t.Fatalf("fingerprint = %q, want the newer set kept", got.Fingerprint)
	}
}

func TestVirtualRPMRepodataDeletedVirtualWakeIsSilent(t *testing.T) {
	var logs bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })
	store := newVRStore()
	p := newVRPod(t, store)
	p.b.debounce = 0
	p.b.Wake("gone")
	p.b.drainDue(context.Background())
	p.b.wait()
	if claims, _, _ := store.counts(); claims != 0 || logs.Len() != 0 {
		t.Fatalf("claims=%d logs=%q for a deleted virtual's wake", claims, logs.String())
	}
}

func awaitVirtualPrimary(t *testing.T, p *vrPod, href string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if p.get("v", "repodata/repomd.xml").Code != http.StatusOK {
			continue
		}
		if _, primary := p.primary("v"); strings.Contains(primary, `"`+href+`"`) {
			return
		}
	}
	t.Fatalf("virtual never served %s", href)
}

func TestVirtualRPMRepodataGoneMemberDropsOut(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))
	p.sweep()

	p.mu.Lock()
	p.gone["l"] = true
	p.mu.Unlock()
	p.proxied("a", pkgXML("foo", "2"))
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-2.rpm")
}

func TestVirtualRPMRepodataSlowVirtualDoesNotBlockOthers(t *testing.T) {
	store := newVRStore(rpmVirtual("slow", "s"), rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("s", pkgXML("baz", "1"))
	p.proxied("a", pkgXML("foo", "1"))
	release := make(chan struct{})
	p.mu.Lock()
	p.block["s"] = release
	p.mu.Unlock()

	p.b.sweep(context.Background())
	awaitVirtualPrimary(t, p, "a/Packages/foo-1.rpm")
	close(release)
	p.b.wait()
}

func TestVirtualRPMRepodataWakeDuringRefreshRunsAgain(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	release := make(chan struct{})
	p.mu.Lock()
	p.block["a"] = release
	p.mu.Unlock()

	p.b.sweep(context.Background())
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		p.b.mu.Lock()
		running := p.b.running["v"]
		p.b.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh never started")
		}
	}
	p.b.sweep(context.Background())
	p.b.mu.Lock()
	swept := p.b.again["v"]
	p.b.mu.Unlock()
	if swept {
		t.Fatal("a sweep finding the refresh running queued another")
	}
	p.b.debounce = 0
	p.b.Wake("v")
	p.b.drainDue(context.Background())
	close(release)
	p.b.wait()
	if _, ok := p.b.nextDue(); !ok {
		t.Fatal("a wake mid-run was dropped instead of woken again")
	}
}

// memberReadStore reports each member set read, so a test can act between a
// refresh's snapshot of one member and the rest of it.
type memberReadStore struct {
	*vrStore
	read chan string
}

func (s *memberReadStore) RPMRepodata(ctx context.Context, name string) (*provider.RPMRepodataIndex, error) {
	idx, err := s.vrStore.RPMRepodata(ctx, name)
	s.read <- name
	return idx, err
}

// TestVirtualRPMRepodataStaleSnapshotNeverReplacesNewerSet has replica 1
// snapshot its members, replica 2 publish a newer set meanwhile, and checks
// replica 1's older snapshot never replaces it.
func TestVirtualRPMRepodataStaleSnapshotNeverReplacesNewerSet(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "l", "s"))
	p1, p2 := newVRPod(t, store), newVRPod(t, store)
	p2.blobs = p1.blobs
	p2.b.blobs, p2.b.cache = p1.b.blobs, p1.b.cache
	for _, p := range []*vrPod{p1, p2} {
		p.local("l")
		p.proxied("s", pkgXML("baz", "1"))
	}
	p1.publishLocal("l", pkgXML("bar", "1"))
	p1.sweep()

	reads := &memberReadStore{vrStore: store, read: make(chan string, 1)}
	p1.b.store = reads
	release := make(chan struct{})
	p1.mu.Lock()
	p1.block["s"] = release
	p1.mu.Unlock()
	p1.b.sweep(context.Background())
	if got := <-reads.read; got != "l" {
		t.Fatalf("read member %q, want l", got)
	}

	p1.publishLocal("l", pkgXML("bar", "2"))
	p2.sweep()
	_, primary := p2.primary("v")
	wantLocations(t, primary, "l/Packages/bar-2.rpm", "s/Packages/baz-1.rpm")
	close(release)
	p1.b.wait()
	_, primary = p2.primary("v")
	wantLocations(t, primary, "l/Packages/bar-2.rpm", "s/Packages/baz-1.rpm")
}

func TestVirtualRPMRepodataMetadataMemberSnapshotsWithoutFetching(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "g"))
	p := newVRPod(t, store)
	p.githubRPM("g", 1, pkgXML("foo", "1"))
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "g/Packages/foo-1.rpm")

	fetches := p.memberFetches()
	p.sweep()
	if got := p.memberFetches(); got != fetches {
		t.Fatalf("member fetches %d -> %d, want an unchanged generation read without fetching", fetches, got)
	}

	p.githubRPM("g", 2, pkgXML("foo", "2"))
	p.sweep()
	_, primary = p.primary("v")
	wantLocations(t, primary, "g/Packages/foo-2.rpm")
}

func TestVirtualRPMRepodataUnsyncedMetadataMemberNotReady(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "g"))
	p := newVRPod(t, store)
	p.githubRPM("g", 0)
	p.sweep()
	if claims, _, _ := store.counts(); claims != 0 || p.memberFetches() != 0 {
		t.Fatalf("claims=%d fetches=%d, want nothing built before the first sync", claims, p.memberFetches())
	}
}

// TestVirtualRPMRepodataInvalidatedMemberNotReady checks a shared member whose
// own set is invalidated, and whose blob is gone, does not block a cold-start
// publish from the healthy members.
func TestVirtualRPMRepodataInvalidatedMemberNotReady(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a", "l"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))
	store.mu.Lock()
	idx := store.members["l"]
	idx.Generation = -1
	store.mu.Unlock()
	p.blobs.mu.Lock()
	delete(p.blobs.m, idx.Primary)
	p.blobs.mu.Unlock()

	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")
	if _, _, released := store.counts(); released != 0 {
		t.Fatalf("released=%d, want no failed build", released)
	}
}

// TestVirtualRPMRepodataMissingMemberBlobRebuildsMember has a shared member's
// published blob vanish, and checks the virtual invalidates the member so its
// builder republishes, which wakes the virtual, with no request to the member.
func TestVirtualRPMRepodataMissingMemberBlobRebuildsMember(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "l"))
	p := newVRPod(t, store)
	p.b.every, p.b.debounce = time.Hour, time.Millisecond
	p.local("l")
	p.publishLocal("l", pkgXML("bar", "1"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); p.b.Run(ctx) }()
	defer func() { cancel(); <-done }()
	awaitVirtualPrimary(t, p, "l/Packages/bar-1.rpm")

	p.b.wakeMember = func(r models.Remote) {
		store.mu.Lock()
		invalidated := store.members[r.Name].Generation < 0
		store.mu.Unlock()
		if !invalidated {
			t.Errorf("member %s woken without being invalidated", r.Name)
			return
		}
		go func() {
			p.publishLocal(r.Name, pkgXML("bar", "2"))
			p.b.MemberPublished(ctx, r.Name)
		}()
	}
	p.publishLocal("l", pkgXML("bar", "2"))
	store.mu.Lock()
	primary := store.members["l"].Primary
	store.mu.Unlock()
	p.blobs.mu.Lock()
	delete(p.blobs.m, primary)
	p.blobs.mu.Unlock()
	p.b.MemberPublished(ctx, "l")

	awaitVirtualPrimary(t, p, "l/Packages/bar-2.rpm")
}

func TestVirtualRPMRepodataEmptySyncedMetadataMemberIsReady(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "g"))
	p := newVRPod(t, store)
	p.githubRPM("g", 3)
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary)
	if got := p.memberFetches(); got != 0 {
		t.Fatalf("member fetches = %d, want an empty member merged without fetching", got)
	}

	store.setVirtual(rpmVirtual("v", "g", "a"))
	p.proxied("a", pkgXML("foo", "1"))
	p.sweep()
	_, primary = p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")
}

func TestVirtualRPMRepodataProxiedMemberWithCacheRepodataIsNotShared(t *testing.T) {
	store := newVRStore(rpmVirtual("v", "a"))
	p := newVRPod(t, store)
	p.proxied("a", pkgXML("foo", "1"))
	p.mu.Lock()
	p.remotes["a"].CacheRepodata = true
	p.mu.Unlock()
	p.sweep()
	_, primary := p.primary("v")
	wantLocations(t, primary, "a/Packages/foo-1.rpm")
}
