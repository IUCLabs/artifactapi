package githubauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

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

func TestDoSkipsRateLimitForBasicCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "77")
	}))
	defer srv.Close()
	metrics.GitHubRateLimitRemaining.Reset()
	for _, remote := range []models.Remote{{Name: "gh-basic-a", Password: "p"}, {Name: "gh-basic-b", Username: "u"}} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		resp, err := Do(srv.Client(), req, remote, staticToken{"t"})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if n := testutil.CollectAndCount(metrics.GitHubRateLimitRemaining); n != 0 {
		t.Errorf("rate limit series for basic credentials = %d, want 0", n)
	}
}

func TestDeletedAppDropsSeries(t *testing.T) {
	srv, _ := installationServer(t)
	store := &fakeAppStore{apps: map[string]models.GitHubApp{}}
	store.set(models.GitHubApp{Name: "gone", AppID: 1, InstallationID: 9, PrivateKey: testRSAKeyPEM(t), APIBaseURL: srv.URL, UpdatedAt: time.Now()})
	clock := &fakeClock{t: time.Now()}
	reg := newTestApps(store, srv, clock)
	ctx := context.Background()
	if _, err := AppToken(ctx, reg, "gone"); err != nil {
		t.Fatal(err)
	}
	metrics.GitHubRateLimitRemaining.WithLabelValues("app/gone").Set(10)
	metrics.GitHubRateLimitRemaining.WithLabelValues("app/kept").Set(20)
	if got := testutil.ToFloat64(metrics.GitHubTokenMints.WithLabelValues("app/gone", "success")); got != 1 {
		t.Fatalf("mints before delete = %v, want 1", got)
	}

	store.del("gone")
	clock.advance(AppRevalidateTTL)
	if _, err := AppToken(ctx, reg, "gone"); !errors.Is(err, models.ErrGitHubAppNotFound) {
		t.Fatalf("deleted app: %v; want not found", err)
	}
	for _, c := range []prometheus.Collector{metrics.GitHubTokenMints, metrics.GitHubRateLimitRemaining} {
		if hasLabelValue(t, c, "app/gone") {
			t.Errorf("%T still has app/gone series after delete", c)
		}
	}
	if got := testutil.ToFloat64(metrics.GitHubRateLimitRemaining.WithLabelValues("app/kept")); got != 20 {
		t.Errorf("other app gauge = %v, want 20", got)
	}
}

func hasLabelValue(t *testing.T, c prometheus.Collector, value string) bool {
	t.Helper()
	ch := make(chan prometheus.Metric, 64)
	go func() { c.Collect(ch); close(ch) }()
	found := false
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		for _, l := range pb.GetLabel() {
			if l.GetValue() == value {
				found = true
			}
		}
	}
	return found
}
