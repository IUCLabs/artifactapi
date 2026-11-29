package githubauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestCredentialLabel(t *testing.T) {
	cases := []struct {
		remote models.Remote
		server Credential
		want   string
	}{
		{models.Remote{GitHubApp: "ci", Password: "p"}, staticToken{"t"}, "app/ci"},
		{models.Remote{Password: "p"}, staticToken{"t"}, "basic"},
		{models.Remote{Username: "u"}, nil, "basic"},
		{models.Remote{}, staticToken{"t"}, "server"},
		{models.Remote{}, nil, "anonymous"},
	}
	for _, c := range cases {
		if got := CredentialLabel(c.remote, c.server); got != c.want {
			t.Errorf("CredentialLabel(%+v) = %s, want %s", c.remote, got, c.want)
		}
	}
}

func TestAppTokenMintsCounted(t *testing.T) {
	pemKey := testRSAKeyPEM(t)
	f := newAppFixture(t, pemKey)
	c := newAppCred(t, f, pemKey)
	c.name = "minter"
	ok := metrics.GitHubTokenMints.WithLabelValues("app/minter", "success")
	for range 3 {
		if _, err := c.Token(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := testutil.ToFloat64(ok); got != 1 {
		t.Errorf("success mints = %v, want 1 (cached token must not count)", got)
	}

	f.srv.Close()
	c.token = ""
	if _, err := c.Token(context.Background()); err == nil {
		t.Fatal("expected exchange failure")
	}
	if got := testutil.ToFloat64(metrics.GitHubTokenMints.WithLabelValues("app/minter", "failure")); got != 1 {
		t.Errorf("failure mints = %v, want 1", got)
	}
}

func TestDoRecordsRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4321")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	remote := models.Remote{Name: "gh-do", GitHubApp: "rl"}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/releases", nil)
	resp, err := Do(srv.Client(), req, remote, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := testutil.ToFloat64(metrics.GitHubRateLimitRemaining.WithLabelValues("app/rl")); got != 4321 {
		t.Errorf("remaining = %v, want 4321", got)
	}
	if got := testutil.ToFloat64(metrics.UpstreamRequests.WithLabelValues("gh-do", "403")); got != 1 {
		t.Errorf("upstream 403 = %v, want 1", got)
	}
}
