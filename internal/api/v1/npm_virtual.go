package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/IUCLabs/artifactapi/internal/virtual"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// LocalNPMPackument serves a local npm repo's packument to npm virtuals, with
// tarball paths relative to the repo.
func (h *ProxyHandler) LocalNPMPackument(ctx context.Context, repo, pkg string) ([]byte, error) {
	files, err := h.db.ListLocalFilesByPrefix(ctx, repo, pkg+"/-/")
	if err != nil {
		return nil, err
	}
	read := func(hash string) ([]byte, error) { return h.readLocalBlob(ctx, hash) }
	doc, err := buildNPMPackument(pkg, files, read, "")
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, virtual.ErrNotFound
	}
	return json.Marshal(doc)
}

// serveVirtualNPM resolves path as a packument, version document or standard
// tarball first and only then as a <member>/<href> redirect, so a package
// named like a member is not taken for one.
func (h *ProxyHandler) serveVirtualNPM(w http.ResponseWriter, r *http.Request, virt models.Virtual, path, proxyBaseURL string) {
	loc, ok, err := h.virtualEngine.NPMTarballRedirect(r.Context(), virt, path, r.URL.RawQuery, proxyBaseURL)
	if err == nil && ok {
		http.Redirect(w, r, loc, http.StatusFound)
		return
	}
	if err == nil {
		abbreviated := strings.Contains(r.Header.Get("Accept"), virtual.NPMAbbreviatedType)
		var body []byte
		var contentType string
		if body, contentType, err = h.virtualEngine.FetchNPM(r.Context(), virt, path, proxyBaseURL, abbreviated); err == nil {
			setNPMPerHostHeaders(w)
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("X-Artifact-Source", "virtual")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
	}
	if errors.Is(err, virtual.ErrNotFound) {
		loc, ok, err := h.virtualEngine.MemberRedirect(r.Context(), virt, path, r.URL.RawQuery, proxyBaseURL)
		switch {
		case err != nil:
			http.Error(w, err.Error(), http.StatusBadRequest)
		case ok:
			http.Redirect(w, r, loc, http.StatusFound)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
		return
	}
	if errors.Is(err, virtual.ErrBadPath) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	slog.Error("virtual npm fetch failed", "virtual", virt.Name, "path", path, "error", err)
	http.Error(w, "bad gateway", http.StatusBadGateway)
}
