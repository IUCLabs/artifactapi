package rpm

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
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/storage"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const (
	// repodataBuildLease outlives repodataBuildTimeout so a live build never
	// loses its lease, while a crashed replica's lease still expires.
	repodataBuildLease   = 5 * time.Minute
	repodataBuildTimeout = 4 * time.Minute
	repodataPollEvery    = 400 * time.Millisecond
	// repodataCopyTimeout bounds streaming one file to a slow client, within the server's 300s WriteTimeout.
	repodataCopyTimeout = 290 * time.Second
	repodataRetryBase   = 30 * time.Second
	repodataRetryMax    = 10 * time.Minute
)

// RepodataSets is a name-keyed shared record of the current built repodata set
// and the lease of the replica rebuilding it. ClaimRPMRepodataBuild takes the
// lease only when name's published set was built from a fingerprint other than
// fingerprint, which Refresh reads once and also hands to the build and
// records on publish. A virtual's store adapts its own rows to it.
type RepodataSets interface {
	RPMRepodata(ctx context.Context, name string) (*provider.RPMRepodataIndex, error)
	ClaimRPMRepodataBuild(ctx context.Context, name, fingerprint, owner string, lease time.Duration) (bool, error)
	PublishRPMRepodata(ctx context.Context, name, owner string, idx provider.RPMRepodataIndex) (bool, error)
	ReleaseRPMRepodataBuild(ctx context.Context, name, owner string, backoff, maxBackoff time.Duration) error
	AbandonRPMRepodataBuild(ctx context.Context, name, owner string) error
	InvalidateRPMRepodata(ctx context.Context, name, hash string) (bool, error)
}

// RepodataIndex is the shared per-repo record built from rpm_metadata.
// *database.DB satisfies it; metadataSets adapts it to RepodataSets.
type RepodataIndex interface {
	rpmFingerprinter
	RPMRepodata(ctx context.Context, name string) (*provider.RPMRepodataIndex, error)
	ClaimRPMRepodataBuild(ctx context.Context, name, owner string, lease time.Duration) (bool, error)
	PublishRPMRepodata(ctx context.Context, name, owner string, idx provider.RPMRepodataIndex) (bool, error)
	ReleaseRPMRepodataBuild(ctx context.Context, name, owner string, backoff, maxBackoff time.Duration) error
	AbandonRPMRepodataBuild(ctx context.Context, name, owner string) error
	InvalidateRPMRepodata(ctx context.Context, name, hash string) (bool, error)
}

// metadataSets adapts a RepodataIndex to RepodataSets. Its claim compares
// rpm_metadata's generation in SQL as it takes the lease, so it runs with no
// fingerprint func and its build reads the generation itself: reading it ahead
// of the claim would add a query to every poll and move a read error ahead of
// the lease, losing its backoff.
type metadataSets struct{ RepodataIndex }

func (s metadataSets) ClaimRPMRepodataBuild(ctx context.Context, name, _, owner string, lease time.Duration) (bool, error) {
	return s.RepodataIndex.ClaimRPMRepodataBuild(ctx, name, owner, lease)
}

// RepodataFiles is one built set's file bodies. Generation is recorded on
// publish as the rpm_metadata state the set was built from.
type RepodataFiles struct {
	Generation                        int64
	Repomd, Primary, Filelists, Other []byte
}

// RepodataFingerprintFunc reads name's current fingerprint: the state a build
// would read, cheaply summarised.
type RepodataFingerprintFunc func(ctx context.Context, name string) (string, error)

// RepodataBuildFunc builds name's set from the state fingerprint summarises.
// Its data is read after fingerprint was, so a concurrent change costs at most
// one extra rebuild.
type RepodataBuildFunc func(ctx context.Context, name, fingerprint string) (RepodataFiles, error)

// RepodataBlobs stores repodata files by content hash (sha256:<hex>) where every
// replica can read them.
type RepodataBlobs interface {
	Put(ctx context.Context, data []byte, contentType string) (hash string, err error)
	Open(ctx context.Context, hash string) (io.ReadCloser, int64, error)
}

// ErrRepodataBlobMissing is wrapped by Open when a blob is gone from the store.
var ErrRepodataBlobMissing = errors.New("repodata blob missing")

