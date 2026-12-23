package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// postShutdownBudget bounds stopping workers and closing connections once the HTTP server has stopped.
const postShutdownBudget = 3 * time.Second

// closeDeadline is closeBy, or a fresh postShutdownBudget from now if Run never set it.
func closeDeadline(closeBy, now time.Time) time.Time {
	if closeBy.IsZero() {
		return now.Add(postShutdownBudget)
	}
	return closeBy
}

// runBefore runs f and reports whether it returned before deadline; f keeps running if not.
func runBefore(deadline time.Time, f func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	t := time.NewTimer(time.Until(deadline))
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// drainState is flipped once on shutdown so /ready fails while /health keeps passing.
type drainState struct{ draining atomic.Bool }

func (d *drainState) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if d.draining.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"status":"draining"}`)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, `{"status":"ok"}`)
}

// closeWhenDraining asks clients to drop pooled connections to this pod once draining starts.
func (d *drainState) closeWhenDraining(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.draining.Load() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

// serveUntilDrained serves on ln until ctx ends, then fails readiness, keeps
// serving for drainDelay, and gives in-flight requests up to timeout to finish.
func serveUntilDrained(ctx context.Context, srv *http.Server, ln net.Listener, d *drainState, drainDelay, timeout time.Duration) error {
	d.draining.Store(false)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	d.draining.Store(true)
	slog.Info("shutdown: readiness failing, draining", "drain_delay", drainDelay)
	if drainDelay > 0 {
		t := time.NewTimer(drainDelay)
		select {
		case <-t.C:
		case err := <-errc:
			t.Stop()
			if !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		}
	}

	slog.Info("shutdown: closing listener, waiting for in-flight requests", "timeout", timeout)
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		slog.Warn("shutdown: timeout reached, closing remaining connections", "error", err)
		_ = srv.Close()
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	slog.Info("shutdown: http server stopped")
	return nil
}
