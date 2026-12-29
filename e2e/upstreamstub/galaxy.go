package upstreamstub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Galaxy v3 path prefixes as galaxy_ng serves them; ansible-galaxy uses the
// short collections/ form, galaxy_ng's own hrefs use the index form.
const (
	galaxyCollections = "/api/v3/collections/"
	galaxyIndex       = "/api/v3/plugin/ansible/content/published/collections/index/"
	GalaxyArtifacts   = "/api/v3/plugin/ansible/content/published/collections/artifacts/"
)

var stubTime = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

// Collection is one built collection version.
type Collection struct {
	Namespace, Name, Version string
	Tarball                  []byte
	SHA256                   string
}

func (c Collection) Filename() string {
	return c.Namespace + "-" + c.Name + "-" + c.Version + ".tar.gz"
}

type galaxyFile struct {
	Name         string  `json:"name"`
	Ftype        string  `json:"ftype"`
	ChksumType   *string `json:"chksum_type"`
	ChksumSHA256 *string `json:"chksum_sha256"`
	Format       int     `json:"format"`
}

// BuildCollection builds a minimal installable collection tarball laid out as
// ansible-galaxy collection build does: MANIFEST.json and FILES.json at the
// root with sha256 checksums for every file.
func BuildCollection(namespace, name, version string) (Collection, error) {
	files := []struct {
		name string
		body []byte
	}{
		{"README.md", []byte("# " + namespace + "." + name + "\n\nStub collection for artifactapi e2e tests.\n")},
		{"meta/", nil},
		{"meta/runtime.yml", []byte("---\nrequires_ansible: \">=2.15.0\"\n")},
	}
	sha := "sha256"
	list := []galaxyFile{{Name: ".", Ftype: "dir", Format: 1}}
	for _, f := range files {
		if f.body == nil {
			list = append(list, galaxyFile{Name: strings.TrimSuffix(f.name, "/"), Ftype: "dir", Format: 1})
			continue
		}
		sum := sha256Hex(f.body)
		list = append(list, galaxyFile{Name: f.name, Ftype: "file", ChksumType: &sha, ChksumSHA256: &sum, Format: 1})
	}
	filesJSON, err := json.MarshalIndent(map[string]any{"files": list, "format": 1}, "", "  ")
	if err != nil {
		return Collection{}, err
	}
	manifest, err := json.MarshalIndent(map[string]any{
		"collection_info": map[string]any{
			"namespace":     namespace,
			"name":          name,
			"version":       version,
			"authors":       []string{"artifactapi e2e"},
			"readme":        "README.md",
			"tags":          []string{},
			"description":   "Stub collection for artifactapi e2e tests",
			"license":       []string{"MIT"},
			"license_file":  nil,
			"dependencies":  map[string]string{},
			"repository":    nil,
			"documentation": nil,
			"homepage":      nil,
			"issues":        nil,
		},
		"file_manifest_file": map[string]any{
			"name": "FILES.json", "ftype": "file", "chksum_type": "sha256",
			"chksum_sha256": sha256Hex(filesJSON), "format": 1,
		},
		"format": 1,
	}, "", "  ")
	if err != nil {
		return Collection{}, err
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, body []byte) error {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), ModTime: stubTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if body == nil {
			hdr.Mode, hdr.Typeflag = 0o755, tar.TypeDir
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(body)
		return err
	}
	if err := add("MANIFEST.json", manifest); err != nil {
		return Collection{}, err
	}
	if err := add("FILES.json", filesJSON); err != nil {
		return Collection{}, err
	}
	for _, f := range files {
		if err := add(f.name, f.body); err != nil {
			return Collection{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Collection{}, err
	}
	if err := gz.Close(); err != nil {
		return Collection{}, err
	}
	return Collection{Namespace: namespace, Name: name, Version: version, Tarball: buf.Bytes(), SHA256: sha256Hex(buf.Bytes())}, nil
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// StartGalaxy serves cols through a Galaxy v3 stub on loopback.
func StartGalaxy(tb testing.TB, cols ...Collection) string {
	tb.Helper()
	return Start(tb, Galaxy(cols...)).URL
}

// Galaxy is a Galaxy (galaxy_ng) v3 API serving cols: the API root,
// collection, versions list, version detail and artifact download. Versions
// are listed in the order given.
func Galaxy(cols ...Collection) http.Handler {
	byName := map[string][]Collection{}
	for _, c := range cols {
		k := c.Namespace + "/" + c.Name
		byName[k] = append(byName[k], c)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusMethodNotAllowed, galaxyError(http.StatusMethodNotAllowed, "Method not allowed."))
			return
		}
		base := "http://" + r.Host
		p := r.URL.Path
		if p == "/api" || p == "/api/" {
			writeJSON(w, http.StatusOK, map[string]any{
				"available_versions": map[string]string{"v3": "v3/", "pulp-v3": "pulp/api/v3/"},
				"server_version":     "4.10.0",
				"galaxy_ng_version":  "4.10.0",
			})
			return
		}
		if file, ok := strings.CutPrefix(p, GalaxyArtifacts); ok {
			for _, vs := range byName {
				for _, c := range vs {
					if c.Filename() == file {
						w.Header().Set("Content-Type", "application/gzip")
						w.Header().Set("Content-Length", strconv.Itoa(len(c.Tarball)))
						_, _ = w.Write(c.Tarball)
						return
					}
				}
			}
			writeJSON(w, http.StatusNotFound, galaxyError(http.StatusNotFound, "Not found."))
			return
		}
		rest, ok := strings.CutPrefix(p, galaxyCollections)
		if !ok {
			rest, ok = strings.CutPrefix(p, galaxyIndex)
		}
		segs := strings.Split(strings.TrimSuffix(rest, "/"), "/")
		if !ok || len(segs) < 2 || len(segs) > 4 || (len(segs) > 2 && segs[2] != "versions") {
			writeJSON(w, http.StatusNotFound, galaxyError(http.StatusNotFound, "Not found."))
			return
		}
		vs := byName[segs[0]+"/"+segs[1]]
		if len(vs) == 0 {
			writeJSON(w, http.StatusNotFound, galaxyError(http.StatusNotFound, "Not found."))
			return
		}
		switch len(segs) {
		case 2:
			writeJSON(w, http.StatusOK, collectionDoc(vs))
		case 3:
			writeJSON(w, http.StatusOK, versionsPage(vs, r.URL.Query()))
		case 4:
			for _, c := range vs {
				if c.Version == segs[3] {
					writeJSON(w, http.StatusOK, versionDoc(base, c))
					return
				}
			}
			writeJSON(w, http.StatusNotFound, galaxyError(http.StatusNotFound, "Not found."))
		}
	})
}

