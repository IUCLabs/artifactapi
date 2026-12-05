package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/cache"
	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	"github.com/IUCLabs/artifactapi/internal/storage"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

const fetchLockTTL = 30 * time.Second

// staleRetryWindow caps how long a copy served stale stays fresh before upstream is retried.
const staleRetryWindow = 60 * time.Second

const (
	accessLogBufferSize = 4096
	accessLogBatchSize  = 128
	accessLogFlushEvery = 2 * time.Second
)

type Engine struct {
	db        *database.DB
	cache     *cache.Redis
	store     *storage.S3
	cas       *storage.CAS
	circuit   *CircuitBreaker
	accessLog chan database.AccessLogEntry
	// rrCounters holds a per-remote round-robin cursor (remoteName ->
	// *atomic.Uint64) used to rotate the starting mirror across upstream base
	// URLs. Distribution is per-replica and approximate, which is fine.
	rrCounters sync.Map
	// inflight holds a per-remote, per-upstream-URL in-flight request gauge
	// (key "remoteName\x00baseURL" -> *atomic.Int64) used by the least_conn
	// mirror strategy to prefer the mirror currently handling the fewest
	// requests. Per-replica and approximate, which is fine.
	inflight sync.Map
	// evictLockWait bounds how long Evict waits on a held fetch lock.
	evictLockWait time.Duration
	creds         *credentials
}

func NewEngine(db *database.DB, c *cache.Redis, s *storage.S3) *Engine {
	store := s.RequestPath()
	e := &Engine{
		db:        db,
		cache:     c,
		store:     store,
		cas:       storage.NewCAS(store),
		circuit:   NewCircuitBreaker(c),
		accessLog: make(chan database.AccessLogEntry, accessLogBufferSize),

		evictLockWait: fetchLockTTL,
	}
	go e.runAccessLogWriter()
	return e
}

