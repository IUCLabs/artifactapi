package rpm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const (
	// syncLeaseDuration is how long a claimed sync lease is held before it is
	// considered abandoned. It comfortably exceeds a scan's own timeout so a live
	// scan never loses its lease, while a crashed replica's lease still expires.
	syncLeaseDuration = 15 * time.Minute
	// defaultSyncFreshness is the periodic re-check interval used when a remote's
	// sync_interval and mutable_ttl are unset.
	defaultSyncFreshness = 5 * time.Minute
	// jobQueueDepth bounds the pending work queue; enqueues past it are dropped
	// (a later poll re-enqueues), never blocking the caller.
	jobQueueDepth = 256
)

// SyncStore is the persistence surface the syncer needs: the metadata cache it
// primes plus the shared sync-state coordination (remote enumeration and the
// per-remote lease). *database.DB satisfies it.
type SyncStore interface {
	provider.RemoteMetadataStore
	ListGitHubRPMRemotes(ctx context.Context) ([]models.Remote, error)
	ClaimGitHubSyncLease(ctx context.Context, remoteName, owner string, freshness, lease, interval, phase time.Duration) (claimed bool, etag string, err error)
	ReleaseGitHubSyncLease(ctx context.Context, remoteName, owner string, res provider.SyncResult) error
}

// SyncConfig tunes the shared syncer. Zero values fall back to safe defaults.
type SyncConfig struct {
	RatePerSec   float64       // global GitHub request rate (req/s)
	Burst        int           // token-bucket burst
	Workers      int           // concurrent scan workers
	PollInterval time.Duration // base scheduler tick; per-remote cadence is sync_interval or mutable_ttl
	Evictor      provider.CacheEvictor
	Repodata     RepodataBlobs // shared repodata store for cache_repodata remotes; nil builds per request
}

type syncJob struct {
	remote models.Remote
	prime  bool
}

// Syncer is the single per-process background worker that keeps every
// github_rpm remote's derived metadata fresh. It owns a deduped work queue, a
// pool of workers, and a global token-bucket rate limiter shared across all
// remotes and bound onto the github provider so every GitHub call it makes
// passes through the same bucket. Periodic checks are gated by a shared DB lease
// so, across replicas, only one performs each scan.
type Syncer struct {
	store   SyncStore
	prov    *GitHubProvider
	limiter *rate.Limiter
	cfg     SyncConfig
	owner   string

	jobs   chan syncJob
	mu     sync.Mutex
	active map[string]bool // remotes queued or in-flight, for dedup/coalescing
	primes map[string]bool // primes coalesced into a remote's queued or in-flight job
}

// NewSyncer builds the syncer bound to the process-wide github provider
// singleton. Call Run to start it.
func NewSyncer(store SyncStore, cfg SyncConfig) *Syncer {
	return newSyncer(store, gitHubProvider, cfg)
}

func newSyncer(store SyncStore, prov *GitHubProvider, cfg SyncConfig) *Syncer {
	if cfg.RatePerSec <= 0 {
		cfg.RatePerSec = 1
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 5
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 3
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 60 * time.Second
	}

	lim := rate.NewLimiter(rate.Limit(cfg.RatePerSec), cfg.Burst)
	s := &Syncer{
		store:   store,
		prov:    prov,
		limiter: lim,
		cfg:     cfg,
		owner:   leaseOwner(),
		jobs:    make(chan syncJob, jobQueueDepth),
		active:  map[string]bool{},
		primes:  map[string]bool{},
	}
	// Bind the shared limiter and back-reference so the request path routes
	// through this syncer and every derive HTTP call is rate limited.
	prov.limiter = lim
	prov.syncer = s
	prov.evictor = cfg.Evictor
	prov.repodata = nil
	if cfg.Repodata != nil {
		prov.repodata = NewRepodataCache(cfg.Repodata, s.owner)
	}
	return s
}

// Run starts the worker pool and the periodic scheduler and blocks until ctx is
// canceled, at which point it drains in-flight scans and returns.
func (s *Syncer) Run(ctx context.Context) {
	slog.Info("github_rpm syncer started",
		"rate_per_sec", s.cfg.RatePerSec, "burst", s.cfg.Burst,
		"workers", s.cfg.Workers, "poll_interval", s.cfg.PollInterval, "owner", s.owner)

	var wg sync.WaitGroup
	for i := 0; i < s.cfg.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.worker(ctx)
		}()
	}

	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()

	s.schedule(ctx) // sweep at boot so existing remotes are checked immediately
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			slog.Info("github_rpm syncer stopped")
			return
		case <-ticker.C:
			s.schedule(ctx)
		}
	}
}

// schedule enqueues a periodic check for every github_rpm remote. The DB lease
// (claimed in the worker) enforces the per-remote sync_interval (else
// mutable_ttl) cadence and cross replica coordination, so enqueuing every tick
// is cheap: a not-yet-due remote simply fails to claim and is skipped.
func (s *Syncer) schedule(ctx context.Context) {
	remotes, err := s.store.ListGitHubRPMRemotes(ctx)
	if err != nil {
		slog.Error("github_rpm syncer: list remotes", "error", err)
		return
	}
	for _, r := range remotes {
		s.enqueue(r, false)
	}
}

