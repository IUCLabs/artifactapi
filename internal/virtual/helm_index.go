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
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/helm"
	"github.com/IUCLabs/artifactapi/internal/provider/rpm"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// ErrIndexPending means a virtual's shared index has not been built yet; the
// caller should answer a retryable 503.
var ErrIndexPending = errors.New("virtual index is being prepared")

const (
	// helmIndexBase stands in for the request's scheme://host in stored chart
	// urls; .invalid is reserved, so no real upstream url carries it.
	helmIndexBase = "http://artifactapi-virtual-base.invalid"
	// helmIndexURLPrefix is all render rewrites, so upstream text carrying the base is left alone.
	helmIndexURLPrefix = helmIndexBase + "/api/v1/"

	helmIndexMaxAge     = 5 * time.Minute
	helmIndexSweepEvery = 30 * time.Second
	// helmIndexLease outlives helmIndexBuildTimeout so a live build never loses it.
	helmIndexLease        = 5 * time.Minute
	helmIndexBuildTimeout = 4 * time.Minute
	helmIndexColdWait     = 20 * time.Second
	helmIndexPollEvery    = 400 * time.Millisecond
	helmIndexRetryBase    = 30 * time.Second
	helmIndexRetryMax     = 10 * time.Minute
	// helmIndexPartialHold is how long a build that lost a member keeps the fuller index serving.
	helmIndexPartialHold     = time.Hour
	helmIndexHoldRetry       = time.Minute
	helmIndexBlobReadTimeout = time.Minute
	// helmIndexBusyRetry re-checks a woken virtual another replica was building, so the wake is not lost.
	helmIndexBusyRetry = 5 * time.Second
	// Woken builds get their own workers so a cold request never queues behind the sweep.
	helmIndexSweepWorkers = 3
	helmIndexWakeWorkers  = 3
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
	PublishVirtualHelmIndex(ctx context.Context, name, owner, fingerprint, hash string, included []string) (bool, error)
	ReleaseVirtualHelmIndexBuild(ctx context.Context, name, owner, fingerprint string, backoff, maxBackoff time.Duration) error
	HoldVirtualHelmIndexBuild(ctx context.Context, name, owner, fingerprint string, retry time.Duration) error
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

	maxAge, every, coldWait, pollEvery, busyRetry time.Duration

	sf         singleflight.Group
	mu         sync.Mutex
	served     map[string]*servedHelmIndex
	woken      map[string]bool
	wokenRepos map[string]bool
	signal     chan struct{}
	queued     map[string]helmIndexJob
	running    map[string]bool
	busy       [2]int
	workers    [2]int
	wg         sync.WaitGroup
}

// helmIndexJob is a queued refresh; urgent ones were woken and use the wake workers.
type helmIndexJob struct {
	virt   models.Virtual
	urgent bool
}

func (j helmIndexJob) pool() int {
	if j.urgent {
		return 1
	}
	return 0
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
		store:      store,
		blobs:      blobs,
		owner:      owner,
		members:    members,
		maxAge:     helmIndexMaxAge,
		every:      helmIndexSweepEvery,
		coldWait:   helmIndexColdWait,
		pollEvery:  helmIndexPollEvery,
		busyRetry:  helmIndexBusyRetry,
		served:     map[string]*servedHelmIndex{},
		woken:      map[string]bool{},
		wokenRepos: map[string]bool{},
		signal:     make(chan struct{}, 1),
		queued:     map[string]helmIndexJob{},
		running:    map[string]bool{},
		workers:    [2]int{helmIndexSweepWorkers, helmIndexWakeWorkers},
	}
}

func isHelmIndexPath(p string) bool {
	return path.Clean("/"+p) == "/index.yaml"
}