// runAccessLogWriter drains the access-log channel and writes rows in batches,
// replacing a goroutine-per-request insert. It runs for the process lifetime;
// access logs are best-effort telemetry, so a small tail may be lost on abrupt
// shutdown.
func (e *Engine) runAccessLogWriter() {
	ticker := time.NewTicker(accessLogFlushEvery)
	defer ticker.Stop()

	batch := make([]database.AccessLogEntry, 0, accessLogBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := e.db.InsertAccessLogBatch(ctx, batch); err != nil {
			slog.Warn("access log batch insert failed", "error", err, "count", len(batch))
		}
		cancel()
		batch = batch[:0]
	}

	for {
		select {
		case entry := <-e.accessLog:
			batch = append(batch, entry)
			if len(batch) >= accessLogBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

type FetchResult struct {
	Reader      io.ReadCloser
	ContentType string
	Size        int64
	Source      string // "cache" or "remote"
	Mutability  string // "mutable" or "immutable"
	outcome     string
}

func (e *Engine) Fetch(ctx context.Context, remote models.Remote, path string, prov provider.Provider, clientHeaders ...http.Header) (*FetchResult, error) {
	class := NewClassifier(prov).Classify(remote, path)
	mutability := mutabilityOf(class, prov, path)
	result, err := e.fetch(ctx, remote, path, prov, class, clientHeaders...)
	outcome := ""
	if err == nil {
		result.Mutability = mutability
		outcome = result.outcome
	}
	countCacheResult(ctx, remote, mutability, outcome, err)
	return result, err
}

type uncountedKey struct{}

// WithoutCacheMetrics marks ctx so Fetch and Head leave cache_results_total alone.
func WithoutCacheMetrics(ctx context.Context) context.Context {
	return context.WithValue(ctx, uncountedKey{}, true)
}

// countCacheResult records outcome, or the failure class of err when it is set.
func countCacheResult(ctx context.Context, remote models.Remote, mutability, outcome string, err error) {
	if ctx.Value(uncountedKey{}) != nil {
		return
	}
	if err != nil {
		outcome = failureOutcome(ctx, err)
	}
	metrics.CacheResults.WithLabelValues(remote.Name, string(remote.PackageType), mutability, outcome).Inc()
}

// CountFailure counts a request for path that failed with err before reaching Fetch or Head.
func CountFailure(ctx context.Context, remote models.Remote, prov provider.Provider, path string, err error) {
	countCacheResult(ctx, remote, Mutability(remote, prov, path), "", err)
}

// CountPassthrough counts an uncached request answered with upstream status,
// or failed with err.
func CountPassthrough(ctx context.Context, remote models.Remote, mutability string, status int, err error) {
	if err == nil && status >= http.StatusBadRequest {
		err = &ProxyError{Status: status}
	}
	countCacheResult(ctx, remote, mutability, cacheMiss, err)
}

// failureOutcome maps a fetch error to its cache_results_total result label.
func failureOutcome(ctx context.Context, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return cacheCanceled
	}
	if errors.Is(err, provider.ErrUpstreamNotFound) {
		return cacheNotFound
	}
	if errors.Is(err, provider.ErrUpstreamPending) {
		return cachePending
	}
	if errors.Is(err, errDenied) || Quarantined(err) {
		return cacheDenied
	}
	if errors.Is(err, errCircuitOpen) || errors.Is(err, errPassthroughCircuitOpen) {
		return cacheCircuitOpen
	}
	var pe *ProxyError
	if errors.As(err, &pe) {
		switch {
		case pe.Status == http.StatusNotFound || pe.Status == http.StatusGone:
			return cacheNotFound
		case pe.Status >= 400 && pe.Status < 500:
			return cacheClientError
		}
	}
	return cacheError
}

// Mutability labels path on remote as the cache classifies it.
func Mutability(remote models.Remote, prov provider.Provider, path string) string {
	return mutabilityOf(NewClassifier(prov).Classify(remote, path), prov, path)
}

// mutabilityOf labels a fetch; a denied path keeps its provider verdict.
func mutabilityOf(class Classification, prov provider.Provider, path string) string {
	if class == ClassDenied {
		bare, _, _ := strings.Cut(path, "?")
		return metrics.Mutability(prov.Classify(bare) == provider.Mutable)
	}
	return metrics.Mutability(class == ClassMutable)
}

const (
	cacheHit         = "hit"
	cacheCoalesced   = "coalesced"
	cacheRevalidated = "revalidated"
	cacheStale       = "stale"
	cacheMiss        = "miss"
	cacheDenied      = "denied"
	cacheCanceled    = "canceled"
	cacheNotFound    = "notfound"
	cachePending     = "pending"
	cacheClientError = "client_error"
	cacheCircuitOpen = "circuit_open"
	cacheError       = "error"
)

var (
	errDenied      = &ProxyError{Status: http.StatusForbidden, Message: "access denied"}
	ErrDenied      = errDenied
	errCircuitOpen = &ProxyError{Status: http.StatusServiceUnavailable, Message: "upstream circuit open"}

	errPassthroughCircuitOpen = &ProxyError{Status: http.StatusBadGateway, Message: "upstream circuit open"}
)

// served logs the access and records the cache outcome for Fetch to count.
func (e *Engine) served(remote models.Remote, path string, result *FetchResult, outcome string, upstreamMS int) *FetchResult {
	cached := outcome != cacheMiss
	if cached {
		result.Source = "cache"
	}
	e.logAccess(remote.Name, path, cached, result.Size, upstreamMS)
	result.outcome = outcome
	return result
}

func (e *Engine) fetch(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification, clientHeaders ...http.Header) (*FetchResult, error) {
	if class == ClassDenied {
		return nil, errDenied
	}

	ttl := e.ttlFor(remote, class)

	fresh, err := e.cache.CheckTTL(ctx, remote.Name, path)
	if err != nil {
		slog.Warn("redis check failed, treating as miss", "error", err)
	}

	// While the probe reports the store down, misses stream from upstream with no store calls.
	up := e.cache.StoreUp(ctx)

	if fresh && up {
		result, err := e.serveFromStore(ctx, remote, path)
		if err == nil {
			return e.served(remote, path, result, cacheHit, 0), nil
		}
		slog.Warn("cache hit but S3 miss, re-fetching", "remote", remote.Name, "path", path)
	}

	token, err := e.cache.AcquireLock(ctx, remote.BreakerName(), path, fetchLockTTL)
	if err != nil {
		slog.Warn("lock acquire failed", "error", err)
	}
	locked := token != ""

	if !locked && up {
		// Another request holds the fetch lock. Poll the store until the leader
		// populates it rather than immediately racing to fetch upstream too; a
		// cold-cache stampede otherwise hits upstream once per waiter.
		if result := e.waitForStore(ctx, remote, path); result != nil {
			return e.served(remote, path, result, cacheCoalesced, 0), nil
		}
	}

	if locked {
		defer func() { _ = e.cache.ReleaseLock(context.WithoutCancel(ctx), remote.BreakerName(), path, token) }()
	}

	remote, err = e.withCredentials(ctx, remote)
	if err != nil {
		if remote.StaleOnError {
			if stale := e.serveStale(ctx, remote, path, up, err); stale != nil {
				_ = e.cache.SetTTL(ctx, remote.Name, path, staleTTL(ttl))
				return stale, nil
			}
		}
		return nil, err
	}

	if up && class == ClassMutable && remote.CheckMutable {
		etag, _ := e.cache.GetETag(ctx, remote.Name, path)
		if etag != "" {
			notModified, err := e.checkUpstream(ctx, remote, path, etag, prov)
			if err == nil && notModified {
				_ = e.cache.SetTTL(ctx, remote.Name, path, ttl)
				_ = e.cache.SetETag(ctx, remote.Name, path, etag, etagTTL(ttl))
				result, err := e.serveFromStore(ctx, remote, path)
				if err == nil {
					return e.served(remote, path, result, cacheRevalidated, 0), nil
				}
			}
		}
	}

	var fwdHeaders http.Header
	if len(clientHeaders) > 0 && clientHeaders[0] != nil {
		fwdHeaders = clientHeaders[0]
	}

	// Short-circuit upstream calls when the remote's breaker is open: serve
	// stale from the store if we have it, otherwise fail fast rather than
	// hammering a known-bad upstream.
	if e.circuit.IsOpen(ctx, remote.BreakerName()) {
		if !up {
			return nil, errCircuitOpen
		}
		if stale, serr := e.serveFromStore(ctx, remote, path); serr == nil {
			slog.Warn("circuit open, serving stale", "remote", remote.Name, "path", path)
			return e.served(remote, path, stale, cacheStale, 0), nil
		}
		return nil, errCircuitOpen
	}

	start := time.Now()
	result, err := e.fetchFromUpstream(ctx, remote, path, prov, class, ttl, fwdHeaders, up)
	upstreamMS := int(time.Since(start).Milliseconds())
	if err != nil {
		e.rejectedCredentials(remote, err)
		if isNetworkError(err) {
			e.circuit.RecordFailure(ctx, remote.BreakerName())
		}
		if (remote.StaleOnError && (isNetworkError(err) || upstreamStatus(err) >= 500)) || upstreamStatus(err) == http.StatusTooManyRequests {
			if stale := e.serveStale(ctx, remote, path, up, err); stale != nil {
				_ = e.cache.SetTTL(ctx, remote.Name, path, staleTTL(ttl))
				return stale, nil
			}
		}
		return nil, err
	}

	e.circuit.RecordSuccess(ctx, remote.BreakerName())
	return e.served(remote, path, result, cacheMiss, upstreamMS), nil
}

// serveStale returns the stored copy of path after an upstream failure, or nil
// when the store is down or holds no copy.
func (e *Engine) serveStale(ctx context.Context, remote models.Remote, path string, up bool, cause error) *FetchResult {
	if !up {
		return nil
	}
	stale, err := e.serveFromStore(ctx, remote, path)
	if err != nil {
		return nil
	}
	slog.Warn("serving stale on upstream error", "remote", remote.Name, "path", path, "error", cause)
	return e.served(remote, path, stale, cacheStale, 0)
}

// staleTTL is the freshness re-armed after serving stale: the path's TTL, at
// most staleRetryWindow (a 0 TTL never expires, so it gets the window too).
func staleTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 || ttl > staleRetryWindow {
		return staleRetryWindow
	}
	return ttl
}

// upstreamStatus is the HTTP status of an upstream reply carried by err, or 0.
func upstreamStatus(err error) int {
	var pe *ProxyError
	if errors.As(err, &pe) && pe.Upstream {
		return pe.Status
	}
	return 0
}

// Evict drops path from every cache layer (artifact row, index object, Redis
// freshness and ETag keys) so the next request refetches from upstream. A
// trailing "/*" evicts every path under that directory; a plain path also
// drops its forwarded-query variants ("path?...").
func (e *Engine) Evict(ctx context.Context, remoteName, path string) error {
	prefix, wildcard := strings.CutSuffix(path, "*")
	if wildcard && !strings.HasSuffix(prefix, "/") {
		return &ProxyError{Status: http.StatusBadRequest, Message: "wildcard evict must be <dir>/*"}
	}
	remote, err := e.db.GetRemote(ctx, remoteName)
	if errors.Is(err, pgx.ErrNoRows) {
		return &ProxyError{Status: http.StatusNotFound, Message: fmt.Sprintf("remote %q not found", remoteName)}
	} else if err != nil {
		return fmt.Errorf("get remote: %w", err)
	}
	if !wildcard {
		release, err := e.Lock(ctx, fetchLockName(*remote, path), path, e.evictLockWait, fetchLockTTL)
		if err != nil {
			return err
		}
		defer release()
		if err := e.db.DeleteArtifact(ctx, remoteName, path); err != nil {
			return fmt.Errorf("delete artifact: %w", err)
		}
		if err := e.store.Delete(ctx, storage.IndexKey(remoteName, path)); err != nil {
			return fmt.Errorf("delete index: %w", err)
		}
		if err := e.cache.ForgetPath(ctx, remoteName, path); err != nil {
			return err
		}
		if strings.Contains(path, "?") {
			return nil
		}
		return e.evictPrefix(ctx, remoteName, path+"?")
	}
	// ponytail: no lock for wildcards; a Fetch already in flight under the
	// prefix can re-cache its path after the evict. Per-path locks over a
	// directory would close it if that ever matters.
	return e.evictPrefix(ctx, remoteName, prefix)
}

// EvictRemote drops every path remoteName has cached from every cache layer.
func (e *Engine) EvictRemote(ctx context.Context, remoteName string) error {
	return e.evictPrefix(ctx, remoteName, "")
}

// fetchLockName is the lock identity Fetch holds for path: sumdb paths of a
// goproxy remote fetch through the derived sumdb remote.
func fetchLockName(remote models.Remote, path string) string {
	if remote.PackageType == models.PackageGoProxy && goproxy.ParseSumDB(path) != goproxy.SumDBNone {
		return goproxy.SumDBRemote(remote).BreakerName()
	}
	return remote.BreakerName()
}

// evictPrefix drops every cached path starting with prefix, including the
// forwarded-query variants ("path?...") of a single path.
func (e *Engine) evictPrefix(ctx context.Context, remoteName, prefix string) error {
	if err := e.db.DeleteArtifactsByPrefix(ctx, remoteName, prefix); err != nil {
		return fmt.Errorf("delete artifacts: %w", err)
	}
	if err := e.store.DeletePrefix(ctx, storage.IndexKey(remoteName, prefix)); err != nil {
		return fmt.Errorf("delete indexes: %w", err)
	}
	return e.cache.ForgetPrefix(ctx, remoteName, prefix)
}

// Lock takes the per-path Redis lock (the one Fetch holds) and returns its
// release. It fails with a 503 when the lock cannot be taken within wait or
// Redis errors.
func (e *Engine) Lock(ctx context.Context, remoteName, path string, wait, ttl time.Duration) (func(), error) {
	token, err := e.waitForLock(ctx, remoteName, path, wait, ttl)
	if err != nil {
		return nil, err
	}
	return func() { _ = e.cache.ReleaseLock(context.WithoutCancel(ctx), remoteName, path, token) }, nil
}

func (e *Engine) waitForLock(ctx context.Context, remoteName, path string, wait, ttl time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		token, err := e.cache.AcquireLock(ctx, remoteName, path, ttl)
		if token != "" {
			return token, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", &ProxyError{Status: http.StatusServiceUnavailable, Message: fmt.Sprintf("lock: %v", err)}
		}
		if time.Now().After(deadline) {
			return "", &ProxyError{Status: http.StatusServiceUnavailable, Message: "resource busy, retry later"}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// HeadResult carries artifact metadata for a HEAD request. There is no body.
type HeadResult struct {
	ContentType string
	Size        int64
	Source      string // "cache" or "remote"
}

// Head resolves artifact metadata without fetching or streaming the body.
// Cached artifacts/indexes are answered from the store metadata; on a miss it
// issues an upstream HEAD. It never downloads or caches the body. The outcome
// counts as a cache hit or miss.
func (e *Engine) Head(ctx context.Context, remote models.Remote, path string, prov provider.Provider) (*HeadResult, error) {
	class := NewClassifier(prov).Classify(remote, path)
	result, err := e.head(ctx, remote, path, prov, class)
	outcome := cacheMiss
	if err == nil && result.Source == "cache" {
		outcome = cacheHit
	}
	countCacheResult(ctx, remote, mutabilityOf(class, prov, path), outcome, err)
	return result, err
}

func (e *Engine) head(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification) (*HeadResult, error) {
	if class == ClassDenied {
		return nil, errDenied
	}

	if result, ok := e.headCached(ctx, remote.Name, path); ok {
		return result, nil
	}
	if s, ok := prov.(provider.UpstreamSizer); ok {
		if size := s.UpstreamSize(path); size > 0 {
			return &HeadResult{ContentType: prov.ContentType(path), Size: size, Source: "remote"}, nil
		}
	}

	remote, err := e.withCredentials(ctx, remote)
	if err != nil {
		return nil, err
	}
	res, err := e.headUpstream(ctx, remote, path, prov, class)
	if err != nil {
		e.rejectedCredentials(remote, err)
	}
	return res, err
}

// HeadCached answers a HEAD for a cached path from its artifact row or index
// object metadata, without reading the blob. ok is false on a miss, which is
// left for the Head that follows to count.
func (e *Engine) HeadCached(ctx context.Context, remote models.Remote, path string, prov provider.Provider) (*HeadResult, bool) {
	class := NewClassifier(prov).Classify(remote, path)
	if class == ClassDenied {
		return nil, false
	}
	result, ok := e.headCached(ctx, remote.Name, path)
	if ok {
		countCacheResult(ctx, remote, mutabilityOf(class, prov, path), cacheHit, nil)
	}
	return result, ok
}

func (e *Engine) headCached(ctx context.Context, remoteName, path string) (*HeadResult, bool) {
	if artifact, err := e.db.GetArtifact(ctx, remoteName, path); err == nil && artifact != nil {
		return &HeadResult{ContentType: artifact.ContentType, Size: artifact.SizeBytes, Source: "cache"}, true
	}
	if e.cache.StoreUp(ctx) {
		if info, err := e.store.Stat(ctx, storage.IndexKey(remoteName, path)); err == nil {
			return &HeadResult{ContentType: info.ContentType, Size: info.Size, Source: "cache"}, true
		}
	}
	return nil, false
}

// headUpstream issues an upstream HEAD, load-balancing across the remote's base
// URLs and failing over to the next mirror on a network error or 5xx.
func (e *Engine) headUpstream(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification) (*HeadResult, error) {
	order := e.baseURLAttemptOrder(remote)
	if len(order) == 0 {
		return nil, &ProxyError{Status: http.StatusBadGateway, Message: "no upstream base_url configured"}
	}
	var lastErr error
	for i, url := range order {
		ctr := e.beginAttempt(remote, url)
		result, err := e.headUpstreamOnce(ctx, withBaseURL(remote, url), path, prov, class)
		endAttempt(ctr)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if i < len(order)-1 && shouldFailover(err) {
			slog.Warn("upstream HEAD failed, failing over", "remote", remote.Name, "base_url", url, "error", err)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func (e *Engine) headUpstreamOnce(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification) (*HeadResult, error) {
	url := prov.UpstreamURL(remote, path)

	authHeaders, err := prov.AuthHeaders(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("auth headers: %w", err)
	}

	doHead := func(extra http.Header) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}
		for k, vv := range authHeaders {
			for _, v := range vv {
				req.Header.Add(k, v)
			}
		}
		for k, vv := range extra {
			for _, v := range vv {
				req.Header.Set(k, v)
			}
		}
		setUpstreamAccept(req, prov, path, nil)
		return clientForRemote(remote).Do(req)
	}

	resp, err := doHead(nil)
	if err != nil {
		return nil, &UpstreamError{Err: err}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		token, _, terr := fetchBearerToken(ctx, resp.Header.Get("Www-Authenticate"), remote)
		if upstreamStatus(terr) != 0 || isNetworkError(terr) {
			return nil, terr
		}
		if terr == nil && token != "" {
			resp, err = doHead(http.Header{"Authorization": []string{"Bearer " + token}})
			if err != nil {
				return nil, &UpstreamError{Err: err}
			}
		} else {
			return nil, &ProxyError{Status: http.StatusUnauthorized, Message: "upstream returned 401", Upstream: true}
		}
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &ProxyError{Status: resp.StatusCode, Message: fmt.Sprintf("upstream returned %d", resp.StatusCode), Upstream: true}
	}
	if class == ClassImmutable {
		if err := e.checkQuarantine(ctx, remote, path, resp.Header); err != nil {
			return nil, err
		}
	}

	contentType := prov.ContentType(path)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		contentType = ct
	}
	return &HeadResult{ContentType: contentType, Size: resp.ContentLength, Source: "remote"}, nil
}

// fetchFromUpstream fetches an artifact from upstream, load-balancing across the
// remote's base URLs and failing over to the next mirror on a network error or
// 5xx before returning an error.
func (e *Engine) fetchFromUpstream(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification, ttl time.Duration, clientHeaders http.Header, storeUp bool) (*FetchResult, error) {
	order := e.baseURLAttemptOrder(remote)
	if len(order) == 0 {
		return nil, &ProxyError{Status: http.StatusBadGateway, Message: "no upstream base_url configured"}
	}
	var lastErr error
	for i, url := range order {
		ctr := e.beginAttempt(remote, url)
		result, err := e.fetchFromUpstreamOnce(ctx, withBaseURL(remote, url), path, prov, class, ttl, clientHeaders, storeUp)
		endAttempt(ctr)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if i < len(order)-1 && shouldFailover(err) {
			slog.Warn("upstream fetch failed, failing over", "remote", remote.Name, "base_url", url, "error", err)
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func (e *Engine) fetchFromUpstreamOnce(ctx context.Context, remote models.Remote, path string, prov provider.Provider, class Classification, ttl time.Duration, clientHeaders http.Header, storeUp bool) (*FetchResult, error) {
	url := prov.UpstreamURL(remote, path)

	authHeaders, err := prov.AuthHeaders(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("auth headers: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	for k, vv := range authHeaders {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	setUpstreamAccept(req, prov, path, clientHeaders)

	resp, err := clientForRemote(remote).Do(req)
	if err != nil {
		return nil, &UpstreamError{Err: err}
	}

	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		token, err := e.cachedBearerToken(ctx, resp.Header.Get("Www-Authenticate"), remote)
		if upstreamStatus(err) != 0 || isNetworkError(err) {
			return nil, err
		}
		if err == nil && token != "" {
			req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			req2.Header.Set("Authorization", "Bearer "+token)
			setUpstreamAccept(req2, prov, path, clientHeaders)
			resp, err = clientForRemote(remote).Do(req2)
			if err != nil {
				return nil, &UpstreamError{Err: err}
			}
		} else {
			return nil, &ProxyError{Status: http.StatusUnauthorized, Message: "upstream returned 401", Upstream: true}
		}
	}

	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &ProxyError{Status: resp.StatusCode, Message: fmt.Sprintf("upstream returned %d", resp.StatusCode), Upstream: true}
	}

	contentType := prov.ContentType(path)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		contentType = ct
	}

	// Mutable indexes are small and may be rewritten, so buffer them in memory.
	if class == ClassMutable {
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("read upstream body: %w", err)
		}

		if rr, ok := prov.(provider.ResponseRewriter); ok {
			rewritten, err := rr.RewriteResponse(body, remote)
			if err != nil {
				return nil, fmt.Errorf("rewrite response: %w", err)
			}
			if rewritten != nil {
				body = rewritten
			}
		}

		if !storeUp {
			return &FetchResult{Reader: io.NopCloser(bytesReader(body)), ContentType: contentType, Size: int64(len(body)), Source: "remote"}, nil
		}

		s3Key := storage.IndexKey(remote.Name, path)
		if err := e.store.Upload(ctx, s3Key, bytesReader(body), int64(len(body)), contentType); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("upload index: %w", ctx.Err())
			}
			// Served uncached with no TTL, so the next request tries the store again.
			slog.Warn("object store unavailable, serving index uncached", "remote", remote.Name, "path", path, "error", err)
			return &FetchResult{Reader: io.NopCloser(bytesReader(body)), ContentType: contentType, Size: int64(len(body)), Source: "remote"}, nil
		}

		_ = e.cache.SetTTL(ctx, remote.Name, path, ttl)
		// A zero TTL never expires, so it never needs revalidating.
		if remote.CheckMutable && ttl > 0 {
			_ = e.cache.SetETag(ctx, remote.Name, path, resp.Header.Get("ETag"), etagTTL(ttl))
		}

		return &FetchResult{
			Reader:      io.NopCloser(bytesReader(body)),
			ContentType: contentType,
			Size:        int64(len(body)),
			Source:      "remote",
		}, nil
	}

	if err := e.checkQuarantine(ctx, remote, path, resp.Header); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}

	if !storeUp {
		return &FetchResult{Reader: resp.Body, ContentType: contentType, Size: resp.ContentLength, Source: "remote"}, nil
	}

	// Immutable blobs are streamed through the content-addressable store
	// (tempfile -> sha256 -> S3) so arbitrarily large artifacts never sit
	// fully in memory. Immutable content is never rewritten in the proxy path.
	casResult, err := e.cas.StoreOrSpool(ctx, resp.Body, contentType)
	_ = resp.Body.Close()
	var unavailable *storage.StoreUnavailableError
	if errors.As(err, &unavailable) {
		slog.Warn("object store unavailable, serving blob uncached", "remote", remote.Name, "path", path, "error", err)
		return &FetchResult{Reader: unavailable.Spool, ContentType: contentType, Size: unavailable.Size, Source: "remote"}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store blob: %w", err)
	}

	if err := e.db.UpsertBlob(ctx, casResult.ContentHash, casResult.S3Key, casResult.SizeBytes, contentType); err != nil {
		slog.Warn("upsert blob failed", "error", err)
	}
	if err := e.db.UpsertArtifact(ctx, remote.Name, path, casResult.ContentHash, resp.Header.Get("ETag")); err != nil {
		slog.Warn("upsert artifact failed", "error", err)
	}

	_ = e.cache.SetTTL(ctx, remote.Name, path, ttl)

	reader, info, err := e.store.Retrying().Download(ctx, casResult.S3Key)
	if err != nil {
		return nil, fmt.Errorf("serve stored blob: %w", err)
	}
	return &FetchResult{
		Reader:      reader,
		ContentType: info.ContentType,
		Size:        casResult.SizeBytes,
		Source:      "remote",
	}, nil
}

// setUpstreamAccept forwards the client's Accept unless the provider pins one.
func setUpstreamAccept(req *http.Request, prov provider.Provider, path string, clientHeaders http.Header) {
	if a, ok := prov.(provider.UpstreamAccepter); ok {
		if accept := a.UpstreamAccept(path); accept != "" {
			req.Header.Set("Accept", accept)
			return
		}
	}
	if clientHeaders != nil {
		if accept := clientHeaders.Get("Accept"); accept != "" {
			req.Header.Set("Accept", accept)
		}
	}
}

// Cached returns path from the store when it is cached and fresh, without
// taking the fetch lock or touching upstream. ok is false on a miss.
// A hit counts as a cache hit; a miss is left for the Fetch that follows.
func (e *Engine) Cached(ctx context.Context, remote models.Remote, path string, prov provider.Provider) (*FetchResult, bool) {
	class := NewClassifier(prov).Classify(remote, path)
	if class == ClassDenied {
		return nil, false
	}
	fresh, err := e.cache.CheckTTL(ctx, remote.Name, path)
	if err != nil || !fresh || !e.cache.StoreUp(ctx) {
		return nil, false
	}
	result, err := e.serveFromStore(ctx, remote, path)
	if err != nil {
		return nil, false
	}
	result = e.served(remote, path, result, cacheHit, 0)
	result.Mutability = mutabilityOf(class, prov, path)
	countCacheResult(ctx, remote, result.Mutability, cacheHit, nil)
	return result, true
}

// waitForStore polls the store for an artifact populated by the request that
// holds the fetch lock, returning it once available or nil if it does not
// appear within the wait budget (after which the caller fetches upstream
// itself). It stops early if the request context is cancelled.
func (e *Engine) waitForStore(ctx context.Context, remote models.Remote, path string) *FetchResult {
	const (
		pollInterval = 100 * time.Millisecond
		maxWait      = 5 * time.Second
	)
	deadline := time.Now().Add(maxWait)
	for {
		if result, err := e.serveFromStore(ctx, remote, path); err == nil {
			return result
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pollInterval):
		}
	}
}

