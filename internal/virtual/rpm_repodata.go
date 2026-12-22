package virtual

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const (
	rpmRepodataEvery = 30 * time.Second
	rpmColdWait      = 5 * time.Second
	rpmWakeDebounce  = 1500 * time.Millisecond
	rpmServeTimeout  = 30 * time.Second
	// rpmMemberRepomdTimeout lets a slow member mark only itself not ready.
	rpmMemberRepomdTimeout = 20 * time.Second
	// rpmMemberFetchTimeout leaves the build's 4 minutes room for the merge.
	rpmMemberFetchTimeout = 3 * time.Minute
	// rpmBuildWorkers bounds concurrent refreshes so one slow virtual never
	// holds up the rest.
	rpmBuildWorkers = 4
	rpmDBTimeout    = 10 * time.Second
	// rpmFingerprintVersion must be bumped whenever MergeRPM's output changes.
	rpmFingerprintVersion = "v1"
	rpmMemberNotReady     = "-"
)

// RPMRepodataStore is what the virtual rpm repodata builder reads and records.
// *database.DB satisfies it.
type RPMRepodataStore interface {
	ListVirtuals(ctx context.Context) ([]models.Virtual, error)
	GetVirtual(ctx context.Context, name string) (*models.Virtual, error)
	RPMMetadataFingerprint(ctx context.Context, repoName string) (count, generation int64, err error)
	RPMRepodata(ctx context.Context, remoteName string) (*provider.RPMRepodataIndex, error)
	InvalidateRPMRepodata(ctx context.Context, remoteName, hash string) (bool, error)
	VirtualRPMRepodata(ctx context.Context, virtualName string) (*provider.RPMRepodataIndex, error)
	ClaimVirtualRPMRepodataBuild(ctx context.Context, virtualName, fingerprint, published, owner string, lease time.Duration) (bool, error)
	PublishVirtualRPMRepodata(ctx context.Context, virtualName, owner string, idx provider.RPMRepodataIndex) (bool, error)
	ReleaseVirtualRPMRepodataBuild(ctx context.Context, virtualName, owner string, backoff, maxBackoff time.Duration) error
	AbandonVirtualRPMRepodataBuild(ctx context.Context, virtualName, owner string) error
	InvalidateVirtualRPMRepodata(ctx context.Context, virtualName, hash string) (bool, error)
}

// virtualSets adapts a store's virtual_rpm_repodata rows to rpm.RepodataSets.
// Its claim holds only while the stored set is still published, the one
// refresh judged.
type virtualSets struct {
	s         RPMRepodataStore
	published string
}

var _ rpm.RepodataSets = virtualSets{}

func (v virtualSets) RPMRepodata(ctx context.Context, name string) (*provider.RPMRepodataIndex, error) {
	return v.s.VirtualRPMRepodata(ctx, name)
}

func (v virtualSets) ClaimRPMRepodataBuild(ctx context.Context, name, fingerprint, owner string, lease time.Duration) (bool, error) {
	return v.s.ClaimVirtualRPMRepodataBuild(ctx, name, fingerprint, v.published, owner, lease)
}

func (v virtualSets) PublishRPMRepodata(ctx context.Context, name, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	return v.s.PublishVirtualRPMRepodata(ctx, name, owner, idx)
}

func (v virtualSets) ReleaseRPMRepodataBuild(ctx context.Context, name, owner string, backoff, maxBackoff time.Duration) error {
	return v.s.ReleaseVirtualRPMRepodataBuild(ctx, name, owner, backoff, maxBackoff)
}

func (v virtualSets) AbandonRPMRepodataBuild(ctx context.Context, name, owner string) error {
	return v.s.AbandonVirtualRPMRepodataBuild(ctx, name, owner)
}

func (v virtualSets) InvalidateRPMRepodata(ctx context.Context, name, hash string) (bool, error) {
	return v.s.InvalidateVirtualRPMRepodata(ctx, name, hash)
}

// onPublish is swapped by tests to observe Run's registration.
var onPublish = rpm.OnPublish

// RPMRepodata keeps every rpm virtual's merged repodata in the shared cache.
// Each replica runs one; requests only ever read the published set.
type RPMRepodata struct {
	engine   *Engine
	store    RPMRepodataStore
	blobs    rpm.RepodataBlobs
	cache    *rpm.RepodataCache
	every    time.Duration
	coldWait time.Duration
	debounce time.Duration
	// wakeMember asks a shared member's own builder to rebuild it.
	wakeMember func(models.Remote)

	mu      sync.Mutex
	pending map[string]time.Time
	signal  chan struct{}
	// running marks virtuals being refreshed; again those woken meanwhile.
	running map[string]bool
	again   map[string]bool
	slots   chan struct{}
	stopped bool
	wg      sync.WaitGroup
}

