package provider

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

const (
	syncRetryBase = time.Minute
	syncRetryMax  = 10 * time.Minute
)

// UpstreamStatusError is a non-success upstream response. RetryAt is the
// upstream's own retry hint (Retry-After, or X-RateLimit-Reset once the quota
// is exhausted); zero when it gave none.
type UpstreamStatusError struct {
	URL     string
	Status  int
	RetryAt time.Time
}

func (e *UpstreamStatusError) Error() string {
	return fmt.Sprintf("%s: status %d", e.URL, e.Status)
}

// NewUpstreamStatusError wraps a non-success response, capturing its retry hint.
func NewUpstreamStatusError(url string, resp *http.Response) *UpstreamStatusError {
	e := &UpstreamStatusError{URL: url, Status: resp.StatusCode}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil {
			e.RetryAt = time.Now().Add(time.Duration(secs) * time.Second)
		} else if t, err := http.ParseTime(ra); err == nil {
			e.RetryAt = t
		}
	} else if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			e.RetryAt = time.Unix(reset, 0)
		}
	}
	return e
}

// ErrInvalidPackage marks an asset whose bytes are not a valid package. It is
// permanent, so a scan skips the asset instead of failing and retrying.
var ErrInvalidPackage = errors.New("invalid package")

// Recover runs fn and turns a panic into an ErrInvalidPackage error, so one
// malformed asset or remote is skipped instead of killing the process.
func Recover(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("recovered panic", "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("%w: panic: %v", ErrInvalidPackage, r)
		}
	}()
	return fn()
}

// AssetStatusError classifies a non-success asset download. A missing or
// unsatisfiable asset is permanent; anything else (403/429 rate limits, 5xx) is
// transient.
func AssetStatusError(url string, resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusGone, http.StatusRequestedRangeNotSatisfiable:
		return fmt.Errorf("%w: %s: status %d", ErrInvalidPackage, url, resp.StatusCode)
	}
	return NewUpstreamStatusError(url, resp)
}

// ReadPrefix reads up to n bytes of a 200 or 206 asset response. full reports
// that the body is the whole object (per Content-Length or the Content-Range
// total, or a clean EOF before n when the total is unknown); a body ending before n bytes that is not the whole object is a
// transient short read.
func ReadPrefix(resp *http.Response, n int64) (body []byte, full bool, err error) {
	body, err = io.ReadAll(io.LimitReader(resp.Body, n))
	if err != nil {
		return nil, false, err
	}
	total := resp.ContentLength
	unknown := resp.StatusCode == http.StatusOK && total == -1
	if resp.StatusCode == http.StatusPartialContent {
		total = -1
		if _, t, ok := strings.Cut(resp.Header.Get("Content-Range"), "/"); ok {
			if v, perr := strconv.ParseInt(t, 10, 64); perr == nil {
				total = v
			}
			unknown = t == "*"
		}
	}
	// net/http errors on a premature close, so a clean EOF before n with an unknown total is the whole object.
	full = total == int64(len(body)) || (unknown && int64(len(body)) < n)
	if !full && int64(len(body)) < n {
		return nil, false, fmt.Errorf("short read: got %d of %d bytes", len(body), n)
	}
	return body, full, nil
}

// SyncResult is a background scan's outcome, recorded when its sync lease is
// released. A failed scan keeps the prior sync time and ETag and schedules a
// retry after Backoff, doubled per consecutive failure up to MaxBackoff, and
// never earlier than RetryAt.
type SyncResult struct {
	Etag       string
	Failed     bool
	RetryAt    time.Time
	Backoff    time.Duration
	MaxBackoff time.Duration
}

// NewSyncResult builds the result for a scan against a remote with the given
// mutable_ttl. The retry cap stays well below ttl, and an upstream hint is
// clamped to ttl so a bogus reset can never stall the remote longer than a
// normal sync interval would.
func NewSyncResult(etag string, scanErr error, ttl time.Duration) SyncResult {
	if scanErr == nil {
		return SyncResult{Etag: etag}
	}
	res := SyncResult{Failed: true, Backoff: syncRetryBase, MaxBackoff: min(syncRetryMax, max(syncRetryBase, ttl/4))}
	var se *UpstreamStatusError
	if errors.As(scanErr, &se) && !se.RetryAt.IsZero() {
		res.RetryAt = se.RetryAt
		if limit := time.Now().Add(ttl); res.RetryAt.After(limit) {
			res.RetryAt = limit
		}
	}
	return res
}
