package rpm

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

// localStore is an in-memory LocalRepodataStore over several repos whose claim
// mirrors the SQL for local rpm repos: due when the stored fingerprint differs
// from rpm_metadata's, even with no rows, while no live lease is held and any
// failure backoff has passed.
type localStore struct {
	mu       sync.Mutex
	locals   []string
	nextID   int64
	rows     map[string]map[string]localRow
	sets     map[string]*localSet
	lists    int
	listGate chan struct{}
	readErr  error
}

type localRow struct {
	id   int64
	meta provider.RPMMetadata
}

type localSet struct {
	pub     *provider.RPMRepodataIndex
	owner   string
	exp     time.Time
	retryAt time.Time
	builds  int
}

func newLocalStore(locals ...string) *localStore {
	return &localStore{locals: locals, rows: map[string]map[string]localRow{}, sets: map[string]*localSet{}}
}

func (s *localStore) ListLocalRPMRepos(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.locals), nil
}

func (s *localStore) InsertRPMMetadata(_ context.Context, m *provider.RPMMetadata) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows[m.RepoName] == nil {
		s.rows[m.RepoName] = map[string]localRow{}
	}
	if _, ok := s.rows[m.RepoName][m.FilePath]; ok {
		return nil
	}
	s.nextID++
	s.rows[m.RepoName][m.FilePath] = localRow{id: s.nextID, meta: *m}
	return nil
}

func (s *localStore) InsertDebMetadata(context.Context, *provider.DebMetadata) error { return nil }

func (s *localStore) DeleteRPMMetadata(_ context.Context, repo, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows[repo], path)
	return nil
}

func (s *localStore) DeleteDebMetadata(context.Context, string, string) error { return nil }

func (s *localStore) ListRPMMetadataEntries(_ context.Context, repo string) ([]provider.RPMMetadata, error) {
	s.mu.Lock()
	s.lists++
	gate := s.listGate
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []provider.RPMMetadata
	for _, r := range s.rows[repo] {
		out = append(out, r.meta)
	}
	slices.SortFunc(out, func(a, b provider.RPMMetadata) int { return strings.Compare(a.FilePath, b.FilePath) })
	return out, nil
}

func (s *localStore) ListFilesByPrefix(context.Context, string, string) ([]provider.FileEntry, error) {
	return nil, nil
}

func (s *localStore) ListPackages(context.Context, string) ([]string, error) { return nil, nil }

func (s *localStore) fingerprintLocked(repo string) (int64, int64) {
	var maxID int64
	for _, r := range s.rows[repo] {
		maxID = max(maxID, r.id)
	}
	return int64(len(s.rows[repo])), maxID
}

func (s *localStore) RPMMetadataFingerprint(_ context.Context, repo string) (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, m := s.fingerprintLocked(repo)
	return c, m, nil
}

func (s *localStore) RPMRepodata(_ context.Context, repo string) (*provider.RPMRepodataIndex, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readErr != nil {
		return nil, s.readErr
	}
	if set := s.sets[repo]; set != nil && set.pub != nil {
		cp := *set.pub
		return &cp, nil
	}
	return nil, nil
}

func (s *localStore) ClaimRPMRepodataBuild(_ context.Context, repo, owner string, lease time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.locals, repo) {
		return false, nil
	}
	set := s.sets[repo]
	if set == nil {
		set = &localSet{}
		s.sets[repo] = set
	}
	if set.owner != "" && time.Now().Before(set.exp) || time.Now().Before(set.retryAt) {
		return false, nil
	}
	c, m := s.fingerprintLocked(repo)
	if set.pub != nil && set.pub.Count == c && set.pub.MaxID == m {
		return false, nil
	}
	set.owner, set.exp = owner, time.Now().Add(lease)
	return true, nil
}

func (s *localStore) PublishRPMRepodata(_ context.Context, repo, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.sets[repo]
	if set == nil || set.owner != owner {
		return false, nil
	}
	if old := set.pub; old != nil {
		idx.PrevPrimary, idx.PrevFilelists, idx.PrevOther = old.Primary, old.Filelists, old.Other
	}
	set.pub, set.owner, set.retryAt = &idx, "", time.Time{}
	set.builds++
	return true, nil
}

func (s *localStore) AbandonRPMRepodataBuild(_ context.Context, repo, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if set := s.sets[repo]; set != nil && set.owner == owner {
		set.owner = ""
	}
	return nil
}

func (s *localStore) ReleaseRPMRepodataBuild(_ context.Context, repo, owner string, backoff, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if set := s.sets[repo]; set != nil && set.owner == owner {
		set.owner, set.retryAt = "", time.Now().Add(backoff)
	}
	return nil
}

func (s *localStore) InvalidateRPMRepodata(_ context.Context, repo, hash string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.sets[repo]
	if set == nil || set.pub == nil || !slices.Contains([]string{set.pub.Repomd, set.pub.Primary, set.pub.Filelists, set.pub.Other}, hash) {
		return false, nil
	}
	set.pub.Count, set.pub.MaxID = -1, -1
	return true, nil
}