// Run binds the builder to the registered helm provider, sweeps every helm
// virtual at boot and then every interval, and builds woken virtuals at once,
// until ctx is canceled and its builds have stopped.
func (h *HelmIndex) Run(ctx context.Context) {
	if p, err := provider.Get(models.PackageHelm); err == nil {
		if hp, ok := p.(*helm.Provider); ok {
			defer hp.BindIndexWaker(h)()
		}
	}
	slog.Info("helm virtual index builder started", "every", h.every, "owner", h.owner)
	defer h.wg.Wait()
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

// Wake asks for virtual name to be refreshed soon; it never blocks.
func (h *HelmIndex) Wake(name string) {
	h.mu.Lock()
	h.woken[name] = true
	h.mu.Unlock()
	h.notify()
}

// WakeRepo asks for every helm virtual with repo as a member to be refreshed
// soon, after its charts changed; it never blocks.
func (h *HelmIndex) WakeRepo(repo string) {
	h.mu.Lock()
	h.wokenRepos[repo] = true
	h.mu.Unlock()
	h.notify()
}

func (h *HelmIndex) notify() {
	select {
	case h.signal <- struct{}{}:
	default:
	}
}

func (h *HelmIndex) notifyAfter(ctx context.Context, d time.Duration) {
	time.AfterFunc(d, func() {
		if ctx.Err() == nil {
			h.notify()
		}
	})
}

func (h *HelmIndex) drainWoken(ctx context.Context) {
	h.mu.Lock()
	woken, repos := h.woken, h.wokenRepos
	h.woken, h.wokenRepos = map[string]bool{}, map[string]bool{}
	h.mu.Unlock()
	if len(woken) == 0 && len(repos) == 0 {
		return
	}
	virts, err := h.store.ListVirtuals(ctx)
	if err != nil {
		slog.Error("helm virtual index: list virtuals", "error", err)
		h.mu.Lock()
		maps.Copy(h.woken, woken)
		maps.Copy(h.wokenRepos, repos)
		h.mu.Unlock()
		h.notifyAfter(ctx, h.busyRetry)
		return
	}
	for _, v := range virts {
		if v.PackageType != models.PackageHelm {
			continue
		}
		if woken[v.Name] || slices.ContainsFunc(v.Members, func(m string) bool { return repos[m] }) {
			h.enqueue(ctx, helmIndexJob{virt: v, urgent: true})
		}
	}
}

// enqueue queues a refresh of job's virtual, replacing one already queued and
// keeping it urgent if either was, then starts what the workers allow.
func (h *HelmIndex) enqueue(ctx context.Context, job helmIndexJob) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.queued[job.virt.Name]; ok && old.urgent {
		job.urgent = true
	}
	h.queued[job.virt.Name] = job
	h.dispatchLocked(ctx)
}