func (e *Engine) serveFromStore(ctx context.Context, remote models.Remote, path string) (*FetchResult, error) {
	artifact, err := e.db.GetArtifact(ctx, remote.Name, path)
	if err == nil && artifact != nil {
		s3Key := storage.BlobKey(artifact.ContentHash[len("sha256:"):])
		reader, info, err := e.store.Download(ctx, s3Key)
		if err == nil {
			_ = e.db.TouchArtifactAccess(ctx, remote.Name, path)
			return &FetchResult{
				Reader:      reader,
				ContentType: info.ContentType,
				Size:        info.Size,
			}, nil
		}
		if !storage.IsNoSuchKey(err) {
			return nil, fmt.Errorf("not in store: %w", err)
		}
	}

	s3Key := storage.IndexKey(remote.Name, path)
	reader, info, err := e.store.Download(ctx, s3Key)
	if err != nil {
		return nil, fmt.Errorf("not in store: %w", err)
	}
	return &FetchResult{
		Reader:      reader,
		ContentType: info.ContentType,
		Size:        info.Size,
	}, nil
}

// checkUpstream issues a conditional upstream HEAD (If-None-Match), load
// balancing across the remote's base URLs and failing over to the next mirror on
// a network error or 5xx.
func (e *Engine) checkUpstream(ctx context.Context, remote models.Remote, path, etag string, prov provider.Provider) (bool, error) {
	order := e.baseURLAttemptOrder(remote)
	if len(order) == 0 {
		return false, &ProxyError{Status: http.StatusBadGateway, Message: "no upstream base_url configured"}
	}
	var lastErr error
	for i, url := range order {
		ctr := e.beginAttempt(remote, url)
		notModified, err := e.checkUpstreamOnce(ctx, withBaseURL(remote, url), path, etag, prov)
		endAttempt(ctr)
		if err == nil {
			return notModified, nil
		}
		lastErr = err
		if i < len(order)-1 && shouldFailover(err) {
			slog.Warn("upstream revalidation failed, failing over", "remote", remote.Name, "base_url", url, "error", err)
			continue
		}
		return false, err
	}
	return false, lastErr
}

