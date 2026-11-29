package goproxy

import (
	"context"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestParseSumDB(t *testing.T) {
	cases := map[string]SumDBKind{
		"github.com/google/uuid/@v/list":                                                  SumDBNone,
		"sumdb/sum.golang.org/supported":                                                  SumDBSupported,
		"sumdb/sum.golang.org/latest":                                                     SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0":                       SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/github.com/!burnt!sushi/toml@v1.3.2":                 SumDBPassthrough,
		"sumdb/sum.golang.org/tile/8/0/x123/456":                                          SumDBCacheable,
		"sumdb/sum.golang.org/tile/8/2/000":                                               SumDBCacheable,
		"sumdb/sum.golang.org/tile/8/data/x001/234":                                       SumDBCacheable,
		"sumdb/sum.golang.org/tile/8/0/x123/456.p/12":                                     SumDBPassthrough,
		"sumdb/sum.golang.org/tile/8/data/x001/234.p/7":                                   SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/golang.org/x/net@v0.0.0-20240101000000-0123456789ab": SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/github.com/docker/docker@v20.10.7+incompatible":      SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/example.com/m@v1.0.0-!r!c1":                          SumDBPassthrough,
		"sumdb/sum.golang.org/lookup/example.com/m@v1.0.0%2F..":                           SumDBNotFound,
		"sumdb/sum.golang.org/lookup/example.com/m@v1.0.0#frag":                           SumDBNotFound,
		"sumdb/sum.golang.org/lookup/example.com/m@v1.0.0@v2":                             SumDBNotFound,
		"sumdb/sum.golang.org/lookup/example.com/m@v1.0.0+meta":                           SumDBNotFound,
		"sumdb/sum.golang.org/lookup/example.com/m@latest":                                SumDBNotFound,
		"sumdb/sum.golang.org/lookup/example.com/m@":                                      SumDBNotFound,
		"sumdb/sum.golang.org/tile/9/0/x123/456":                                          SumDBNotFound,
		"sumdb/sum.golang.org/tile/80/0/000":                                              SumDBNotFound,
		"sumdb/sum.golang.org/tile/8/0/12":                                                SumDBNotFound,
		"sumdb/sum.golang.org/tile/8/0/x12/456":                                           SumDBNotFound,
		"sumdb/sum.golang.org/lookup/github.com/google/uuid":                              SumDBNotFound,
		"sumdb/sum.golang.org/lookup/../x.com/y@v1.0.0":                                   SumDBNotFound,
		"sumdb/sum.golang.org/../etc/passwd":                                              SumDBNotFound,
		"sumdb/sum.golang.org/":                                                           SumDBNotFound,
		"sumdb/sum.golang.google.cn/supported":                                            SumDBNotFound,
		"sumdb/evil.example.com/latest":                                                   SumDBNotFound,
		"sumdb/sum.golang.org.evil.com/supported":                                         SumDBNotFound,
	}
	for path, want := range cases {
		if got := ParseSumDB(path); got != want {
			t.Errorf("ParseSumDB(%q) = %d, want %d", path, got, want)
		}
	}
}

func TestSumDBProvider(t *testing.T) {
	remote := SumDBRemote(models.Remote{
		Name: "go", BaseURL: "https://proxy.golang.org", Username: "u", Password: "p",
		Patterns: []string{"^github"}, QuarantineEnabled: true, UpstreamDialTimeout: 7,
	})
	if remote.Name != "go" || remote.BaseURL != SumDBUpstream || remote.UpstreamDialTimeout != 7 {
		t.Fatalf("unexpected derived remote: %+v", remote)
	}
	if remote.BreakerName() == "go" {
		t.Error("derived remote shares the module remote's breaker")
	}
	if remote.Username != "" || len(remote.Patterns) != 0 || remote.QuarantineEnabled {
		t.Fatalf("derived remote kept module rules: %+v", remote)
	}
	p := SumDBProvider{}
	if got := p.UpstreamURL(remote, "sumdb/sum.golang.org/tile/8/0/001"); got != SumDBUpstream+"/tile/8/0/001" {
		t.Errorf("UpstreamURL = %q", got)
	}
	if h, _ := p.AuthHeaders(context.Background(), remote); len(h) != 0 {
		t.Errorf("AuthHeaders = %v, want none", h)
	}
	if p.Classify("sumdb/sum.golang.org/tile/8/0/001") != provider.Immutable {
		t.Error("full tile should be immutable")
	}
	for _, path := range []string{"sumdb/sum.golang.org/latest", "sumdb/sum.golang.org/tile/8/0/001.p/3"} {
		if p.Classify(path) != provider.Mutable {
			t.Errorf("%s should be mutable", path)
		}
	}
}