// dispatchLocked starts queued refreshes while their pool has a free worker,
// never two of one virtual at once. h.mu must be held.
func (h *HelmIndex) dispatchLocked(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	for name, job := range h.queued {
		pool := job.pool()
		if h.running[name] || h.busy[pool] >= h.workers[pool] {
			continue
		}
		delete(h.queued, name)
		h.running[name] = true
		h.busy[pool]++
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			if h.refresh(ctx, job.virt, job.urgent) {
				h.mu.Lock()
				h.woken[name] = true
				h.mu.Unlock()
				h.notifyAfter(ctx, h.busyRetry)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.running, name)
			h.busy[pool]--
			h.dispatchLocked(ctx)
		}()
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
		h.enqueue(ctx, helmIndexJob{virt: v})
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
func (h *HelmIndex) fingerprint(ctx context.Context, virt models.Virtual) (string, error) {
	sum := sha256.New()
	for _, name := range virt.Members {
		state, err := h.memberState(ctx, name)
		if err != nil {
			return "", fmt.Errorf("member %q: %w", name, err)
		}
		_, _ = fmt.Fprintf(sum, "%s\x00%s\n", name, state)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// memberState is a member's part of the fingerprint. A deleted remote is
// marked so its return is noticed; any other error is returned.
func (h *HelmIndex) memberState(ctx context.Context, name string) (string, error) {
	remote, err := h.store.GetRemote(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "unavailable", nil
	}
	if err != nil {
		return "", err
	}
	state := remote.BaseURL
	if remote.RepoType == models.RepoTypeLocal {
		if state, err = h.store.HelmMetadataFingerprint(ctx, name); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%s\x00%s\x00%s", remote.RepoType, remote.PackageType, state), nil
}

// Refresh rebuilds virt's index when its claim finds it stale or old. A
// replica that loses the claim, or whose virtual is backing off a failed
// build, does nothing.
func (h *HelmIndex) Refresh(ctx context.Context, virt models.Virtual) {
	h.refresh(ctx, virt, false)
}

// refresh is Refresh; for an urgent job it reports whether the claim lost to
// another replica's build, live or just ended, which may predate the change
// that woke it.
func (h *HelmIndex) refresh(ctx context.Context, virt models.Virtual, urgent bool) (busy bool) {
	fp, err := h.fingerprint(ctx, virt)
	if err != nil {
		slog.Error("helm virtual index: fingerprint", "virtual", virt.Name, "error", err)
		return false
	}
	claimed, err := h.store.ClaimVirtualHelmIndexBuild(ctx, virt.Name, fp, h.owner, helmIndexLease, h.maxAge)
	if err != nil {
		slog.Error("helm virtual index: claim build", "virtual", virt.Name, "error", err)
		return false
	}
	if !claimed {
		if !urgent {
			return false
		}
		cur, err := h.store.VirtualHelmIndex(ctx, virt.Name)
		return err == nil && cur != nil && (cur.Building || (cur.Fingerprint != fp && cur.AttemptFingerprint != fp))
	}
	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, helmIndexBuildTimeout)
	defer cancel()
	var outcome helmBuildOutcome
	err = provider.Recover(func() (err error) {
		outcome, err = h.build(bctx, virt, fp)
		return err
	})
	relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer relCancel()
	if err != nil {
		if ctx.Err() != nil {
			slog.Info("helm virtual index: build cancelled", "virtual", virt.Name, "error", err)
			if err := h.store.AbandonVirtualHelmIndexBuild(relCtx, virt.Name, h.owner); err != nil {
				slog.Warn("helm virtual index: free lease", "virtual", virt.Name, "error", err)
			}
			return false
		}
		slog.Error("helm virtual index: build", "virtual", virt.Name, "error", err)
		if err := h.store.ReleaseVirtualHelmIndexBuild(relCtx, virt.Name, h.owner, fp, helmIndexRetryBase, helmIndexRetryMax); err != nil {
			slog.Warn("helm virtual index: release lease", "virtual", virt.Name, "error", err)
		}
		return false
	}
	switch outcome {
	case helmBuildHeld:
		if err := h.store.HoldVirtualHelmIndexBuild(relCtx, virt.Name, h.owner, fp, helmIndexHoldRetry); err != nil {
			slog.Warn("helm virtual index: release held lease", "virtual", virt.Name, "error", err)
		}
		return false
	case helmBuildLeaseLost:
		slog.Warn("helm virtual index: lease lost before publish", "virtual", virt.Name)
		return false
	}
	slog.Info("helm virtual index: built", "virtual", virt.Name, "duration_ms", time.Since(start).Milliseconds())
	return false
}

type helmBuildOutcome int

const (
	helmBuildPublished helmBuildOutcome = iota
	helmBuildLeaseLost
	helmBuildHeld
)

func (h *HelmIndex) build(ctx context.Context, virt models.Virtual, fp string) (helmBuildOutcome, error) {
	members, err := h.members(ctx, virt)
	if err != nil {
		return 0, err
	}
	missing, err := h.missingMembers(ctx, virt, members)
	if err != nil {
		return 0, err
	}
	if len(members) == 0 && len(missing) > 0 {
		return 0, fmt.Errorf("no members reachable for virtual %q", virt.Name)
	}
	if len(missing) > 0 {
		cur, err := h.store.VirtualHelmIndex(ctx, virt.Name)
		if err != nil {
			return 0, err
		}
		// A recent, readable index with a member this build lost beats publishing without it.
		if cur.Published() && cur.Fingerprint != "" && cur.Age < helmIndexPartialHold &&
			slices.ContainsFunc(missing, func(m string) bool { return slices.Contains(cur.Included, m) }) {
			slog.Warn("helm virtual index: members unreachable, keeping current index", "virtual", virt.Name, "missing", missing)
			return helmBuildHeld, nil
		}
	}
	body, err := (&HelmMerger{}).MergeIndexes(members, helmIndexBase)
	if err != nil {
		return 0, fmt.Errorf("merge indexes: %w", err)
	}
	hash, err := h.blobs.Put(ctx, body, "text/yaml")
	if err != nil {
		return 0, err
	}
	ok, err := h.store.PublishVirtualHelmIndex(ctx, virt.Name, h.owner, fp, hash, includedMembers(members))
	if err != nil || !ok {
		return helmBuildLeaseLost, err
	}
	return helmBuildPublished, nil
}

// missingMembers lists, sorted, virt's members the build could not read.
// Members whose remote no longer exists are skipped rather than missing.
func (h *HelmIndex) missingMembers(ctx context.Context, virt models.Virtual, got []MemberIndex) ([]string, error) {
	var missing []string
	for _, name := range virt.Members {
		if slices.ContainsFunc(got, func(m MemberIndex) bool { return m.RemoteName == name }) {
			continue
		}
		if _, err := h.store.GetRemote(ctx, name); errors.Is(err, pgx.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		missing = append(missing, name)
	}
	slices.Sort(missing)
	return slices.Compact(missing), nil
}

func includedMembers(got []MemberIndex) []string {
	names := make([]string, 0, len(got))
	for _, m := range got {
		names = append(names, m.RemoteName)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Serve returns virt's published index rendered for proxyBaseURL. It never
// builds: with nothing published after coldWait it returns ErrIndexPending.
func (h *HelmIndex) Serve(ctx context.Context, virt models.Virtual, proxyBaseURL string) ([]byte, error) {
	name := virt.Name
	cur, err := h.await(ctx, virt)
	if err != nil {
		return nil, err
	}
	if !cur.Published() {
		return nil, ErrIndexPending
	}
	s, err := h.load(ctx, name, cur.Hash)
	if err != nil {
		slog.Warn("helm virtual index: open shared index", "virtual", name, "hash", cur.Hash, "error", err)
		if errors.Is(err, rpm.ErrRepodataBlobMissing) {
			if invalidated, ierr := h.store.InvalidateVirtualHelmIndex(context.WithoutCancel(ctx), name, cur.Hash); ierr != nil {
				slog.Warn("helm virtual index: invalidate", "virtual", name, "error", ierr)
			} else if invalidated {
				h.Wake(name)
			}
		}
		if s = h.cached(name); s == nil {
			return nil, ErrIndexPending
		}
	}
	return h.render(s, proxyBaseURL), nil
}

// await reads virt's index record, waking the builder and waiting up to
// coldWait for a first build. A first build that failed for the current
// member state is an error at once, so a virtual with no reachable member
// answers 502 rather than waiting.
func (h *HelmIndex) await(ctx context.Context, virt models.Virtual) (*database.VirtualHelmIndex, error) {
	name := virt.Name
	cur, err := h.store.VirtualHelmIndex(ctx, name)
	if err != nil || cur.Published() {
		return cur, err
	}
	h.Wake(name)
	deadline := time.Now().Add(h.coldWait)
	var checked string
	for {
		if cur != nil && cur.BuildFailures > 0 && cur.AttemptFingerprint != "" && cur.AttemptFingerprint != checked {
			if fp, err := h.fingerprint(ctx, virt); err == nil {
				checked = cur.AttemptFingerprint
				if fp == cur.AttemptFingerprint {
					return nil, fmt.Errorf("virtual %q: index build failing", name)
				}
			}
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
	var prev string
	if s := h.cached(name); s != nil {
		if s.hash == hash {
			return s, nil
		}
		prev = s.hash
	}
	v, err, _ := h.sf.Do(name+"\x00"+hash, func() (any, error) {
		if s := h.cached(name); s != nil && s.hash == hash {
			return s, nil
		}
		// Shared by every waiter, so no one request's cancel may end it.
		octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), helmIndexBlobReadTimeout)
		defer cancel()
		rc, _, err := h.blobs.Open(octx, hash)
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
		if old := h.served[name]; old == nil || old.hash == prev {
			h.served[name] = s
		}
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
	body = bytes.ReplaceAll(s.raw, []byte(helmIndexURLPrefix), []byte(strings.TrimRight(proxyBaseURL, "/")+"/api/v1/"))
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
