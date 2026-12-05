package v1

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	"github.com/IUCLabs/artifactapi/internal/proxy"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// serveGoSumDB answers the GOPROXY checksum-database protocol for a goproxy
// remote, reporting false when path is not a sumdb request.
func (h *ProxyHandler) serveGoSumDB(w http.ResponseWriter, r *http.Request, remote models.Remote, path string) bool {
	kind := goproxy.ParseSumDB(path)
	if kind == goproxy.SumDBNone {
		return false
	}
	sumRemote := goproxy.SumDBRemote(remote)
	mutable := metrics.Mutability(true)
	if kind == goproxy.SumDBNotFound {
		proxy.CountPassthrough(r.Context(), sumRemote, mutable, http.StatusNotFound, nil)
		http.Error(w, "not found", http.StatusNotFound)
		return true
	}

	prov := goproxy.SumDBProvider{}
	if kind == goproxy.SumDBCacheable {
		h.serveFetch(w, r, &sumRemote, prov, path)
		return true
	}

	sw := &servedWriter{ResponseWriter: w}
	defer sw.observe(r, remote.Name, remote.PackageType, mutable, metrics.SourceUpstream, false)
	w = sw
	if kind == goproxy.SumDBSupported {
		proxy.CountPassthrough(r.Context(), sumRemote, mutable, http.StatusOK, nil)
		w.WriteHeader(http.StatusOK)
		return true
	}

	res, err := h.engine.Passthrough(r.Context(), sumRemote, path, prov)
	status := 0
	if res != nil {
		status = res.Status
	}
	proxy.CountPassthrough(r.Context(), sumRemote, mutable, status, err)
	if err != nil {
		slog.Error("sumdb fetch failed", "remote", remote.Name, "path", path, "error", err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return true
	}
	defer func() { _ = res.Body.Close() }()
	w.Header().Set("Content-Type", res.ContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Artifact-Source", "remote")
	w.WriteHeader(res.Status)
	if _, err := io.Copy(w, res.Body); err != nil {
		slog.Debug("response copy aborted", "path", r.URL.Path, "error", err)
	}
	return true
}

// serveVirtualGoSumDB serves sumdb requests through the virtual's first
// goproxy remote member.
func (h *ProxyHandler) serveVirtualGoSumDB(w http.ResponseWriter, r *http.Request, virt models.Virtual, path string) bool {
	if goproxy.ParseSumDB(path) == goproxy.SumDBNone {
		return false
	}
	for _, name := range virt.Members {
		m, err := h.db.GetRemote(r.Context(), name)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			// A 404 here would make the go command silently bypass the proxy for sum.golang.org.
			slog.Error("virtual sumdb member lookup failed", "virtual", virt.Name, "member", name, "error", err)
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return true
		}
		if err == nil && m.RepoType == models.RepoTypeRemote && m.PackageType == models.PackageGoProxy {
			return h.serveGoSumDB(w, r, *m, path)
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
	return true
}