type blobRecorder interface {
	UpsertRecentBlob(ctx context.Context, contentHash, s3Key string, sizeBytes int64, contentType string) error
}

type s3RepodataBlobs struct {
	s3  *storage.S3
	cas *storage.CAS
	db  blobRecorder
}

// NewS3RepodataBlobs stores repodata as CAS blobs recorded in the blobs table,
// so gc treats them like any other object.
func NewS3RepodataBlobs(s3 *storage.S3, db blobRecorder) RepodataBlobs {
	return &s3RepodataBlobs{s3: s3, cas: storage.NewCAS(s3), db: db}
}

// Put restarts the row's gc grace before CAS can skip uploading an existing object a sweep is about to reap.
func (b *s3RepodataBlobs) Put(ctx context.Context, data []byte, contentType string) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	hash := "sha256:" + digest
	if err := b.db.UpsertRecentBlob(ctx, hash, storage.BlobKey(digest), int64(len(data)), contentType); err != nil {
		return "", err
	}
	if _, err := b.cas.Store(ctx, bytes.NewReader(data), contentType); err != nil {
		return "", err
	}
	return hash, nil
}

func (b *s3RepodataBlobs) Open(ctx context.Context, hash string) (io.ReadCloser, int64, error) {
	rc, info, err := b.s3.RequestPath().Download(ctx, storage.BlobKey(strings.TrimPrefix(hash, "sha256:")))
	if err != nil {
		if storage.IsNoSuchKey(err) {
			return nil, 0, fmt.Errorf("%s: %w", hash, ErrRepodataBlobMissing)
		}
		return nil, 0, err
	}
	return rc, info.Size, nil
}

// RepodataCache serves and builds shared repodata: sets of content-addressed
// blobs named by a per-name DB row and rebuilt under that row's lease.
// GitHubProvider uses it for cache_repodata remotes, Provider for every local
// repo.
type RepodataCache struct {
	blobs RepodataBlobs
	owner string
}

// NewRepodataCache serves and builds sets in blobs, leasing builds as owner.
func NewRepodataCache(blobs RepodataBlobs, owner string) *RepodataCache {
	return &RepodataCache{blobs: blobs, owner: owner}
}

var onPublish atomic.Pointer[func(repo string)]

// OnPublish registers f to learn of each local or github_rpm repo whose shared
// repodata this process published, replacing any earlier f. Its unregister
// clears f only while f is still the one registered.
func OnPublish(f func(repo string)) (unregister func()) {
	p := &f
	onPublish.Store(p)
	return func() { onPublish.CompareAndSwap(p, nil) }
}

func notifyPublished(repo string) {
	if f := onPublish.Load(); f != nil {
		(*f)(repo)
	}
}

// WakeRepodata asks this process's builder of remote's shared repodata to
// rebuild it soon. It does nothing when no builder runs here.
func WakeRepodata(remote models.Remote) {
	switch {
	case remote.RepoType == models.RepoTypeLocal && remote.PackageType == models.PackageRPM:
		if p, err := provider.Get(models.PackageRPM); err == nil {
			if rp, ok := p.(*Provider); ok {
				rp.local.Load().Wake(remote.Name)
			}
		}
	case remote.PackageType == models.PackageGitHubRPM && remote.CacheRepodata:
		if s := gitHubProvider.syncer; s != nil {
			s.enqueue(remote, false)
		}
	}
}

// LeaseOwner is a per-replica build lease identity for NewRepodataCache.
func LeaseOwner() string { return leaseOwner() }

// RepodataHooks lets the caller queue background work: AfterRead runs once the
// published set has been read, and Invalidated after a missing blob forced a
// rebuild. Either may be nil.
type RepodataHooks struct {
	AfterRead   func(unpublished bool)
	Invalidated func()
}

// sharedRepodata reports whether remote serves from the shared cache: it asked
// for cache_repodata and this process has a syncer to build and a blob store to
// read. Otherwise repodata is generated per request.
func (p *GitHubProvider) sharedRepodata(remote models.Remote, store provider.RemoteMetadataStore) (RepodataIndex, bool) {
	if !remote.CacheRepodata || p.syncer == nil || p.repodata == nil {
		return nil, false
	}
	idx, ok := store.(RepodataIndex)
	return idx, ok
}

