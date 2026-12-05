// Package apierr maps repository lookup failures to HTTP responses so a
// database outage is never reported to clients as a missing repository.
package apierr

import (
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

// Unavailable logs a failed lookup and sets Retry-After; the caller writes the
// 503 body in its own wire format.
func Unavailable(w http.ResponseWriter, kind, name string, err error) {
	slog.Error("repository lookup failed", "kind", kind, "name", name, "error", err)
	w.Header().Set("Retry-After", RetryAfterSeconds)
}

// Lookup writes 404 when the repository does not exist and 503 otherwise.
func Lookup(w http.ResponseWriter, kind, name string, err error) {
	if NotFound(err) {
		http.Error(w, fmt.Sprintf("%s %q not found", kind, name), http.StatusNotFound)
		return
	}
	Unavailable(w, kind, name, err)
	http.Error(w, UnavailableMsg, http.StatusServiceUnavailable)
}