// NewRPMRepodata builds the rpm virtual repodata builder and binds it to e, so
// e serves rpm virtuals' repodata from the shared cache.
func NewRPMRepodata(e *Engine, store RPMRepodataStore, blobs rpm.RepodataBlobs) *RPMRepodata {
	b := &RPMRepodata{
		engine:     e,
		store:      store,
		blobs:      blobs,
		cache:      rpm.NewRepodataCache(blobs, rpm.LeaseOwner()),
		every:      rpmRepodataEvery,
		coldWait:   rpmColdWait,
		debounce:   rpmWakeDebounce,
		wakeMember: rpm.WakeRepodata,
		pending:    map[string]time.Time{},
		signal:     make(chan struct{}, 1),
		running:    map[string]bool{},
		again:      map[string]bool{},
		slots:      make(chan struct{}, rpmBuildWorkers),
	}
	e.rpmRepodata = b
	return b
}

// Run sweeps every rpm virtual at boot and then every interval, and builds
// woken virtuals once their debounce passes, until ctx is canceled. It also
// wakes the virtuals over any member whose shared repodata publishes here.
func (b *RPMRepodata) Run(ctx context.Context) {
	slog.Info("rpm virtual repodata builder started", "every", b.every)
	unregister := onPublish(func(repo string) { b.MemberPublished(ctx, repo) })
	defer func() {
		unregister()
		b.mu.Lock()
		b.stopped = true
		b.mu.Unlock()
		b.wg.Wait()
	}()
	b.sweep(ctx)
	ticker := time.NewTicker(b.every)
	defer ticker.Stop()
	for {
		b.drainDue(ctx)
		var due <-chan time.Time
		var timer *time.Timer
		if next, ok := b.nextDue(); ok {
			timer = time.NewTimer(time.Until(next))
			due = timer.C
		}
		select {
		case <-ctx.Done():
			slog.Info("rpm virtual repodata builder stopped")
			return
		case <-ticker.C:
			b.sweep(ctx)
		case <-b.signal:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// Wake asks for virtual name to be rebuilt once its debounce passes. It never
// blocks, and repeated wakes coalesce into one build.
func (b *RPMRepodata) Wake(name string) {
	b.mu.Lock()
	if _, ok := b.pending[name]; !ok {
		b.pending[name] = time.Now().Add(b.debounce)
	}
	b.mu.Unlock()
	select {
	case b.signal <- struct{}{}:
	default:
	}
}

// MemberPublished wakes every rpm virtual listing repo, in the background so
// the member's builder never waits on it.
func (b *RPMRepodata) MemberPublished(ctx context.Context, repo string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// Run's wg.Wait has begun once stopped, so no new goroutine may join it.
	if b.stopped {
		return
	}
	b.wg.Go(func() {
		lctx, cancel := context.WithTimeout(ctx, rpmServeTimeout)
		defer cancel()
		virts, err := b.store.ListVirtuals(lctx)
		if err != nil {
			slog.Warn("rpm virtual repodata: list virtuals for member publish", "member", repo, "error", err)
			return
		}
		for _, v := range virts {
			if v.PackageType == models.PackageRPM && slices.Contains(v.Members, repo) {
				b.Wake(v.Name)
			}
		}
	})
}

func (b *RPMRepodata) nextDue() (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var next time.Time
	for _, at := range b.pending {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, !next.IsZero()
}

func (b *RPMRepodata) takeDue() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var due []string
	for name, at := range b.pending {
		if !at.After(now) {
			due = append(due, name)
			delete(b.pending, name)
		}
	}
	slices.Sort(due)
	return due
}

func (b *RPMRepodata) drainDue(ctx context.Context) {
	for _, name := range b.takeDue() {
		if ctx.Err() != nil {
			return
		}
		gctx, cancel := context.WithTimeout(ctx, rpmDBTimeout)
		v, err := b.store.GetVirtual(gctx, name)
		cancel()
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			slog.Warn("rpm virtual repodata: get virtual", "virtual", name, "error", err)
			continue
		}
		if v.PackageType == models.PackageRPM {
			b.start(ctx, *v, true)
		}
	}
}

// sweep starts a refresh of every rpm virtual; it never waits for them.
func (b *RPMRepodata) sweep(ctx context.Context) {
	lctx, cancel := context.WithTimeout(ctx, rpmDBTimeout)
	virts, err := b.store.ListVirtuals(lctx)
	cancel()
	if err != nil {
		slog.Error("rpm virtual repodata: list virtuals", "error", err)
		return
	}
	for _, v := range virts {
		if v.PackageType == models.PackageRPM {
			b.start(ctx, v, false)
		}
	}
}

// start refreshes v on a worker slot. A virtual woken while already refreshing
// is woken again once it finishes, so a change seen mid-build is never lost; a
// sweep finding it running is left to the next sweep.
func (b *RPMRepodata) start(ctx context.Context, v models.Virtual, woken bool) {
	b.mu.Lock()
	if b.running[v.Name] {
		if woken {
			b.again[v.Name] = true
		}
		b.mu.Unlock()
		return
	}
	b.running[v.Name] = true
	b.mu.Unlock()
	b.wg.Go(func() {
		defer func() {
			b.mu.Lock()
			delete(b.running, v.Name)
			again := b.again[v.Name]
			delete(b.again, v.Name)
			b.mu.Unlock()
			if again {
				b.Wake(v.Name)
			}
		}()
		select {
		case b.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-b.slots }()
		b.refresh(ctx, v)
	})
}

// wait blocks until every started refresh has finished.
func (b *RPMRepodata) wait() { b.wg.Wait() }

// refresh rebuilds v's merged set when its members' state moved, but never
// while a member that fed the published set is not ready, so it never shrinks.
func (b *RPMRepodata) refresh(ctx context.Context, v models.Virtual) {
	// Read before the snapshot, so a set published during it fails the claim.
	rctx, cancel := context.WithTimeout(ctx, rpmDBTimeout)
	cur, err := b.store.VirtualRPMRepodata(rctx, v.Name)
	cancel()
	if err != nil {
		slog.Error("rpm virtual repodata: read published set", "virtual", v.Name, "error", err)
		return
	}
	snap := b.snapshot(ctx, v)
	if len(snap) > 0 && !slices.ContainsFunc(snap, rpmMemberSnap.ready) {
		slog.Warn("rpm virtual repodata: no member ready", "virtual", v.Name)
		return
	}
	fp := snap.fingerprint()
	if cur != nil && !cur.Invalidated && cur.Fingerprint == fp {
		return
	}
	if lost := snap.lostSince(cur); len(lost) > 0 {
		slog.Warn("rpm virtual repodata: keeping last merged set while members are not ready", "virtual", v.Name, "members", lost)
		return
	}
	var published string
	if cur != nil {
		published = cur.Fingerprint
	}
	b.cache.Refresh(ctx, virtualSets{b.store, published}, v.Name,
		func(context.Context, string) (string, error) { return fp, nil },
		func(ctx context.Context, _, _ string) (rpm.RepodataFiles, error) { return b.build(ctx, v, snap) })
}

// rpmMemberSnap is one member's state as read for a fingerprint; state is
// empty when the member is not ready.
type rpmMemberSnap struct {
	name   string
	remote *models.Remote
	shared *provider.RPMRepodataIndex
	repomd []byte
	// empty marks a synced github_rpm member with no packages.
	empty bool
	state string
}

func (m rpmMemberSnap) ready() bool { return m.state != "" }

type rpmSnapshot []rpmMemberSnap

// fingerprint is readable so the published one records which members fed it.
func (s rpmSnapshot) fingerprint() string {
	var b strings.Builder
	b.WriteString(rpmFingerprintVersion + "\n")
	for _, m := range s {
		st := m.state
		if st == "" {
			st = rpmMemberNotReady
		}
		b.WriteString(st + " " + m.name + "\n")
	}
	return b.String()
}

// lostSince returns the members not ready now that fed published. A
// fingerprint it cannot read counts every member as having fed it.
func (s rpmSnapshot) lostSince(published *provider.RPMRepodataIndex) []string {
	if published == nil {
		return nil
	}
	fed, known := fedMembers(published.Fingerprint)
	var lost []string
	for _, m := range s {
		if !m.ready() && (!known || fed[m.name]) {
			lost = append(lost, m.name)
		}
	}
	return lost
}

func fedMembers(fp string) (map[string]bool, bool) {
	lines := strings.Split(strings.TrimSuffix(fp, "\n"), "\n")
	if lines[0] != rpmFingerprintVersion {
		return nil, false
	}
	fed := map[string]bool{}
	for _, l := range lines[1:] {
		if st, name, ok := strings.Cut(l, " "); ok && st != rpmMemberNotReady {
			fed[name] = true
		}
	}
	return fed, true
}

// sharedMember mirrors the database's sharedRepodataRemote.
func sharedMember(r *models.Remote) bool {
	return (r.PackageType == models.PackageGitHubRPM && r.CacheRepodata) || (r.RepoType == models.RepoTypeLocal && r.PackageType == models.PackageRPM)
}

func memberState(repomdHash string, bases []string) string {
	sum := sha256.Sum256([]byte(repomdHash + "\n" + strings.Join(bases, "\n")))
	return hex.EncodeToString(sum[:])
}

// snapshot reads every member's state; one that cannot be read is not ready,
// and one whose remote is gone is left out as if removed from the virtual.
func (b *RPMRepodata) snapshot(ctx context.Context, v models.Virtual) rpmSnapshot {
	snap := make(rpmSnapshot, len(v.Members))
	gone := make([]bool, len(v.Members))
	var wg sync.WaitGroup
	for i, name := range v.Members {
		wg.Go(func() {
			m, err := b.memberSnap(ctx, name)
			switch {
			case errors.Is(err, errMemberGone):
				slog.Warn("rpm virtual repodata: member remote does not exist, leaving it out", "virtual", v.Name, "member", name)
				gone[i] = true
			case err != nil:
				slog.Warn("rpm virtual repodata: member not ready", "virtual", v.Name, "member", name, "error", err)
			}
			snap[i] = m
		})
	}
	wg.Wait()
	var out rpmSnapshot
	for i, m := range snap {
		if !gone[i] {
			out = append(out, m)
		}
	}
	return out
}

var errMemberGone = errors.New("member remote no longer exists")

func (b *RPMRepodata) memberSnap(ctx context.Context, name string) (rpmMemberSnap, error) {
	m := rpmMemberSnap{name: name}
	dctx, cancel := context.WithTimeout(ctx, rpmDBTimeout)
	defer cancel()
	remote, err := b.engine.getRemote(dctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, errMemberGone
	}
	if err != nil {
		return m, fmt.Errorf("remote: %w", err)
	}
	m.remote = remote
	switch {
	case sharedMember(remote):
		idx, err := b.store.RPMRepodata(dctx, name)
		if err != nil {
			return m, err
		}
		if idx == nil {
			return m, fmt.Errorf("no published repodata yet")
		}
		if idx.Generation < 0 {
			return m, fmt.Errorf("published repodata invalidated")
		}
		m.shared, m.state = idx, memberState(idx.Repomd, remote.UpstreamPool())
		return m, nil
	case remote.PackageType == models.PackageGitHubRPM:
		count, gen, err := b.store.RPMMetadataFingerprint(dctx, name)
		if err != nil {
			return m, err
		}
		if gen == 0 {
			return m, fmt.Errorf("no metadata synced yet")
		}
		m.empty = count == 0
		m.state = memberState(fmt.Sprintf("rows:%d:%d", count, gen), remote.UpstreamPool())
		return m, nil
	}
	rctx, cancel := context.WithTimeout(ctx, rpmMemberRepomdTimeout)
	defer cancel()
	repomd, err := b.engine.memberPath(rctx, *remote, "repodata/repomd.xml")
	if err != nil {
		return m, err
	}
	sum := sha256.Sum256(repomd)
	m.repomd, m.state = repomd, memberState("sha256:"+hex.EncodeToString(sum[:]), remote.UpstreamPool())
	return m, nil
}

// build merges snap's ready members; any failing fails the build, keeping the
// published set rather than shrinking it.
func (b *RPMRepodata) build(ctx context.Context, v models.Virtual, snap rpmSnapshot) (rpm.RepodataFiles, error) {
	var ready rpmSnapshot
	for _, m := range snap {
		if m.ready() {
			ready = append(ready, m)
		}
	}
	members := make([]RPMMember, len(ready))
	g, gctx := errgroup.WithContext(ctx)
	for i, m := range ready {
		g.Go(func() error {
			mctx, cancel := context.WithTimeout(gctx, rpmMemberFetchTimeout)
			defer cancel()
			var rm *RPMMember
			var err error
			switch {
			case m.empty:
				rm = &RPMMember{RemoteName: m.name, Bases: m.remote.UpstreamPool(), Data: map[string][]byte{}}
			case m.shared != nil:
				rm, err = b.sharedRPMMember(mctx, m)
			case m.repomd == nil:
				rm, err = b.metadataRPMMember(mctx, m, v.ParallelFetch)
			default:
				rm, err = b.engine.rpmMemberFromRepomd(mctx, *m.remote, m.repomd, v.ParallelFetch)
			}
			if err != nil {
				return fmt.Errorf("member %q: %w", m.name, err)
			}
			members[i] = *rm
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return rpm.RepodataFiles{}, err
	}
	repo, err := MergeRPM(members)
	if err != nil {
		return rpm.RepodataFiles{}, fmt.Errorf("merge rpm repodata: %w", err)
	}
	files := rpm.RepodataFiles{Repomd: repo.Repomd}
	for href, body := range repo.Files {
		switch {
		case strings.HasSuffix(href, "-primary.xml.gz"):
			files.Primary = body
		case strings.HasSuffix(href, "-filelists.xml.gz"):
			files.Filelists = body
		case strings.HasSuffix(href, "-other.xml.gz"):
			files.Other = body
		}
	}
	return files, nil
}

// metadataRPMMember fetches a member whose state is its rpm_metadata rows. Its
// repomd is read after their generation, so it is at least as new.
func (b *RPMRepodata) metadataRPMMember(ctx context.Context, m rpmMemberSnap, parallel bool) (*RPMMember, error) {
	repomd, err := b.engine.memberPath(ctx, *m.remote, "repodata/repomd.xml")
	if err != nil {
		return nil, err
	}
	return b.engine.rpmMemberFromRepomd(ctx, *m.remote, repomd, parallel)
}

// sharedRPMMember reads the blobs of exactly the set the fingerprint named.
func (b *RPMRepodata) sharedRPMMember(ctx context.Context, m rpmMemberSnap) (*RPMMember, error) {
	read := func(hash string) ([]byte, error) {
		rc, _, err := b.blobs.Open(ctx, hash)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		return io.ReadAll(rc)
	}
	repomd, err := read(m.shared.Repomd)
	if err != nil {
		b.memberBlobFailed(ctx, m, m.shared.Repomd, err)
		return nil, fmt.Errorf("repomd.xml: %w", err)
	}
	_, ts, err := parseRepomd(repomd)
	if err != nil {
		return nil, err
	}
	data := map[string][]byte{}
	for t, hash := range map[string]string{"primary": m.shared.Primary, "filelists": m.shared.Filelists, "other": m.shared.Other} {
		raw, err := read(hash)
		if err != nil {
			b.memberBlobFailed(ctx, m, hash, err)
			return nil, fmt.Errorf("%s: %w", t, err)
		}
		if data[t], err = decompress(t+".xml.gz", raw); err != nil {
			return nil, fmt.Errorf("decompress %s: %w", t, err)
		}
	}
	return &RPMMember{RemoteName: m.name, Bases: m.remote.UpstreamPool(), Timestamp: ts, Data: data}, nil
}

// memberBlobFailed invalidates a member's set when one of its blobs is gone, so
// it reads not ready until its own builder, woken here, republishes it; that
// publish wakes this virtual again.
func (b *RPMRepodata) memberBlobFailed(ctx context.Context, m rpmMemberSnap, hash string, err error) {
	if !errors.Is(err, rpm.ErrRepodataBlobMissing) {
		return
	}
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rpmDBTimeout)
	defer cancel()
	if _, ierr := b.store.InvalidateRPMRepodata(ictx, m.name, hash); ierr != nil {
		slog.Warn("rpm virtual repodata: invalidate member repodata", "member", m.name, "error", ierr)
	}
	b.wakeMember(*m.remote)
}

// serve streams a file of name's published set, never building it.
func (b *RPMRepodata) serve(w http.ResponseWriter, r *http.Request, name, tail string) {
	// Detached so a client disconnect never cancels the DB read into a 500.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rpmServeTimeout)
	defer cancel()
	b.cache.Serve(w, r.WithContext(sctx), r.Context(), virtualSets{s: b.store}, name, tail, b.coldWait, rpm.RepodataHooks{
		AfterRead: func(unpublished bool) {
			if unpublished {
				b.Wake(name)
			}
		},
		Invalidated: func() { b.Wake(name) },
	})
}