func (s *localStore) builds(repo string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if set := s.sets[repo]; set != nil {
		return set.builds
	}
	return 0
}

func (s *localStore) listCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

const localRepo = "local-rpm"

// localPod is one replica: a builder and the rpm provider bound to it.
func localPod(store *localStore, blobs RepodataBlobs) (*LocalRepodata, *Provider) {
	b := newLocalRepodata(store, blobs)
	b.coldWait = 0
	return b, &Provider{local: b}
}

func localServe(t *testing.T, p *Provider, store *localStore, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	if !p.ServeLocalIndex(rec, httptest.NewRequest(http.MethodGet, "/"+path, nil), store, localRepo, path) {
		t.Fatalf("%s not handled", path)
	}
	return rec
}

func localGet(t *testing.T, p *Provider, store *localStore, path string) []byte {
	t.Helper()
	rec := localServe(t, p, store, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: code %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

// localAll fetches repomd and every file it references, keyed by kind.
func localAll(t *testing.T, p *Provider, store *localStore) map[string]string {
	t.Helper()
	repomd := localGet(t, p, store, "repodata/repomd.xml")
	out := map[string]string{"repomd": string(repomd)}
	for kind, path := range repomdHrefs(t, repomd) {
		out[kind] = string(localGet(t, p, store, path))
	}
	return out
}

func localPrimary(t *testing.T, p *Provider, store *localStore) string {
	t.Helper()
	return gunzip(t, []byte(localAll(t, p, store)["primary"]))
}

func addLocalPkg(t *testing.T, store *localStore, repo, name string) {
	t.Helper()
	if err := store.InsertRPMMetadata(context.Background(), &provider.RPMMetadata{
		RepoName: repo, FilePath: "Packages/" + name + "-1-1.noarch.rpm", ContentHash: "sha256:" + name,
		Name: name, Version: "1", Release: "1", Arch: "noarch",
	}); err != nil {
		t.Fatal(err)
	}
}

// runPod runs a builder until the test ends.
func runPod(t *testing.T, b *LocalRepodata) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func TestLocalRepodataNewPodServesWithoutBuilding(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	addLocalPkg(t, store, localRepo, "alpha")
	builder, _ := localPod(store, blobs)
	builder.sweep(context.Background())
	lists := store.listCount()

	_, fresh := localPod(store, blobs)
	got := localAll(t, fresh, store)

	if l := store.listCount(); l != lists {
		t.Fatalf("a new pod read rpm_metadata %d times to serve", l-lists)
	}
	metas, _ := store.ListRPMMetadataEntries(context.Background(), localRepo)
	want := buildRepodata(metas)
	for kind, body := range map[string][]byte{
		"repomd": want.repomd, "primary": want.primary, "filelists": want.filelists, "other": want.other,
	} {
		if got[kind] != string(body) {
			t.Errorf("%s differs from a direct build", kind)
		}
	}
}

func TestLocalRepodataUploadAndDeleteWakeRebuild(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	b, p := localPod(store, blobs)
	b.every = time.Hour
	runPod(t, b)
	waitFor(t, func() bool { return store.builds(localRepo) == 1 })

	const path = "Packages/e2e-testpkg-1.0-1.noarch.rpm"
	p.AfterUpload(context.Background(), localRepo, path, "sha256:x",
		fakeBlobReader{data: testsupport.MinimalRPM("e2e-testpkg", "1.0", "1", "noarch")}, store)
	waitFor(t, func() bool { return store.builds(localRepo) == 2 })
	if primary := localPrimary(t, p, store); !strings.Contains(primary, "<name>e2e-testpkg</name>") {
		t.Fatalf("uploaded package missing from rebuilt primary: %s", primary)
	}

	if err := p.AfterDelete(context.Background(), localRepo, path, store); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return store.builds(localRepo) == 3 })
	if primary := localPrimary(t, p, store); strings.Contains(primary, "e2e-testpkg") {
		t.Fatalf("deleted package still in rebuilt primary: %s", primary)
	}
}

// TestLocalRepodataSweepCatchesMissedWake covers a change whose wake was lost
// (another pod's upload, a full queue): the periodic sweep still rebuilds it.
func TestLocalRepodataSweepCatchesMissedWake(t *testing.T) {
	store, blobs := newLocalStore(localRepo, "other-rpm"), newMemBlobs()
	b, p := localPod(store, blobs)
	b.sweep(context.Background())
	if store.builds(localRepo) != 1 || store.builds("other-rpm") != 1 {
		t.Fatal("boot sweep did not build every local repo")
	}

	addLocalPkg(t, store, localRepo, "beta")
	b.sweep(context.Background())
	if n := store.builds(localRepo); n != 2 {
		t.Fatalf("builds after a change = %d, want 2", n)
	}
	if n := store.builds("other-rpm"); n != 1 {
		t.Fatalf("unchanged repo rebuilt: builds = %d", n)
	}
	if !strings.Contains(localPrimary(t, p, store), "<name>beta</name>") {
		t.Fatal("sweep rebuild missing new package")
	}
}