func (e *Engine) checkUpstreamOnce(ctx context.Context, remote models.Remote, path, etag string, prov provider.Provider) (bool, error) {
	url := prov.UpstreamURL(remote, path)

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("If-None-Match", etag)

	authHeaders, err := prov.AuthHeaders(ctx, remote)
	if err != nil {
		return false, err
	}
	for k, vv := range authHeaders {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}

	resp, err := clientForRemote(remote).Do(req)
	if err != nil {
		return false, &UpstreamError{Err: err}
	}
	_ = resp.Body.Close()

	return resp.StatusCode == http.StatusNotModified, nil
}

// checkQuarantine refuses an uncached immutable artifact published less than
// quarantine_days ago. The publish time is the upstream Last-Modified, capped
// at now, else the first time this path was seen.
func (e *Engine) checkQuarantine(ctx context.Context, remote models.Remote, path string, upstream http.Header) error {
	if !remote.QuarantineEnabled {
		return nil
	}
	if a, err := e.db.GetArtifact(ctx, remote.Name, path); err == nil && a != nil {
		return nil
	}
	days := remote.QuarantineDays
	if days < 1 {
		days = models.DefaultQuarantineDays
	}
	window := time.Duration(days) * 24 * time.Hour
	now := time.Now()
	published, err := http.ParseTime(upstream.Get("Last-Modified"))
	if err != nil {
		if published, err = e.cache.FirstSeen(ctx, remote.Name, path, window+24*time.Hour); err != nil {
			slog.Warn("first-seen lookup failed", "remote", remote.Name, "path", path, "error", err)
			return &ProxyError{Status: http.StatusServiceUnavailable, Message: "quarantine check unavailable", RetryAfter: 30}
		}
	}
	if published.After(now) {
		published = now
	}
	if until := published.Add(window); now.Before(until) {
		return &ProxyError{
			Status:    http.StatusForbidden,
			Message:   fmt.Sprintf("quarantined: published %s, available from %s", published.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)),
			Published: published.UTC(),
			Available: until.UTC(),
		}
	}
	return nil
}

