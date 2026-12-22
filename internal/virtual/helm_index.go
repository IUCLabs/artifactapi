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
	"path"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// ErrIndexPending means a virtual's shared index has not been built yet; the
// caller should answer a retryable 503.
var ErrIndexPending = errors.New("virtual index is being prepared")

const (
	// helmIndexBase stands in for the request's scheme://host in stored chart
	// urls; .invalid is reserved, so no real upstream url carries it.
	helmIndexBase = "http://artifactapi-virtual-base.invalid"

	helmIndexMaxAge     = 5 * time.Minute
	helmIndexSweepEvery = 30 * time.Second
	// helmIndexLease outlives helmIndexBuildTimeout so a live build never loses it.
	helmIndexLease        = 5 * time.Minute
	helmIndexBuildTimeout = 4 * time.Minute
	helmIndexColdWait     = 20 * time.Second
	helmIndexPollEvery    = 400 * time.Millisecond
	helmIndexRetryBase    = 30 * time.Second
	helmIndexRetryMax     = 10 * time.Minute
	// maxHelmIndexBases bounds the per-host renderings kept per virtual.
	maxHelmIndexBases = 4
)

// HelmIndexStore is the shared record of each helm virtual's built index.
// *database.DB satisfies it.
type HelmIndexStore interface {
	ListVirtuals(ctx context.Context) ([]models.Virtual, error)
	GetRemote(ctx context.Context, name string) (*models.Remote, error)
	HelmMetadataFingerprint(ctx context.Context, repo string) (string, error)
	VirtualHelmIndex(ctx context.Context, name string) (*database.VirtualHelmIndex, error)
	ClaimVirtualHelmIndexBuild(ctx context.Context, name, fingerprint, owner string, lease, maxAge time.Duration) (bool, error)
	PublishVirtualHelmIndex(ctx context.Context, name, owner, fingerprint, hash string) (bool, error)
	ReleaseVirtualHelmIndexBuild(ctx context.Context, name, owner string, backoff, maxBackoff time.Duration) error
	AbandonVirtualHelmIndexBuild(ctx context.Context, name, owner string) error
	InvalidateVirtualHelmIndex(ctx context.Context, name, hash string) (bool, error)
}

// IndexBlobs stores built indexes by content hash where every replica can read them.
type IndexBlobs interface {
	Put(ctx context.Context, data []byte, contentType string) (string, error)
	Open(ctx context.Context, hash string) (io.ReadCloser, int64, error)
}

// HelmIndex builds each helm virtual's merged index.yaml in the background,
// once across replicas under a DB lease, and serves the stored bytes.
type HelmIndex struct {
	store   HelmIndexStore
	blobs   IndexBlobs
	owner   string
	members func(ctx context.Context, virt models.Virtual) ([]MemberIndex, error)

	maxAge, every, coldWait, pollEvery time.Duration

	sf     singleflight.Group
	mu     sync.Mutex
	served map[string]*servedHelmIndex
	woken  map[string]bool
	signal chan struct{}
}

// servedHelmIndex is one virtual's index as last read from blobs, plus its
// renderings for the hosts that asked for it.
type servedHelmIndex struct {
	hash  string
	raw   []byte
	bases map[string][]byte
	order []string
}

// EnableHelmIndex makes Fetch serve helm virtuals' index.yaml from the shared
// store; the returned builder's Run must be started to fill it.
func (e *Engine) EnableHelmIndex(store HelmIndexStore, blobs IndexBlobs, owner string) *HelmIndex {
	h := newHelmIndex(store, blobs, owner, func(ctx context.Context, virt models.Virtual) ([]MemberIndex, error) {
		return e.fetchMemberIndexes(ctx, virt, "index.yaml")
	})
	e.helmIndex = h
	return h
}

func newHelmIndex(store HelmIndexStore, blobs IndexBlobs, owner string, members func(context.Context, models.Virtual) ([]MemberIndex, error)) *HelmIndex {
	return &HelmIndex{
		store:     store,
		blobs:     blobs,
		owner:     owner,
		members:   members,
		maxAge:    helmIndexMaxAge,
		every:     helmIndexSweepEvery,
		coldWait:  helmIndexColdWait,
		pollEvery: helmIndexPollEvery,
		served:    map[string]*servedHelmIndex{},
		woken:     map[string]bool{},
		signal:    make(chan struct{}, 1),
	}
}

func isHelmIndexPath(p string) bool {
	return path.Clean("/"+p) == "/index.yaml"
}