// repodataFile is one kind of repodata file. A data file's href prefix is its
// sha256, which is also its blob key, so a request resolves only to the current
// or previous set's file of that hash: a client holding the previous repomd
// gets the bytes it expects, and no other blob is ever opened by request.
type repodataFile struct {
	name        string
	contentType string
	pick        func(*provider.RPMRepodataIndex) (cur, prev string)
}

func repodataFileFor(tail string) (repodataFile, bool) {
	if tail == "repomd.xml" {
		return repodataFile{tail, "application/xml", func(i *provider.RPMRepodataIndex) (string, string) { return i.Repomd, "" }}, true
	}
	for _, f := range []repodataFile{
		{"primary", "application/gzip", func(i *provider.RPMRepodataIndex) (string, string) { return i.Primary, i.PrevPrimary }},
		{"filelists", "application/gzip", func(i *provider.RPMRepodataIndex) (string, string) { return i.Filelists, i.PrevFilelists }},
		{"other", "application/gzip", func(i *provider.RPMRepodataIndex) (string, string) { return i.Other, i.PrevOther }},
	} {
		if strings.HasSuffix(tail, "-"+f.name+".xml.gz") {
			return f, true
		}
	}
	return repodataFile{}, false
}

func (f repodataFile) hash(idx *provider.RPMRepodataIndex, tail string) (string, bool) {
	cur, prev := f.pick(idx)
	if f.name == "repomd.xml" {
		return cur, true
	}
	want := "sha256:" + strings.TrimSuffix(tail, "-"+f.name+".xml.gz")
	return want, want == cur || want == prev
}

// Serve streams the repodata file tail of name's published set, however stale.
// It never builds: a name with nothing published after coldWait gets a
// retryable 503 while the background builder catches up. r carries the
// detached context for DB reads; client is the inbound request's, which ends
// the cold wait.
func (c *RepodataCache) Serve(w http.ResponseWriter, r *http.Request, client context.Context, idx RepodataSets, name, tail string, coldWait time.Duration, hooks RepodataHooks) {
	file, ok := repodataFileFor(tail)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	cur, err := c.await(r.Context(), client, idx, name, coldWait, hooks.AfterRead)
	if err != nil {
		writeMetadataError(w, name, err)
		return
	}
	if cur == nil {
		retryLater(w, "metadata is being prepared, retry shortly")
		return
	}
	hash, ok := file.hash(cur, tail)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// The body outlives the serve timeout on a large file; a gone client or the copy deadline ends it instead.
	octx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), repodataCopyTimeout)
	defer cancel()
	body, size, err := c.blobs.Open(octx, hash)
	if err != nil {
		slog.Warn("rpm repodata: open shared repodata", "repo", name, "error", err)
		if errors.Is(err, ErrRepodataBlobMissing) {
			if current, _ := file.pick(cur); hash != current {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			invalidated, ierr := idx.InvalidateRPMRepodata(r.Context(), name, hash)
			if ierr != nil {
				slog.Warn("rpm repodata: invalidate shared repodata", "repo", name, "error", ierr)
			}
			if invalidated && hooks.Invalidated != nil {
				hooks.Invalidated()
			}
		}
		retryLater(w, "metadata unavailable, retry shortly")
		return
	}
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Type", file.contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, body)
}

// await returns the published repodata, waiting up to coldWait for a first
// build. It returns nil with no error if none lands in time or the client goes.
func (c *RepodataCache) await(ctx, client context.Context, idx RepodataSets, name string, coldWait time.Duration, afterRead func(unpublished bool)) (*provider.RPMRepodataIndex, error) {
	cur, err := idx.RPMRepodata(ctx, name)
	if afterRead != nil {
		afterRead(err == nil && cur == nil)
	}
	deadline := time.Now().Add(coldWait)
	for err == nil && cur == nil && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-client.Done():
			return nil, nil
		case <-time.After(repodataPollEvery):
		}
		cur, err = idx.RPMRepodata(ctx, name)
	}
	return cur, err
}

func retryLater(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, msg, http.StatusServiceUnavailable)
}