// etagTTL keeps a mutable path's ETag well past its freshness key so an expired
// path revalidates with a conditional HEAD, while idle paths still age out.
func etagTTL(ttl time.Duration) time.Duration {
	return max(10*ttl, 7*24*time.Hour)
}

func (e *Engine) ttlFor(remote models.Remote, class Classification) time.Duration {
	switch class {
	case ClassImmutable:
		if remote.ImmutableTTL == 0 {
			return 0
		}
		return time.Duration(remote.ImmutableTTL) * time.Second
	default:
		return time.Duration(remote.MutableTTL) * time.Second
	}
}

// logAccess enqueues an access-log entry for the batch writer. It never blocks
// the request path: if the buffer is full the entry is dropped.
func (e *Engine) logAccess(remoteName, path string, cacheHit bool, size int64, upstreamMS int) {
	select {
	case e.accessLog <- database.AccessLogEntry{
		RemoteName: remoteName,
		Path:       path,
		CacheHit:   cacheHit,
		SizeBytes:  size,
		UpstreamMS: upstreamMS,
	}:
	default:
		slog.Warn("access log buffer full, dropping entry", "remote", remoteName, "path", path)
	}
}

func bytesReader(data []byte) io.Reader {
	return io.NewSectionReader(readerAt(data), 0, int64(len(data)))
}

