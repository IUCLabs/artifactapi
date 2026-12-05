// Package apierr maps repository lookup failures to HTTP responses so a
// database outage is never reported to clients as a missing repository.
package apierr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
)

const (
	RetryAfterSeconds = "5"
	UnavailableMsg    = "repository lookup unavailable, retry shortly"
)

func NotFound(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// Canceled reports whether the lookup failed because the client went away.
func Canceled(r *http.Request, err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(r.Context().Err(), context.Canceled)
}

// Unavailable handles a failed lookup. It returns false when the client
// canceled the request, in which case nothing should be written. Otherwise it
// logs the outage and sets Retry-After; the caller writes the 503 body in its
// own wire format.
func Unavailable(w http.ResponseWriter, r *http.Request, kind, name string, err error) bool {
	if Canceled(r, err) {
		slog.Debug("repository lookup canceled", "kind", kind, "name", name, "error", err)
		return false
	}
	slog.Error("repository lookup failed", "kind", kind, "name", name, "error", err)
	w.Header().Set("Retry-After", RetryAfterSeconds)
	return true
}

// Lookup writes 404 when the repository does not exist and 503 otherwise.
func Lookup(w http.ResponseWriter, r *http.Request, kind, name string, err error) {
	if NotFound(err) {
		http.Error(w, fmt.Sprintf("%s %q not found", kind, name), http.StatusNotFound)
		return
	}
	if Unavailable(w, r, kind, name, err) {
		http.Error(w, UnavailableMsg, http.StatusServiceUnavailable)
	}
}
