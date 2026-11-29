package v1

import (
	"net/http"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/proxy"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// servedWriter tracks the status, body bytes and first write error of a response.
type servedWriter struct {
	http.ResponseWriter
	status int
	n      int64
	err    error
}

func (s *servedWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *servedWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(p)
	s.n += int64(n)
	if err != nil && s.err == nil {
		s.err = err
	}
	return n, err
}

func (s *servedWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// observe counts a 200 GET body under source; HEAD, redirects and errors carry no artifact.
func (s *servedWriter) observe(r *http.Request, repo string, pt models.PackageType, mutability, source string, artifact bool) {
	if r.Method != http.MethodGet || s.status != http.StatusOK {
		return
	}
	metrics.ObserveServed(repo, string(pt), mutability, source, artifact, s.n, s.err)
}

// mutabilityFor classifies path for repo, immutable when the type has no provider.
func mutabilityFor(repo models.Remote, prov provider.Provider, path string) string {
	if prov == nil {
		return metrics.Mutability(false)
	}
	return proxy.Mutability(repo, prov, path)
}
