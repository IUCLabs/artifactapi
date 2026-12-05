package terraform

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/api/apierr"
	"github.com/IUCLabs/artifactapi/internal/database"
)

func TestRegistryLookupDBErrorIsNotNotFound(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	live, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.Close)
	dead, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()

	signer := testSigner(t)
	paths := []string{
		"/no-such-repo/p/versions",
		"/no-such-repo/p/1.0.0/download/linux/amd64",
		"/no-such-repo/p/1.0.0/sha256sums",
	}
	for _, p := range paths {
		t.Run(p, func(t *testing.T) {
			rec := httptest.NewRecorder()
			NewHandler(live, signer, "").Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("missing repo = %d, want 404", rec.Code)
			}
			rec = httptest.NewRecorder()
			NewHandler(dead, signer, "").Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("dead db = %d, want 503", rec.Code)
			}
			if got := rec.Header().Get("Retry-After"); got != apierr.RetryAfterSeconds {
				t.Errorf("Retry-After = %q, want %q", got, apierr.RetryAfterSeconds)
			}
		})
	}
}