func TestLocalRepodataRequestNeverBuilds(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	addLocalPkg(t, store, localRepo, "alpha")
	b, p := localPod(store, blobs)
	b.sweep(context.Background())
	before := localAll(t, p, store)
	lists := store.listCount()

	addLocalPkg(t, store, localRepo, "beta")
	if after := localAll(t, p, store); after["repomd"] != before["repomd"] {
		t.Fatal("request path rebuilt repodata")
	}
	if l := store.listCount(); l != lists {
		t.Fatalf("request path read rpm_metadata %d times", l-lists)
	}
	if len(b.wake) != 0 {
		t.Fatal("a request for a published repo woke the builder")
	}
}

func TestLocalRepodataEmptyRepoServesValidIndex(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	b, p := localPod(store, blobs)
	b.sweep(context.Background())

	got := localAll(t, p, store)
	var doc repomdDoc
	if err := xml.Unmarshal([]byte(got["repomd"]), &doc); err != nil {
		t.Fatalf("parse repomd: %v", err)
	}
	if len(doc.Data) != 3 {
		t.Fatalf("repomd data entries = %d, want 3", len(doc.Data))
	}
	for _, d := range doc.Data {
		if sum := sha256Hex([]byte(got[d.Type])); sum != d.Checksum.Value {
			t.Errorf("%s checksum %s, repomd says %s", d.Type, sum, d.Checksum.Value)
		}
	}
	if primary := gunzip(t, []byte(got["primary"])); !strings.Contains(primary, `packages="0"`) {
		t.Fatalf("empty repo primary: %s", primary)
	}
}

func TestLocalRepodataColdStart(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	b, p := localPod(store, blobs)

	rec := localServe(t, p, store, "repodata/repomd.xml")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("cold code %d Retry-After %q, want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	if store.listCount() != 0 || store.builds(localRepo) != 0 {
		t.Fatal("cold request built repodata")
	}
	if name := <-b.wake; name != localRepo {
		t.Fatalf("cold request woke %q", name)
	}

	b.coldWait = 10 * time.Second
	b.every = time.Hour
	runPod(t, b)
	localGet(t, p, store, "repodata/repomd.xml")
}

func TestLocalRepodataLeaseAllowsOneBuilder(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	a, _ := localPod(store, blobs)
	other, _ := localPod(store, blobs)
	gate := make(chan struct{})
	store.listGate = gate
	done := make(chan struct{})
	go func() {
		a.sweep(context.Background())
		close(done)
	}()
	waitFor(t, func() bool { return store.listCount() == 1 })

	other.sweep(context.Background())
	if l := store.listCount(); l != 1 {
		t.Fatalf("second pod built while the lease was held: lists=%d", l)
	}
	close(gate)
	<-done
	if n := store.builds(localRepo); n != 1 {
		t.Fatalf("builds = %d, want 1", n)
	}
}

func TestLocalRepodataMissingBlobInvalidatesAndWakes(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	addLocalPkg(t, store, localRepo, "alpha")
	b, p := localPod(store, blobs)
	b.sweep(context.Background())
	blobs.drop()

	if rec := localServe(t, p, store, "repodata/repomd.xml"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing blob code %d, want 503", rec.Code)
	}
	b.refresh(context.Background(), <-b.wake)
	localAll(t, p, store)
}

func TestLocalRepodataFailedBuildKeepsPrevious(t *testing.T) {
	store, blobs := newLocalStore(localRepo), newMemBlobs()
	addLocalPkg(t, store, localRepo, "alpha")
	b, p := localPod(store, blobs)
	b.sweep(context.Background())
	before := localGet(t, p, store, "repodata/repomd.xml")

	addLocalPkg(t, store, localRepo, "beta")
	blobs.putErr = errors.New("s3 down")
	b.sweep(context.Background())
	if after := localGet(t, p, store, "repodata/repomd.xml"); string(after) != string(before) {
		t.Fatal("failed build replaced the published set")
	}
}

// TestLocalRepodataUnwiredBuildsPerRequest keeps a Provider with no builder,
// as in unit tests and tools, generating repodata from rows on each request.
func TestLocalRepodataUnwiredBuildsPerRequest(t *testing.T) {
	store := newLocalStore(localRepo)
	addLocalPkg(t, store, localRepo, "alpha")
	p := &Provider{}
	if primary := localPrimary(t, p, store); !strings.Contains(primary, "<name>alpha</name>") {
		t.Fatalf("per-request primary: %s", primary)
	}
	if store.listCount() == 0 {
		t.Fatal("unwired provider did not read rows")
	}
	p.local.Wake(localRepo)
}
