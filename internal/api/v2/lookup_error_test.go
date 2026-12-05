package v2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/IUCLabs/artifactapi/internal/api/apierr"
	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/proxy"
	"github.com/IUCLabs/artifactapi/internal/storage"
)

func lookupRouter(db *database.DB) chi.Router {
	r := chi.NewRouter()
	r.Mount("/remotes", NewRemotesHandler(db, nil, nil).Routes())
	r.Mount("/virtuals", NewVirtualsHandler(db).Routes())
	r.Mount("/local", NewLocalHandler(db, nil).Routes())
	r.Mount("/probe", NewProbeHandler(proxy.NewEngine(db, nil, &storage.S3{}), db).Routes())
	return r
}

func TestRepoLookupDBErrorIsNotNotFound(t *testing.T) {
	cases := []struct {
		name, method, path, body string
	}{
		{"remote get", http.MethodGet, "/remotes/no-such-repo", ""},
		{"virtual get", http.MethodGet, "/virtuals/no-such-repo", ""},
		{"local upload", http.MethodPut, "/local/no-such-repo/files/a.bin", "data"},
	}
	live, dead := lookupRouter(testDBOrSkip(t)), lookupRouter(closedDB(t))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if c := do(t, live, tc.method, tc.path, tc.body); c != http.StatusNotFound {
				t.Errorf("missing repo = %d, want 404", c)
			}
			rec := httptest.NewRecorder()
			dead.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("dead db = %d, want 503", rec.Code)
			}
			if got := rec.Header().Get("Retry-After"); got != apierr.RetryAfterSeconds {
				t.Errorf("Retry-After = %q, want %q", got, apierr.RetryAfterSeconds)
			}
		})
	}
}

func TestRemoteUpdateDBErrorKeepsSettings(t *testing.T) {
	h := lookupRouter(closedDB(t))
	if c := do(t, h, http.MethodPut, "/remotes/x", `{"package_type":"generic","base_url":"https://x"}`); c != http.StatusServiceUnavailable {
		t.Errorf("update with dead db = %d, want 503", c)
	}
}

func TestProbeLookupStatus(t *testing.T) {
	body := `{"remote":"no-such-repo","path":"a.txt"}`
	probe := func(r chi.Router) (int, probeResponse) {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/probe/", strings.NewReader(body)))
		var resp probeResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return rec.Code, resp
	}
	if code, resp := probe(lookupRouter(testDBOrSkip(t))); code != http.StatusOK || resp.Status != http.StatusNotFound {
		t.Errorf("missing remote = %d/%d, want 200/404", code, resp.Status)
	}
	if code, resp := probe(lookupRouter(closedDB(t))); code != http.StatusServiceUnavailable || resp.Status != http.StatusServiceUnavailable {
		t.Errorf("dead db = %d/%d, want 503/503", code, resp.Status)
	}
}
