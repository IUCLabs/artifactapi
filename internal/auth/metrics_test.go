package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

func rejected(reason string) float64 {
	return testutil.ToFloat64(metrics.AuthRejected.WithLabelValues(reason))
}

func TestBearerOIDCCountsOutcomes(t *testing.T) {
	iss := testsupport.NewOIDCIssuer()
	defer iss.Close()
	h := NewBearerOIDC(iss.URL, []string{"artifactapi"}).Require(ok)

	cases := []struct {
		reason string
		token  string
	}{
		{"missing", ""},
		{"invalid", "not.a.jwt"},
		{"invalid", iss.Token(nil, "artifactapi", "ci", -time.Hour)},
		{"audience", iss.Token(nil, "nope", "ci", time.Hour)},
		{"no_sub", iss.Token(nil, "artifactapi", "", time.Hour)},
	}
	for _, c := range cases {
		before := rejected(c.reason)
		serve(h, http.MethodPost, c.token)
		if got := rejected(c.reason) - before; got != 1 {
			t.Errorf("%s: rejected delta %v, want 1", c.reason, got)
		}
	}

	before := testutil.ToFloat64(metrics.AuthAccepted)
	serve(h, http.MethodPost, iss.Token(nil, "artifactapi", "ci", time.Hour))
	if got := testutil.ToFloat64(metrics.AuthAccepted) - before; got != 1 {
		t.Errorf("accepted delta %v, want 1", got)
	}
}

func TestBearerOIDCCountsIssuerUnavailable(t *testing.T) {
	iss := testsupport.NewOIDCIssuer()
	b := NewBearerOIDC(iss.URL, []string{"artifactapi"})
	tok := iss.Token(nil, "artifactapi", "ci", time.Hour)
	iss.Close()
	before := rejected("issuer_unavailable")
	serve(b.Require(ok), http.MethodPost, tok)
	if got := rejected("issuer_unavailable") - before; got != 1 {
		t.Errorf("issuer_unavailable delta %v, want 1", got)
	}
}
