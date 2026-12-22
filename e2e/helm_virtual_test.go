//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// TestHelmVirtualClient pulls a remote chart and a local chart through a helm
// virtual whose index.yaml is built in the background and served from the
// shared store (#54).
func TestHelmVirtualClient(t *testing.T) {
	t.Parallel()
	r := withRemote(t, "cl-helmv-remote", models.PackageHelm, "https://charts.jetstack.io")
	local := withRepo(t, `{"name":"cl-helmv-local","package_type":"helm","repo_type":"local"}`, "cl-helmv-local")
	uploadFile(t, local, "aa-helmv-internal-0.1.0.tgz", helmChart(t, "aa-helmv-internal", "0.1.0"))
	waitForLocalChart(t, local, "aa-helmv-internal-0.1.0.tgz")
	withVirtualMembers(t, "cl-helmv", models.PackageHelm, local, r)

	missThenHit(t, clientRun{image: imgHelm, script: `
helm pull cert-manager --repo "$AA/api/v1/virtual/cl-helmv" --version v1.16.2 -d /tmp
helm pull aa-helmv-internal --repo "$AA/api/v1/virtual/cl-helmv" --version 0.1.0 -d /tmp
ls /tmp/cert-manager-v1.16.2.tgz /tmp/aa-helmv-internal-0.1.0.tgz
`}, cached{r, re(`^charts/cert-manager-v1\.16\.2\.tgz$`)})

	start := time.Now()
	resp, err := http.Get(apiURL("/api/v1/virtual/cl-helmv/index.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/yaml" {
		t.Fatalf("warm index: status %d, content-type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if elapsed > time.Second {
		t.Errorf("warm index took %v, want under 1s", elapsed)
	}
	if want := apiURL("/api/v1/local/" + local + "/aa-helmv-internal-0.1.0.tgz"); !strings.Contains(string(body), want) {
		t.Errorf("warm index does not point at %s", want)
	}
	if strings.Contains(string(body), ".invalid") {
		t.Error("warm index leaked the placeholder base")
	}
}

// waitForLocalChart waits for the asynchronous upload hook to index file.
func waitForLocalChart(t *testing.T, repo, file string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		body, status := getBody(t, apiURL("/api/v1/local/"+repo+"/index.yaml"))
		if status == http.StatusOK && strings.Contains(string(body), file) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never listed %s: status %d", repo, file, status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func uploadFile(t *testing.T, repo, name string, data []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, apiURL("/api/v2/remotes/"+repo+"/files/"+name), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("build upload request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s: status %d: %s", name, resp.StatusCode, b)
	}
}

// helmChart packages a minimal chart the way `helm package` lays it out.
func helmChart(t *testing.T, name, version string) []byte {
	t.Helper()
	chart := "apiVersion: v2\nname: " + name + "\nversion: " + version + "\ntype: application\n"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name + "/Chart.yaml", Mode: 0o644, Size: int64(len(chart)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(chart)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