// Run sweeps every helm virtual at boot and then every interval, and builds
// woken virtuals at once, until ctx is canceled.
func (h *HelmIndex) Run(ctx context.Context) {
	slog.Info("helm virtual index builder started", "every", h.every, "owner", h.owner)
	h.sweep(ctx)
	ticker := time.NewTicker(h.every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("helm virtual index builder stopped")
			return
		case <-ticker.C:
			h.sweep(ctx)
		case <-h.signal:
			h.drainWoken(ctx)
		}
	}
}

// Wake asks for name to be refreshed soon; it never blocks.
func (h *HelmIndex) Wake(name string) {
	h.mu.Lock()
	h.woken[name] = true
	h.mu.Unlock()
	select {
	case h.signal <- struct{}{}:
	default:
	}
}

func (h *HelmIndex) drainWoken(ctx context.Context) {
	h.mu.Lock()
	woken := h.woken
	h.woken = map[string]bool{}
	h.mu.Unlock()
	if len(woken) == 0 {
		return
	}
	virts, err := h.store.ListVirtuals(ctx)
	if err != nil {
		slog.Error("helm virtual index: list virtuals", "error", err)
		return
	}
	for _, v := range virts {
		if woken[v.Name] && v.PackageType == models.PackageHelm && ctx.Err() == nil {
			h.Refresh(ctx, v)
		}
	}
}

func (h *HelmIndex) sweep(ctx context.Context) {
	virts, err := h.store.ListVirtuals(ctx)
	if err != nil {
		slog.Error("helm virtual index: list virtuals", "error", err)
		return
	}
	live := map[string]bool{}
	for _, v := range virts {
		if v.PackageType != models.PackageHelm {
			continue
		}
		live[v.Name] = true
		if ctx.Err() != nil {
			return
		}
		h.Refresh(ctx, v)
	}
	h.mu.Lock()
	for name := range h.served {
		if !live[name] {
			delete(h.served, name)
		}
	}
	h.mu.Unlock()
}

