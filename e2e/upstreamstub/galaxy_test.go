package upstreamstub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/internal/provider/ansible"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func get(t *testing.T, url string) ([]byte, int) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b, resp.StatusCode
}

func getDoc(t *testing.T, url string) map[string]any {
	t.Helper()
	b, status := get(t, url)
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %s", url, status, b)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return doc
}

func untar(t *testing.T, tgz []byte) map[string][]byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		if hdr.Typeflag == tar.TypeDir {
			b = nil
		}
		out[hdr.Name] = b
	}
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestBuildCollectionChecksums(t *testing.T) {
	c, err := BuildCollection("e2e", "stub", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if c.SHA256 != hexSum(c.Tarball) {
		t.Fatalf("SHA256 %s does not match tarball", c.SHA256)
	}
	again, _ := BuildCollection("e2e", "stub", "1.0.0")
	if !bytes.Equal(again.Tarball, c.Tarball) {
		t.Error("tarball is not reproducible")
	}
	members := untar(t, c.Tarball)
	var manifest struct {
		FileManifest struct {
			ChksumSHA256 string `json:"chksum_sha256"`
		} `json:"file_manifest_file"`
	}
	if err := json.Unmarshal(members["MANIFEST.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.FileManifest.ChksumSHA256 != hexSum(members["FILES.json"]) {
		t.Error("MANIFEST.json file_manifest_file checksum does not match FILES.json")
	}
	var files struct {
		Files []galaxyFile `json:"files"`
	}
	if err := json.Unmarshal(members["FILES.json"], &files); err != nil {
		t.Fatal(err)
	}
	for _, f := range files.Files {
		switch {
		case f.Name == ".":
		case f.Ftype == "dir":
			if _, ok := members[f.Name+"/"]; !ok {
				t.Errorf("FILES.json dir %s missing from tarball", f.Name)
			}
		default:
			body, ok := members[f.Name]
			if !ok || f.ChksumSHA256 == nil || *f.ChksumSHA256 != hexSum(body) {
				t.Errorf("FILES.json entry %s does not match tarball", f.Name)
			}
		}
	}
	e, err := ansible.ParseCollection(bytes.NewReader(c.Tarball))
	if err != nil {
		t.Fatal(err)
	}
	if e.Namespace != "e2e" || e.Name != "stub" || e.Version != "1.0.0" {
		t.Errorf("parsed %s.%s %s", e.Namespace, e.Name, e.Version)
	}
}

func TestGalaxyInstallFlow(t *testing.T) {
	old, err := BuildCollection("e2e", "stub", "0.9.0")
	if err != nil {
		t.Fatal(err)
	}
	c, err := BuildCollection("e2e", "stub", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	base := StartGalaxy(t, c, old)

	root := getDoc(t, base+"/api/")
	if v3 := root["available_versions"].(map[string]any)["v3"]; v3 != "v3/" {
		t.Fatalf("available_versions.v3 = %v", v3)
	}
	for _, prefix := range []string{galaxyCollections, galaxyIndex} {
		col := getDoc(t, base+prefix+"e2e/stub/")
		if col["name"] != "stub" || col["updated_at"] == "" {
			t.Errorf("collection doc %v", col)
		}
	}

	page := getDoc(t, base+galaxyCollections+"e2e/stub/versions/?limit=1")
	data := page["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["version"] != "1.0.0" {
		t.Fatalf("first page %v", data)
	}
	next, _ := page["links"].(map[string]any)["next"].(string)
	if !strings.HasPrefix(next, galaxyIndex) {
		t.Fatalf("links.next %q is not root-relative", next)
	}
	page = getDoc(t, base+next)
	if data := page["data"].([]any); len(data) != 1 || data[0].(map[string]any)["version"] != "0.9.0" {
		t.Fatalf("second page %v", data)
	}
	if page["links"].(map[string]any)["next"] != nil {
		t.Error("last page has a next link")
	}

	v := getDoc(t, base+galaxyCollections+"e2e/stub/versions/1.0.0/")
	art := v["artifact"].(map[string]any)
	if art["sha256"] != c.SHA256 || v["download_url"] != base+GalaxyArtifacts+"e2e-stub-1.0.0.tar.gz" {
		t.Fatalf("version doc %v", v)
	}
	body, status := get(t, v["download_url"].(string))
	if status != http.StatusOK || hexSum(body) != c.SHA256 {
		t.Fatalf("download: status %d sha256 %s", status, hexSum(body))
	}

	for _, p := range []string{"/api/v3/collections/e2e/missing/", "/api/v3/collections/e2e/stub/versions/9.9.9/", GalaxyArtifacts + "e2e-stub-9.9.9.tar.gz", "/api/v3/collections/e2e/stub/bogus/"} {
		if _, status := get(t, base+p); status != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, status)
		}
	}
}

// TestGalaxyLinksRewritten checks every link the stub emits is one the
// ansible provider points back at the remote, so clients never see the stub.
func TestGalaxyLinksRewritten(t *testing.T) {
	c, err := BuildCollection("e2e", "stub", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	base := StartGalaxy(t, c)
	remote := models.Remote{Name: "galaxy", BaseURL: base}
	p := &ansible.Provider{}
	for _, path := range []string{"/api/", galaxyCollections + "e2e/stub/", galaxyCollections + "e2e/stub/versions/", galaxyCollections + "e2e/stub/versions/1.0.0/"} {
		body, _ := get(t, base+path)
		out, err := p.RewriteResponse(body, remote)
		if err != nil || out == nil {
			t.Fatalf("rewrite %s: %v", path, err)
		}
		if strings.Contains(string(out), base) {
			t.Errorf("rewrite %s left a stub URL: %s", path, out)
		}
		var doc any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatal(err)
		}
		checkLinks(t, path, doc, false)
	}
}

func checkLinks(t *testing.T, path string, v any, link bool) {
	t.Helper()
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			checkLinks(t, path, e, false)
		}
	case map[string]any:
		for k, e := range v {
			if links, ok := e.(map[string]any); ok && k == "links" {
				for _, l := range links {
					checkLinks(t, path, l, true)
				}
				continue
			}
			checkLinks(t, path, e, k == "href" || k == "download_url")
		}
	case string:
		if link && !strings.HasPrefix(v, provider.RemoteMountPath+"galaxy/") {
			t.Errorf("rewrite %s: link %q does not point at the remote", path, v)
		}
	}
}
