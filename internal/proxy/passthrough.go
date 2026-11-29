package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// PassthroughResult is an uncached upstream response, whatever its status.
type PassthroughResult struct {
	Status      int
	ContentType string
	Body        io.ReadCloser
}

// Passthrough fetches path from upstream with the remote's HTTP client and
// stores nothing. It shares the remote's circuit breaker with Fetch and
// updates it the same way: transport errors fail, a 200 succeeds, and any
// other status leaves it untouched.
func (e *Engine) Passthrough(ctx context.Context, remote models.Remote, path string, prov provider.Provider) (*PassthroughResult, error) {
	if e.circuit.IsOpen(ctx, remote.BreakerName()) {
		return nil, &ProxyError{Status: http.StatusBadGateway, Message: "upstream circuit open"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, prov.UpstreamURL(remote, path), nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	authHeaders, err := prov.AuthHeaders(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("auth headers: %w", err)
	}
	for k, vv := range authHeaders {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	resp, err := clientForRemote(remote).Do(req)
	if err != nil {
		e.circuit.RecordFailure(ctx, remote.BreakerName())
		return nil, &UpstreamError{Err: err}
	}
	if resp.StatusCode == http.StatusOK {
		e.circuit.RecordSuccess(ctx, remote.BreakerName())
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = prov.ContentType(path)
	}
	return &PassthroughResult{Status: resp.StatusCode, ContentType: contentType, Body: resp.Body}, nil
}