// Unpublished reports whether name has no published set yet. A read error
// reports false, leaving the build to its usual turn.
func (c *RepodataCache) Unpublished(ctx context.Context, idx RepodataSets, name string) bool {
	cur, err := idx.RPMRepodata(ctx, name)
	return err == nil && cur == nil
}

// Refresh rebuilds name's shared repodata with build when idx's claim finds it
// stale. fingerprint, when set, is read once before the claim; a read error is
// logged and the name retried on its next turn, with no lease taken to back
// off. The DB lease makes this one task per name across replicas; a replica
// that loses the claim, or whose name is still backing off a failed build,
// does nothing. It reports whether it published a new set.
func (c *RepodataCache) Refresh(ctx context.Context, idx RepodataSets, name string, fingerprint RepodataFingerprintFunc, build RepodataBuildFunc) bool {
	var fp string
	if fingerprint != nil {
		var err error
		if fp, err = fingerprint(ctx, name); err != nil {
			slog.Error("rpm repodata: fingerprint", "repo", name, "error", err)
			return false
		}
	}
	claimed, err := idx.ClaimRPMRepodataBuild(ctx, name, fp, c.owner, repodataBuildLease)
	if err != nil {
		slog.Error("rpm repodata: claim build", "repo", name, "error", err)
		return false
	}
	if !claimed {
		return false
	}

	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, repodataBuildTimeout)
	defer cancel()
	var published bool
	err = provider.Recover(func() (err error) {
		published, err = c.build(bctx, idx, name, fp, build)
		return err
	})
	if err != nil {
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer relCancel()
		if ctx.Err() != nil {
			slog.Info("rpm repodata: build cancelled", "repo", name, "error", err)
			if err := idx.AbandonRPMRepodataBuild(relCtx, name, c.owner); err != nil {
				slog.Warn("rpm repodata: free lease", "repo", name, "error", err)
			}
			return false
		}
		slog.Error("rpm repodata: build", "repo", name, "error", err)
		if err := idx.ReleaseRPMRepodataBuild(relCtx, name, c.owner, repodataRetryBase, repodataRetryMax); err != nil {
			slog.Warn("rpm repodata: release lease", "repo", name, "error", err)
		}
		return false
	}
	if !published {
		slog.Warn("rpm repodata: lease lost before publish", "repo", name)
		return false
	}
	slog.Info("rpm repodata: built", "repo", name, "duration_ms", time.Since(start).Milliseconds())
	return true
}

func (c *RepodataCache) build(ctx context.Context, idx RepodataSets, name, fingerprint string, build RepodataBuildFunc) (bool, error) {
	files, err := build(ctx, name, fingerprint)
	if err != nil {
		return false, err
	}
	rec := provider.RPMRepodataIndex{Generation: files.Generation, Fingerprint: fingerprint}
	for _, f := range []struct {
		dst  *string
		data []byte
		ct   string
	}{
		{&rec.Primary, files.Primary, "application/gzip"},
		{&rec.Filelists, files.Filelists, "application/gzip"},
		{&rec.Other, files.Other, "application/gzip"},
		{&rec.Repomd, files.Repomd, "application/xml"},
	} {
		if *f.dst, err = c.blobs.Put(ctx, f.data, f.ct); err != nil {
			return false, err
		}
	}
	return idx.PublishRPMRepodata(ctx, name, c.owner, rec)
}

// metadataBuild builds a repo's set from its rpm_metadata rows. It runs under
// metadataSets, so it reads the generation itself rather than taking one.
func metadataBuild(fp rpmFingerprinter, rows provider.RPMMetadataReader) RepodataBuildFunc {
	return func(ctx context.Context, name, _ string) (RepodataFiles, error) {
		_, gen, err := fp.RPMMetadataFingerprint(ctx, name)
		if err != nil {
			return RepodataFiles{}, err
		}
		// Generation and rows commit together, so rows read after it are at least
		// as new; the worst case is one extra rebuild.
		metas, err := rows.ListRPMMetadataEntries(ctx, name)
		if err != nil {
			return RepodataFiles{}, err
		}
		rd := buildRepodata(metas)
		return RepodataFiles{Generation: gen, Repomd: rd.repomd, Primary: rd.primary, Filelists: rd.filelists, Other: rd.other}, nil
	}
}