// EnqueuePrime queues an immediate background prime for a freshly created
// remote so its metadata is derived without blocking the create call.
// A sync_interval remote skips it and syncs in its first slot, so remotes
// created together do not burst.
func (s *Syncer) EnqueuePrime(remote models.Remote) {
	if s == nil || remote.SyncInterval > 0 {
		return
	}
	s.enqueue(remote, true)
}

// enqueue adds a job unless the remote is already queued or in-flight, coalescing
// duplicate requests down to one scan. A prime coalesced into a queued job makes
// it a prime; one coalesced into an in-flight job queues a prime after it. It
// never blocks: a full queue drops the job (a later poll re-enqueues it) after
// clearing the dedup slot.
func (s *Syncer) enqueue(remote models.Remote, prime bool) {
	s.mu.Lock()
	if s.active[remote.Name] {
		if prime {
			s.primes[remote.Name] = true
		}
		s.mu.Unlock()
		return
	}
	s.active[remote.Name] = true
	s.mu.Unlock()

	select {
	case s.jobs <- syncJob{remote: remote, prime: prime}:
	default:
		s.mu.Lock()
		delete(s.active, remote.Name)
		s.mu.Unlock()
	}
}

func (s *Syncer) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.jobs:
			s.process(ctx, job)
		}
	}
}

// process scans the remote and then, for a cache_repodata remote, rebuilds its
// shared repodata if any replica's scan has changed the rows since the last
// build. A cache_repodata remote with stored rows but nothing published builds
// first, so waiting clients are not held behind a scan.
func (s *Syncer) process(ctx context.Context, job syncJob) {
	s.mu.Lock()
	job.prime = job.prime || s.primes[job.remote.Name]
	delete(s.primes, job.remote.Name)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, job.remote.Name)
		prime := s.primes[job.remote.Name]
		delete(s.primes, job.remote.Name)
		s.mu.Unlock()
		if prime {
			s.enqueue(job.remote, true)
		}
	}()

	if job.remote.CacheRepodata && s.repodataUnpublished(ctx, job.remote) {
		s.refreshRepodata(ctx, job.remote)
	}
	s.scan(ctx, job)
	if job.remote.CacheRepodata {
		s.refreshRepodata(ctx, job.remote)
	}
}

// scan claims the shared lease and, if won, runs an incremental scan. The
// lease bounds total GitHub load to one scan per freshness window across all
// replicas; losing the claim (another replica scanning, or not yet due) is a
// no-op.
func (s *Syncer) scan(ctx context.Context, job syncJob) {
	ttl := job.remote.SyncPeriod(defaultSyncFreshness)
	freshness := ttl
	var interval, phase time.Duration
	if job.prime {
		freshness = 0 // prime ignores the recency gate but still respects a live lease
	} else {
		interval, phase = job.remote.SyncSchedule()
	}

	claimed, etag, err := s.store.ClaimGitHubSyncLease(ctx, job.remote.Name, s.owner, freshness, syncLeaseDuration, interval, phase)
	if err != nil {
		slog.Error("github_rpm syncer: claim lease", "remote", job.remote.Name, "error", err)
		return
	}
	if !claimed {
		return
	}

	scanCtx, cancel := context.WithTimeout(ctx, s.prov.scanTimeout)
	defer cancel()

	scanStart := time.Now()
	var newEtag string
	var changed bool
	scanErr := provider.Recover(func() (err error) {
		newEtag, changed, err = s.prov.scanWithState(scanCtx, job.remote, s.store, etag)
		return err
	})
	metrics.ObserveSync("github_rpm", job.remote.Name, scanStart, changed, scanErr)
	if scanErr != nil {
		slog.Error("github_rpm syncer: scan failed", "remote", job.remote.Name, "error", scanErr)
	}

	// Release on a detached context so a clean shutdown mid-scan still frees the
	// lease and records the outcome (otherwise the lease simply expires).
	relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer relCancel()
	if err := s.store.ReleaseGitHubSyncLease(relCtx, job.remote.Name, s.owner, provider.NewSyncResult(newEtag, scanErr, ttl)); err != nil {
		slog.Warn("github_rpm syncer: release lease", "remote", job.remote.Name, "error", err)
	}

	if scanErr == nil && changed {
		slog.Info("github_rpm syncer: refreshed", "remote", job.remote.Name, "prime", job.prime)
	}
}

// repodataUnpublished reports whether a cache_repodata remote has no published
// set yet.
func (s *Syncer) repodataUnpublished(ctx context.Context, remote models.Remote) bool {
	idx, ok := s.store.(RepodataIndex)
	return ok && s.prov.repodata != nil && s.prov.repodata.Unpublished(ctx, metadataSets{idx}, remote.Name)
}

// refreshRepodata rebuilds a cache_repodata remote's shared repodata if any
// replica's scan has changed its rows since the last build.
func (s *Syncer) refreshRepodata(ctx context.Context, remote models.Remote) {
	idx, ok := s.store.(RepodataIndex)
	if !ok || s.prov.repodata == nil {
		return
	}
	if s.prov.repodata.Refresh(ctx, metadataSets{idx}, remote.Name, nil, metadataBuild(idx, s.store)) {
		notifyPublished(remote.Name)
	}
}

// leaseOwner is a per-replica identity for the lease: hostname plus a random
// suffix so restarts and colocated replicas never collide.
func leaseOwner() string {
	host, _ := os.Hostname()
	var b [6]byte
	_, _ = rand.Read(b[:])
	return host + "-" + hex.EncodeToString(b[:])
}
