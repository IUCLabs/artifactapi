// Package upstreamstub serves fake package upstreams from the test process so
// e2e remotes never leave the runner. Stubs listen on loopback: artifactapi
// runs in-process and rewrites every upstream link to itself, so client
// containers only ever talk to artifactapi.
package upstreamstub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Start serves h on 127.0.0.1 until the test ends.
func Start(tb testing.TB, h http.Handler) *httptest.Server {
	tb.Helper()
	srv := httptest.NewServer(h)
	tb.Cleanup(srv.Close)
	return srv
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
