package apierr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestLookup(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		want       int
		retryAfter string
	}{
		{"no rows", pgx.ErrNoRows, http.StatusNotFound, ""},
		{"wrapped no rows", fmt.Errorf("get: %w", pgx.ErrNoRows), http.StatusNotFound, ""},
		{"closed pool", errors.New("closed pool"), http.StatusServiceUnavailable, RetryAfterSeconds},
		{"pg error", &pgconn.PgError{Code: "57P01"}, http.StatusServiceUnavailable, RetryAfterSeconds},
		{"deadline", context.DeadlineExceeded, http.StatusServiceUnavailable, RetryAfterSeconds},
		{"canceled error live request", fmt.Errorf("query: %w", context.Canceled), http.StatusServiceUnavailable, RetryAfterSeconds},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			Lookup(rec, httptest.NewRequest(http.MethodGet, "/", nil), "remote", "x", tc.err)
			if rec.Code != tc.want {
				t.Errorf("code = %d, want %d", rec.Code, tc.want)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
		})
	}
}

func TestUnavailableCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name string
		req  *http.Request
		err  error
	}{
		{"canceled request", httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil), errors.New("conn closed")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if Unavailable(rec, tc.req, "remote", "x", tc.err) {
				t.Error("canceled lookup reported as outage")
			}
			if got := rec.Header().Get("Retry-After"); got != "" {
				t.Errorf("Retry-After = %q, want none", got)
			}
			rec = httptest.NewRecorder()
			Lookup(rec, tc.req, "remote", "x", tc.err)
			if rec.Body.Len() != 0 || rec.Header().Get("Retry-After") != "" {
				t.Errorf("canceled lookup wrote %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestNotFound(t *testing.T) {
	if !NotFound(pgx.ErrNoRows) {
		t.Error("ErrNoRows should be not found")
	}
	if NotFound(context.DeadlineExceeded) || NotFound(nil) {
		t.Error("other errors must not be not found")
	}
}
