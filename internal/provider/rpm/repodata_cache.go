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

// RepodataIndex is the shared per-remote record of the current built repodata
// and the lease of the replica rebuilding it. *database.DB satisfies it.
type RepodataIndex interface {
	rpmFingerprinter
	RPMRepodata(ctx context.Context, remoteName string) (*provider.RPMRepodataIndex, error)
	ClaimRPMRepodataBuild(ctx context.Context, remoteName, owner string, lease time.Duration) (bool, error)
	PublishRPMRepodata(ctx context.Context, remoteName, owner string, idx provider.RPMRepodataIndex) (bool, error)
	ReleaseRPMRepodataBuild(ctx context.Context, remoteName, owner string, backoff, maxBackoff time.Duration) error
	AbandonRPMRepodataBuild(ctx context.Context, remoteName, owner string) error
	InvalidateRPMRepodata(ctx context.Context, remoteName, hash string) (bool, error)
}

// RepodataBlobs stores repodata files by content hash (sha256:<hex>) where every
// replica can read them.
type RepodataBlobs interface {
	Put(ctx context.Context, data []byte, contentType string) (hash string, err error)
	Open(ctx context.Context, hash string) (io.ReadCloser, int64, error)
}

var errRepodataBlobMissing = errors.New("repodata blob missing")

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
			return nil, 0, fmt.Errorf("%s: %w", hash, errRepodataBlobMissing)
		}
		return nil, 0, err
	}
	return rc, info.Size, nil
}

