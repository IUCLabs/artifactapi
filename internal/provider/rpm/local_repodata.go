package rpm

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const (
	// localRepodataEvery is how often each replica sweeps every local rpm repo
	// for a changed package set. Uploads and deletes wake the builder sooner.
	localRepodataEvery = 30 * time.Second
	// localColdWait bounds how long a request for a never-built repo waits for
	// the build it wakes before a retryable 503.
	localColdWait = 5 * time.Second
	// localWakeDebounce holds a woken repo this long so a burst of uploads
	// rebuilds it once.
	localWakeDebounce = 1500 * time.Millisecond
)

// LocalRepodataStore is what the local repodata builder reads and records.
// *database.DB satisfies it.
type LocalRepodataStore interface {
	RepodataIndex
	provider.RPMMetadataReader
	ListLocalRPMRepos(ctx context.Context) ([]string, error)
}

// LocalRepodata keeps every local rpm repo's shared repodata current. Each
// replica runs one: a periodic sweep claims and rebuilds any repo whose package
// set changed, so correctness never depends on a wake; Wake only cuts latency
// after an upload or delete.
type LocalRepodata struct {
	store    LocalRepodataStore
	cache    *RepodataCache
	every    time.Duration
	coldWait time.Duration
	debounce time.Duration

	mu      sync.Mutex
	pending map[string]time.Time
	signal  chan struct{}
}

// NewLocalRepodata builds the local repodata builder. Run binds it to the
// registered rpm provider, so local repos serve from the shared cache.
func NewLocalRepodata(store LocalRepodataStore, blobs RepodataBlobs) *LocalRepodata {
	return &LocalRepodata{
		store:    store,
		cache:    NewRepodataCache(blobs, leaseOwner()),
		every:    localRepodataEvery,
		coldWait: localColdWait,
		debounce: localWakeDebounce,
		pending:  map[string]time.Time{},
		signal:   make(chan struct{}, 1),
	}
}

// Run binds the builder to the registered rpm provider, sweeps every local rpm
// repo at boot and then every interval, and builds woken repos once their
// debounce passes, until ctx is canceled.
func (b *LocalRepodata) Run(ctx context.Context) {
	if p, err := provider.Get(models.PackageRPM); err == nil {
		if rp, ok := p.(*Provider); ok {
			rp.local.Store(b)
			defer rp.local.CompareAndSwap(b, nil)
		}
	}
	slog.Info("rpm local repodata builder started", "every", b.every, "owner", b.cache.owner)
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
			slog.Info("rpm local repodata builder stopped")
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

// Wake asks for repo to be rebuilt once its debounce passes. It never blocks,
// and repeated wakes of a pending repo coalesce into one build.
func (b *LocalRepodata) Wake(repo string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if _, ok := b.pending[repo]; !ok {
		b.pending[repo] = time.Now().Add(b.debounce)
	}
	b.mu.Unlock()
	select {
	case b.signal <- struct{}{}:
	default:
	}
}

func (b *LocalRepodata) nextDue() (time.Time, bool) {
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

// takeDue removes and returns the pending repos whose debounce has passed.
func (b *LocalRepodata) takeDue() []string {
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

// drainDue builds every repo whose wake is due and returns their names.
func (b *LocalRepodata) drainDue(ctx context.Context) []string {
	due := b.takeDue()
	for _, name := range due {
		if ctx.Err() != nil {
			break
		}
		b.refresh(ctx, name)
	}
	return due
}

// sweep refreshes every local repo, serving due wakes between repos so an
// upload is never stuck behind a full sweep.
func (b *LocalRepodata) sweep(ctx context.Context) {
	repos, err := b.store.ListLocalRPMRepos(ctx)
	if err != nil {
		slog.Error("rpm local repodata: list repos", "error", err)
		return
	}
	done := map[string]bool{}
	for _, name := range repos {
		for _, woken := range b.drainDue(ctx) {
			done[woken] = true
		}
		if ctx.Err() != nil {
			return
		}
		if done[name] {
			continue
		}
		done[name] = true
		b.refresh(ctx, name)
	}
}

func (b *LocalRepodata) refresh(ctx context.Context, name string) {
	if b.cache.Refresh(ctx, metadataSets{b.store}, name, nil, metadataBuild(b.store, b.store)) {
		notifyPublished(name)
	}
}

// serve streams a repodata file of repo's published set, never building it.
func (b *LocalRepodata) serve(w http.ResponseWriter, r *http.Request, repo, tail string) {
	// Detached so a client disconnect never cancels the DB read into a 500.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), defaultServeTimeout)
	defer cancel()
	b.cache.Serve(w, r.WithContext(sctx), r.Context(), metadataSets{b.store}, repo, tail, b.coldWait, RepodataHooks{
		AfterRead: func(unpublished bool) {
			if unpublished {
				b.Wake(repo)
			}
		},
		Invalidated: func() { b.Wake(repo) },
	})
}