// fingerprint summarises what a build of virt would read short of remote
// upstreams, which helmIndexMaxAge covers: member order, each remote's
// upstream and each local's charts.
func (h *HelmIndex) fingerprint(ctx context.Context, virt models.Virtual) string {
	sum := sha256.New()
	for _, name := range virt.Members {
		_, _ = fmt.Fprintf(sum, "%s\x00%s\n", name, h.memberState(ctx, name))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// memberState is a member's part of the fingerprint. A member that cannot be
// read, like a deleted remote, is marked so the build skips it rather than
// blocking the whole virtual.
func (h *HelmIndex) memberState(ctx context.Context, name string) string {
	remote, err := h.store.GetRemote(ctx, name)
	if err != nil {
		return "unavailable"
	}
	state := remote.BaseURL
	if remote.RepoType == models.RepoTypeLocal {
		if state, err = h.store.HelmMetadataFingerprint(ctx, name); err != nil {
			return "unavailable"
		}
	}
	return fmt.Sprintf("%s\x00%s\x00%s", remote.RepoType, remote.PackageType, state)
}

// Refresh rebuilds virt's index when its claim finds it stale or old. A
// replica that loses the claim, or whose virtual is backing off a failed
// build, does nothing.
func (h *HelmIndex) Refresh(ctx context.Context, virt models.Virtual) {
	fp := h.fingerprint(ctx, virt)
	claimed, err := h.store.ClaimVirtualHelmIndexBuild(ctx, virt.Name, fp, h.owner, helmIndexLease, h.maxAge)
	if err != nil {
		slog.Error("helm virtual index: claim build", "virtual", virt.Name, "error", err)
		return
	}
	if !claimed {
		return
	}
	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, helmIndexBuildTimeout)
	defer cancel()
	var published bool
	err = provider.Recover(func() (err error) {
		published, err = h.build(bctx, virt, fp)
		return err
	})
	if err != nil {
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer relCancel()
		if ctx.Err() != nil {
			slog.Info("helm virtual index: build cancelled", "virtual", virt.Name, "error", err)
			if err := h.store.AbandonVirtualHelmIndexBuild(relCtx, virt.Name, h.owner); err != nil {
				slog.Warn("helm virtual index: free lease", "virtual", virt.Name, "error", err)
			}
			return
		}
		slog.Error("helm virtual index: build", "virtual", virt.Name, "error", err)
		if err := h.store.ReleaseVirtualHelmIndexBuild(relCtx, virt.Name, h.owner, helmIndexRetryBase, helmIndexRetryMax); err != nil {
			slog.Warn("helm virtual index: release lease", "virtual", virt.Name, "error", err)
		}
		return
	}
	if !published {
		slog.Warn("helm virtual index: lease lost before publish", "virtual", virt.Name)
		return
	}
	slog.Info("helm virtual index: built", "virtual", virt.Name, "duration_ms", time.Since(start).Milliseconds())
}

func (h *HelmIndex) build(ctx context.Context, virt models.Virtual, fp string) (bool, error) {
	members, err := h.members(ctx, virt)
	if err != nil {
		return false, err
	}
	if len(members) == 0 {
		return false, fmt.Errorf("no members reachable for virtual %q", virt.Name)
	}
	if len(members) < len(virt.Members) {
		// A recent index with every member beats a fresh one missing some.
		cur, err := h.store.VirtualHelmIndex(ctx, virt.Name)
		if err != nil {
			return false, err
		}
		if cur.Published() && time.Since(cur.BuiltAt) < maxStaleAge {
			return false, fmt.Errorf("%d of %d members unreachable for virtual %q", len(virt.Members)-len(members), len(virt.Members), virt.Name)
		}
	}
	body, err := (&HelmMerger{}).MergeIndexes(members, helmIndexBase)
	if err != nil {
		return false, fmt.Errorf("merge indexes: %w", err)
	}
	hash, err := h.blobs.Put(ctx, body, "text/yaml")
	if err != nil {
		return false, err
	}
	return h.store.PublishVirtualHelmIndex(ctx, virt.Name, h.owner, fp, hash)
}

// Serve returns name's published index rendered for proxyBaseURL. It never
// builds: with nothing published after coldWait it returns ErrIndexPending.
func (h *HelmIndex) Serve(ctx context.Context, name, proxyBaseURL string) ([]byte, error) {
	cur, err := h.await(ctx, name)
	if err != nil {
		return nil, err
	}
	if !cur.Published() {
		return nil, ErrIndexPending
	}
	s, err := h.load(ctx, name, cur.Hash)
	if err != nil {
		slog.Warn("helm virtual index: open shared index", "virtual", name, "hash", cur.Hash, "error", err)
		if invalidated, ierr := h.store.InvalidateVirtualHelmIndex(context.WithoutCancel(ctx), name, cur.Hash); ierr != nil {
			slog.Warn("helm virtual index: invalidate", "virtual", name, "error", ierr)
		} else if invalidated {
			h.Wake(name)
		}
		if s = h.cached(name); s == nil {
			return nil, ErrIndexPending
		}
	}
	return h.render(s, proxyBaseURL), nil
}

// await reads name's index record, waking the builder and waiting up to
// coldWait for a first build. A first build that failed is an error at once,
// so a virtual with no reachable member answers 502 rather than waiting.
func (h *HelmIndex) await(ctx context.Context, name string) (*database.VirtualHelmIndex, error) {
	cur, err := h.store.VirtualHelmIndex(ctx, name)
	if err != nil || cur.Published() {
		return cur, err
	}
	h.Wake(name)
	deadline := time.Now().Add(h.coldWait)
	for {
		if cur != nil && cur.BuildFailures > 0 {
			return nil, fmt.Errorf("virtual %q: index build failing", name)
		}
		if !time.Now().Before(deadline) {
			return cur, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(h.pollEvery):
		}
		if cur, err = h.store.VirtualHelmIndex(ctx, name); err != nil || cur.Published() {
			return cur, err
		}
	}
}

func (h *HelmIndex) cached(name string) *servedHelmIndex {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.served[name]
}

// load returns name's index for hash, reading the blob once per replica and
// collapsing concurrent reads of it into one.
func (h *HelmIndex) load(ctx context.Context, name, hash string) (*servedHelmIndex, error) {
	if s := h.cached(name); s != nil && s.hash == hash {
		return s, nil
	}
	v, err, _ := h.sf.Do(name+"\x00"+hash, func() (any, error) {
		rc, _, err := h.blobs.Open(context.WithoutCancel(ctx), hash)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		raw, err := io.ReadAll(rc)
		if err != nil {
			return nil, err
		}
		s := &servedHelmIndex{hash: hash, raw: raw, bases: map[string][]byte{}}
		h.mu.Lock()
		h.served[name] = s
		h.mu.Unlock()
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*servedHelmIndex), nil
}

// render swaps the stored placeholder base for proxyBaseURL, keeping the
// result for the hosts most recently rendered.
func (h *HelmIndex) render(s *servedHelmIndex, proxyBaseURL string) []byte {
	h.mu.Lock()
	body, ok := s.bases[proxyBaseURL]
	h.mu.Unlock()
	if ok {
		return body
	}
	body = bytes.ReplaceAll(s.raw, []byte(helmIndexBase), bytes.TrimRight([]byte(proxyBaseURL), "/"))
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := s.bases[proxyBaseURL]; !ok {
		if len(s.order) >= maxHelmIndexBases {
			delete(s.bases, s.order[0])
			s.order = s.order[1:]
		}
		s.bases[proxyBaseURL] = body
		s.order = append(s.order, proxyBaseURL)
	}
	return body
}