// sharedRepodata reports whether remote serves from the shared cache: it asked
// for cache_repodata and this process has a syncer to build and a blob store to
// read. Otherwise repodata is generated per request.
func (p *GitHubProvider) sharedRepodata(remote models.Remote, store provider.RemoteMetadataStore) (RepodataIndex, bool) {
	if !remote.CacheRepodata || p.syncer == nil || p.blobs == nil {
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

// serveSharedRepodata streams a file of the published set, however stale. It
// never builds: a remote with nothing published yet gets a retryable 503 while
// the background syncer builds it.
func (p *GitHubProvider) serveSharedRepodata(w http.ResponseWriter, r *http.Request, remote models.Remote, idx RepodataIndex, tail string) {
	file, ok := repodataFileFor(tail)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	cur, err := p.awaitRepodata(r.Context(), remote, idx)
	if err != nil {
		writeMetadataError(w, remote.Name, err)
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
	body, size, err := p.blobs.Open(octx, hash)
	if err != nil {
		slog.Warn("github_rpm: open shared repodata", "remote", remote.Name, "error", err)
		if errors.Is(err, errRepodataBlobMissing) {
			if current, _ := file.pick(cur); hash != current {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			invalidated, ierr := idx.InvalidateRPMRepodata(r.Context(), remote.Name, hash)
			if ierr != nil {
				slog.Warn("github_rpm: invalidate shared repodata", "remote", remote.Name, "error", ierr)
			}
			if invalidated {
				p.syncer.enqueue(remote, false)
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

// awaitRepodata returns the published repodata, waiting up to coldWait for a
// first build. It returns nil with no error if none lands in time. It queues a
// refresh, and a prime while nothing is published and no rows are stored yet,
// so a sync_interval remote created inside its current slot still scans now
// instead of in its next slot. A remote with rows whose build is failing gets a
// plain refresh, which builds it without forcing a GitHub scan.
func (p *GitHubProvider) awaitRepodata(ctx context.Context, remote models.Remote, idx RepodataIndex) (*provider.RPMRepodataIndex, error) {
	cur, err := idx.RPMRepodata(ctx, remote.Name)
	prime := false
	if err == nil && cur == nil {
		count, _, ferr := idx.RPMMetadataFingerprint(ctx, remote.Name)
		prime = ferr == nil && count == 0
	}
	p.syncer.enqueue(remote, prime)
	deadline := time.Now().Add(p.coldWait)
	for err == nil && cur == nil && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(repodataPollEvery):
		}
		cur, err = idx.RPMRepodata(ctx, remote.Name)
	}
	return cur, err
}

func retryLater(w http.ResponseWriter, msg string) {
	w.Header().Set("Retry-After", "5")
	http.Error(w, msg, http.StatusServiceUnavailable)
}

// repodataUnpublished reports whether a cache_repodata remote has no published
// set yet. A read error reports false, leaving the build to its usual turn.
func (s *Syncer) repodataUnpublished(ctx context.Context, remote models.Remote) bool {
	idx, ok := s.store.(RepodataIndex)
	if !ok || s.prov.blobs == nil {
		return false
	}
	cur, err := idx.RPMRepodata(ctx, remote.Name)
	return err == nil && cur == nil
}

// refreshRepodata rebuilds a cache_repodata remote's shared repodata when its
// rpm_metadata moved since the last build. The DB lease makes this one task per
// remote across replicas; a replica that loses the claim, or whose remote is
// still backing off a failed build, does nothing.
func (s *Syncer) refreshRepodata(ctx context.Context, remote models.Remote) {
	idx, ok := s.store.(RepodataIndex)
	if !ok || s.prov.blobs == nil {
		return
	}
	claimed, err := idx.ClaimRPMRepodataBuild(ctx, remote.Name, s.owner, repodataBuildLease)
	if err != nil {
		slog.Error("github_rpm syncer: claim repodata build", "remote", remote.Name, "error", err)
		return
	}
	if !claimed {
		return
	}

	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, repodataBuildTimeout)
	defer cancel()
	var published bool
	err = provider.Recover(func() (err error) {
		published, err = s.buildSharedRepodata(bctx, idx, remote.Name)
		return err
	})
	if err != nil {
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer relCancel()
		if ctx.Err() != nil {
			slog.Info("github_rpm syncer: repodata build cancelled", "remote", remote.Name, "error", err)
			if err := idx.AbandonRPMRepodataBuild(relCtx, remote.Name, s.owner); err != nil {
				slog.Warn("github_rpm syncer: free repodata lease", "remote", remote.Name, "error", err)
			}
			return
		}
		slog.Error("github_rpm syncer: build repodata", "remote", remote.Name, "error", err)
		if err := idx.ReleaseRPMRepodataBuild(relCtx, remote.Name, s.owner, repodataRetryBase, repodataRetryMax); err != nil {
			slog.Warn("github_rpm syncer: release repodata lease", "remote", remote.Name, "error", err)
		}
		return
	}
	if !published {
		slog.Warn("github_rpm syncer: repodata lease lost before publish", "remote", remote.Name)
		return
	}
	slog.Info("github_rpm syncer: repodata built", "remote", remote.Name, "duration_ms", time.Since(start).Milliseconds())
}

func (s *Syncer) buildSharedRepodata(ctx context.Context, idx RepodataIndex, name string) (bool, error) {
	count, maxID, err := idx.RPMMetadataFingerprint(ctx, name)
	if err != nil {
		return false, err
	}
	// Rows read after the fingerprint can only be newer than it, so the worst
	// case is one extra rebuild.
	metas, err := s.store.ListRPMMetadataEntries(ctx, name)
	if err != nil {
		return false, err
	}
	rd := buildRepodata(metas)
	rec := provider.RPMRepodataIndex{Count: count, MaxID: maxID}
	for _, f := range []struct {
		dst  *string
		data []byte
		ct   string
	}{
		{&rec.Primary, rd.primary, "application/gzip"},
		{&rec.Filelists, rd.filelists, "application/gzip"},
		{&rec.Other, rd.other, "application/gzip"},
		{&rec.Repomd, rd.repomd, "application/xml"},
	} {
		if *f.dst, err = s.prov.blobs.Put(ctx, f.data, f.ct); err != nil {
			return false, err
		}
	}
	return idx.PublishRPMRepodata(ctx, name, s.owner, rec)
}
