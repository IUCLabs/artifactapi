package apierr

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5"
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
		{"db error", context.Canceled, http.StatusServiceUnavailable, RetryAfterSeconds},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			Lookup(rec, "remote", "x", tc.err)
			if rec.Code != tc.want {
				t.Errorf("code = %d, want %d", rec.Code, tc.want)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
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