func galaxyError(status int, title string) map[string]any {
	return map[string]any{"errors": []map[string]string{{"status": strconv.Itoa(status), "code": "not_found", "title": title}}}
}

func collectionHref(ns, name string) string { return galaxyIndex + ns + "/" + name + "/" }

func versionHref(c Collection) string {
	return collectionHref(c.Namespace, c.Name) + "versions/" + url.PathEscape(c.Version) + "/"
}

func collectionDoc(vs []Collection) map[string]any {
	c := vs[0]
	ts := stubTime.Format(time.RFC3339Nano)
	return map[string]any{
		"href":            collectionHref(c.Namespace, c.Name),
		"namespace":       c.Namespace,
		"name":            c.Name,
		"deprecated":      false,
		"versions_url":    collectionHref(c.Namespace, c.Name) + "versions/",
		"highest_version": map[string]string{"href": versionHref(c), "version": c.Version},
		"created_at":      ts,
		"updated_at":      ts,
		"download_count":  0,
	}
}

func versionsPage(vs []Collection, q url.Values) map[string]any {
	limit, offset := 100, 0
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = n
	}
	if n, err := strconv.Atoi(q.Get("offset")); err == nil && n >= 0 {
		offset = min(n, len(vs))
	}
	list := collectionHref(vs[0].Namespace, vs[0].Name) + "versions/"
	link := func(off int) string {
		return list + "?" + url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(off)}}.Encode()
	}
	var previous, next any
	if offset > 0 {
		previous = link(max(offset-limit, 0))
	}
	if offset+limit < len(vs) {
		next = link(offset + limit)
	}
	ts := stubTime.Format(time.RFC3339Nano)
	data := []map[string]any{}
	for _, c := range vs[offset:min(offset+limit, len(vs))] {
		data = append(data, map[string]any{
			"version":          c.Version,
			"href":             versionHref(c),
			"created_at":       ts,
			"updated_at":       ts,
			"requires_ansible": ">=2.15.0",
			"marks":            []string{},
		})
	}
	return map[string]any{
		"meta":  map[string]int{"count": len(vs)},
		"links": map[string]any{"first": link(0), "previous": previous, "next": next, "last": link(max(len(vs)-1, 0) / limit * limit)},
		"data":  data,
	}
}

func versionDoc(base string, c Collection) map[string]any {
	ts := stubTime.Format(time.RFC3339Nano)
	return map[string]any{
		"href":             versionHref(c),
		"namespace":        map[string]any{"name": c.Namespace, "metadata_sha256": nil},
		"collection":       map[string]any{"id": c.Namespace + "." + c.Name, "name": c.Name, "href": collectionHref(c.Namespace, c.Name)},
		"name":             c.Name,
		"version":          c.Version,
		"requires_ansible": ">=2.15.0",
		"download_url":     base + GalaxyArtifacts + c.Filename(),
		"artifact":         map[string]any{"filename": c.Filename(), "sha256": c.SHA256, "size": len(c.Tarball)},
		"metadata": map[string]any{
			"authors":      []string{"artifactapi e2e"},
			"dependencies": map[string]string{},
			"description":  "Stub collection for artifactapi e2e tests",
			"tags":         []string{},
		},
		"signatures":     []any{},
		"git_url":        nil,
		"git_commit_sha": nil,
		"created_at":     ts,
		"updated_at":     ts,
	}
}