type readerAt []byte

func (r readerAt) ReadAt(p []byte, off int64) (n int, err error) {
	if off >= int64(len(r)) {
		return 0, io.EOF
	}
	n = copy(p, r[off:])
	if off+int64(n) >= int64(len(r)) {
		err = io.EOF
	}
	return
}

// bearerTokenTTLDefault/Margin bound how long a token is cached: the default
// is used when the token endpoint omits expires_in, and the margin is
// subtracted so a cached token is refreshed slightly before it actually expires.
const (
	bearerTokenTTLDefault = 60 * time.Second
	bearerTokenTTLMargin  = 10 * time.Second
)

func sha256Hash(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// cachedBearerToken returns a bearer token for the given challenge, reusing a
// Redis-cached token for the same remote, credentials and challenge while it
// is still valid.
func (e *Engine) cachedBearerToken(ctx context.Context, wwwAuth string, remote models.Remote) (string, error) {
	key := remote.Name + ":" + sha256Hash([]byte(remote.Username+"\x00"+remote.Password+"\x00"+wwwAuth))
	if tok, err := e.cache.GetToken(ctx, key); err == nil && tok != "" {
		return tok, nil
	}

	tok, ttl, err := fetchBearerToken(ctx, wwwAuth, remote)
	if err != nil {
		return "", err
	}
	if tok != "" {
		if ttl <= 0 {
			ttl = bearerTokenTTLDefault
		}
		if ttl > bearerTokenTTLMargin {
			ttl -= bearerTokenTTLMargin
		}
		_ = e.cache.SetToken(ctx, key, tok, ttl)
	}
	return tok, nil
}

func fetchBearerToken(ctx context.Context, wwwAuth string, remote models.Remote) (string, time.Duration, error) {
	if !strings.HasPrefix(wwwAuth, "Bearer ") {
		return "", 0, fmt.Errorf("not a Bearer challenge")
	}

	params := map[string]string{}
	for _, part := range strings.Split(wwwAuth[7:], ",") {
		part = strings.TrimSpace(part)
		eq := strings.Index(part, "=")
		if eq < 0 {
			continue
		}
		key := part[:eq]
		val := strings.Trim(part[eq+1:], `"`)
		params[key] = val
	}

	realm := params["realm"]
	if realm == "" {
		return "", 0, fmt.Errorf("no realm in Bearer challenge")
	}

	tokenURL := realm
	sep := "?"
	if s, ok := params["service"]; ok {
		tokenURL += sep + "service=" + s
		sep = "&"
	}
	if s, ok := params["scope"]; ok {
		tokenURL += sep + "scope=" + s
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL, nil)
	if err != nil {
		return "", 0, err
	}

	if remote.Username != "" && remote.Password != "" {
		req.SetBasicAuth(remote.Username, remote.Password)
	}

	resp, err := clientForRemote(remote).Do(req)
	if err != nil {
		return "", 0, &UpstreamError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", 0, &ProxyError{Status: resp.StatusCode, Message: fmt.Sprintf("upstream token endpoint returned %d", resp.StatusCode), Upstream: true}
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tokenResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", 0, err
	}

	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if tokenResp.Token != "" {
		return tokenResp.Token, ttl, nil
	}
	return tokenResp.AccessToken, ttl, nil
}

type ProxyError struct {
	Status  int
	Message string
	// Published and Available are set only on a quarantine refusal.
	Published time.Time
	Available time.Time
	// RetryAfter, in seconds, is sent as Retry-After when set.
	RetryAfter int
	// Upstream marks a status relayed from an upstream reply.
	Upstream bool
}

func (e *ProxyError) Error() string { return e.Message }

// Quarantined reports whether err is a quarantine refusal.
func Quarantined(err error) bool {
	var pe *ProxyError
	return errors.As(err, &pe) && !pe.Published.IsZero()
}

type UpstreamError struct {
	Err error
}

func (e *UpstreamError) Error() string { return fmt.Sprintf("upstream error: %v", e.Err) }
func (e *UpstreamError) Unwrap() error { return e.Err }

func isNetworkError(err error) bool {
	var ue *UpstreamError
	return errors.As(err, &ue)
}

// baseURLAttemptOrder returns the ordered upstream base URLs to try for a single
// request, drawn from the remote's pool ([base_url] + mirrorlist). A multi-mirror
// remote starts at a strategy-chosen position and advances linearly for
// failover; a remote with no mirrorlist yields exactly [base_url], preserving the
// original single-attempt behavior. The default (round_robin) rotates the
// starting mirror; least_conn starts with the mirror handling the fewest
// in-flight requests. Failover order after the first pick is unchanged.
func (e *Engine) baseURLAttemptOrder(remote models.Remote) []string {
	urls := remote.UpstreamPool()
	if len(urls) <= 1 {
		return urls
	}
	// Rotate by the round-robin cursor first so equal-load mirrors still spread
	// evenly; least_conn then stable-sorts this rotation by in-flight count.
	v, _ := e.rrCounters.LoadOrStore(remote.Name, new(atomic.Uint64))
	start := int(v.(*atomic.Uint64).Add(1) - 1)
	ordered := make([]string, len(urls))
	for i := range urls {
		ordered[i] = urls[(start+i)%len(urls)]
	}
	if remote.MirrorStrategy == models.MirrorStrategyLeastConn {
		// Snapshot each mirror's in-flight count once, then sort the snapshot.
		// Reading the gauge inside the comparator would repeat an allocating
		// sync.Map lookup on every comparison (O(n log n) lookups); this is O(n).
		snap := make([]inflightSnapshot, len(ordered))
		for i, url := range ordered {
			snap[i] = inflightSnapshot{url: url, count: e.inflightCount(remote.Name, url)}
		}
		sort.SliceStable(snap, func(a, b int) bool {
			return snap[a].count < snap[b].count
		})
		for i := range snap {
			ordered[i] = snap[i].url
		}
	}
	return ordered
}

// inflightSnapshot pairs a mirror URL with its sampled in-flight count so the
// least_conn sort compares plain ints instead of re-reading the gauge.
type inflightSnapshot struct {
	url   string
	count int64
}

// inflightCount reads the in-flight request gauge for a given (remote, upstream
// URL) without creating it, returning 0 when the counter is absent. This keeps
// the selection read path allocation-free (plain Load, no LoadOrStore).
func (e *Engine) inflightCount(remoteName, url string) int64 {
	v, ok := e.inflight.Load(remoteName + "\x00" + url)
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

// inflightCounter returns the shared in-flight request gauge for a given
// (remote, upstream URL), creating it on first use.
func (e *Engine) inflightCounter(remoteName, url string) *atomic.Int64 {
	v, _ := e.inflight.LoadOrStore(remoteName+"\x00"+url, new(atomic.Int64))
	return v.(*atomic.Int64)
}

// beginAttempt increments the in-flight gauge for a least_conn multi-mirror
// remote before an upstream call and returns the counter to release; it is a
// no-op (returns nil) for round-robin remotes and single-URL pools.
func (e *Engine) beginAttempt(remote models.Remote, url string) *atomic.Int64 {
	if remote.MirrorStrategy != models.MirrorStrategyLeastConn {
		return nil
	}
	if len(remote.UpstreamPool()) <= 1 {
		return nil
	}
	ctr := e.inflightCounter(remote.Name, url)
	ctr.Add(1)
	return ctr
}

// endAttempt decrements a gauge returned by beginAttempt, tolerating nil.
func endAttempt(ctr *atomic.Int64) {
	if ctr != nil {
		ctr.Add(-1)
	}
}

// withBaseURL narrows a remote's active BaseURL to a single selected mirror so
// providers (UpstreamURL/AuthHeaders) operate on exactly that
// upstream for this attempt.
func withBaseURL(remote models.Remote, url string) models.Remote {
	remote.BaseURL = url
	remote.Mirrorlist = nil
	return remote
}

// shouldFailover reports whether an upstream attempt error is worth retrying
// against the next mirror: network errors/timeouts and upstream 5xx responses.
// Definitive statuses (404/403/401/...) are returned to the caller unchanged.
func shouldFailover(err error) bool {
	if isNetworkError(err) {
		return true
	}
	var pe *ProxyError
	if errors.As(err, &pe) {
		return pe.Status >= 500
	}
	return false
}
