package rpm

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
)

const (
	// localRepodataEvery is how often each replica sweeps every local rpm repo
	// for a changed package set. Uploads and deletes wake the builder sooner.
	localRepodataEvery = 30 * time.Second
	// localColdWait bounds how long a request for a never-built repo waits for
	// the build it wakes before a retryable 503.
	localColdWait  = 5 * time.Second
	localWakeDepth = 64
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
	cache    *repodataCache
	every    time.Duration
	coldWait time.Duration
	wake     chan string
}

// NewLocalRepodata builds the local repodata builder and binds it to the
// registered rpm provider, so local repos serve from the shared cache. Call
// Run to start it.
func NewLocalRepodata(store LocalRepodataStore, blobs RepodataBlobs) *LocalRepodata {
	b := newLocalRepodata(store, blobs)
	localProvider.local = b
	return b
}

func newLocalRepodata(store LocalRepodataStore, blobs RepodataBlobs) *LocalRepodata {
	return &LocalRepodata{
		store:    store,
		cache:    newRepodataCache(blobs, leaseOwner()),
		every:    localRepodataEvery,
		coldWait: localColdWait,
		wake:     make(chan string, localWakeDepth),
	}
}

// Run sweeps every local rpm repo at boot and then every interval, and builds
// woken repos in between, until ctx is canceled.
func (b *LocalRepodata) Run(ctx context.Context) {
	slog.Info("rpm local repodata builder started", "every", b.every, "owner", b.cache.owner)
	b.sweep(ctx)
	ticker := time.NewTicker(b.every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			slog.Info("rpm local repodata builder stopped")
			return
		case <-ticker.C:
			b.sweep(ctx)
		case name := <-b.wake:
			b.refresh(ctx, name)
		}
	}
}

// Wake asks for repo to be rebuilt soon. It never blocks: when the queue is
// full the next sweep picks the change up.
func (b *LocalRepodata) Wake(repo string) {
	if b == nil {
		return
	}
	select {
	case b.wake <- repo:
	default:
	}
}

func (b *LocalRepodata) sweep(ctx context.Context) {
	repos, err := b.store.ListLocalRPMRepos(ctx)
	if err != nil {
		slog.Error("rpm local repodata: list repos", "error", err)
		return
	}
	for _, name := range repos {
		if ctx.Err() != nil {
			return
		}
		b.refresh(ctx, name)
	}
}

func (b *LocalRepodata) refresh(ctx context.Context, name string) {
	b.cache.refresh(ctx, b.store, b.store, name)
}

// serve streams a repodata file of repo's published set, never building it.
func (b *LocalRepodata) serve(w http.ResponseWriter, r *http.Request, repo, tail string) {
	// Detached so a client disconnect never cancels the DB read into a 500.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), defaultServeTimeout)
	defer cancel()
	b.cache.serve(w, r.WithContext(sctx), b.store, repo, tail, b.coldWait, repodataHooks{
		afterRead: func(unpublished bool) {
			if unpublished {
				b.Wake(repo)
			}
		},
		invalidated: func() { b.Wake(repo) },
	})
}
