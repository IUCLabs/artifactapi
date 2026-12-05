package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/IUCLabs/artifactapi/internal/api/apierr"
)

func TestRepoLookupDBErrorIsNotNotFound(t *testing.T) {
	h, _ := npmTestServer(t)
	r := chi.NewRouter()
	r.Mount("/api/v1", h.Routes())
	r.Mount("/v2", h.DockerV2Routes())

	dead, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name, method, path string
		missing            int
	}{
		{"remote get", http.MethodGet, "/api/v1/remote/no-such-repo/a.txt", http.StatusNotFound},
		{"remote head", http.MethodHead, "/api/v1/remote/no-such-repo/a.txt", http.StatusNotFound},
		{"remote sumdb", http.MethodGet, "/api/v1/remote/no-such-repo/sumdb/sum.golang.org/latest", http.StatusNotFound},
		{"virtual get", http.MethodGet, "/api/v1/virtual/no-such-repo/a.txt", http.StatusNotFound},
		{"virtual head", http.MethodHead, "/api/v1/virtual/no-such-repo/a.txt", http.StatusNotFound},
		{"local get", http.MethodGet, "/api/v1/local/no-such-repo/a.txt", http.StatusNotFound},
		{"npm publish", http.MethodPut, "/api/v1/local/no-such-repo/pkg", http.StatusMethodNotAllowed},
		{"gems push", http.MethodPost, "/api/v1/local/no-such-repo/api/v1/gems", http.StatusMethodNotAllowed},
		{"gems yank", http.MethodDelete, "/api/v1/local/no-such-repo/api/v1/gems/yank", http.StatusMethodNotAllowed},
		{"ansible publish", http.MethodPost, "/api/v1/local/no-such-repo/api/v3/artifacts/collections/", http.StatusMethodNotAllowed},
		{"docker get", http.MethodGet, "/v2/no-such-repo/img/manifests/latest", http.StatusNotFound},
		{"docker head", http.MethodHead, "/v2/no-such-repo/img/manifests/latest", http.StatusNotFound},
		{"docker push", http.MethodPost, "/v2/no-such-repo/img/blobs/uploads/", http.StatusMethodNotAllowed},
		{"docker patch", http.MethodPatch, "/v2/no-such-repo/img/blobs/uploads/u", http.StatusMethodNotAllowed},
		{"docker put", http.MethodPut, "/v2/no-such-repo/img/manifests/latest", http.StatusMethodNotAllowed},
		{"docker delete", http.MethodDelete, "/v2/no-such-repo/img/manifests/latest", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name+" missing", func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}")))
			if rec.Code != tc.missing {
				t.Errorf("%s %s = %d, want %d", tc.method, tc.path, rec.Code, tc.missing)
			}
		})
		t.Run(tc.name+" db error", func(t *testing.T) {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequestWithContext(dead, tc.method, tc.path, strings.NewReader("{}")))
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s %s = %d, want 503", tc.method, tc.path, rec.Code)
			}
			if got := rec.Header().Get("Retry-After"); got != apierr.RetryAfterSeconds {
				t.Errorf("Retry-After = %q, want %q", got, apierr.RetryAfterSeconds)
			}
		})
	}
}
