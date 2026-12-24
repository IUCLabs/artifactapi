package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/config"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

var (
	testTS   *httptest.Server // the artifactapi router
	upstream *httptest.Server // mock upstream the proxy fetches from
	testSrv  *Server
)

func TestMain(m *testing.M) {
	ctx := context.Background()

	dsn, termPG, err := testsupport.StartPostgres(ctx)
	if err != nil {
		os.Exit(m.Run())
	}
	defer termPG()
	redisURL, termRedis, err := testsupport.StartRedis(ctx)
	if err != nil {
		termPG()
		os.Exit(m.Run())
	}
	defer termRedis()
	minio, termMinio, err := testsupport.StartMinio(ctx)
	if err != nil {
		termPG()
		termRedis()
		os.Exit(m.Run())
	}
	defer termMinio()

	u, _ := url.Parse(dsn)
	port, _ := strconv.Atoi(u.Port())
	cfg := &config.Config{
		ListenAddr:  ":0",
		DBHost:      u.Hostname(),
		DBPort:      port,
		DBUser:      "artifacts",
		DBPass:      "artifacts123",
		DBName:      "artifacts",
		DBSSL:       "disable",
		RedisURL:    redisURL,
		S3Endpoint:  minio.Endpoint,
		S3AccessKey: minio.AccessKey,
		S3SecretKey: minio.SecretKey,
		S3Bucket:    "server-test",

		S3HealthUpThreshold:   3,
		S3HealthDownThreshold: 3,
		S3HealthInterval:      3 * time.Second,
		S3HealthTimeout:       1500 * time.Millisecond,
		VaultHealthInterval:   time.Minute,
		ShutdownTimeout:       5 * time.Second,
	}

	var srv *Server
	for i := 0; i < 20; i++ { // tolerate MinIO reporting ready before bucket ops succeed
		if srv, err = New(cfg, "test-version"); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		panic(err)
	}
	testSrv = srv
	bgCtx, bgCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	startLoops(bgCtx, &bgWG, srv.builders()...)
	testTS = httptest.NewServer(srv.router)
	upstream = httptest.NewServer(http.HandlerFunc(mockUpstream))

	code := m.Run()

	bgCancel()
	bgWG.Wait()
	testTS.Close()
	upstream.Close()
	termMinio()
	termRedis()
	termPG()
	if code != 0 {
		os.Exit(code)
	}
}

func mockUpstream(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/data/file.bin":
		_, _ = w.Write([]byte("upstream blob payload"))
	case "/helm-a/index.yaml":
		_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  alpha:\n    - name: alpha\n      version: 1.0.0\n      urls: [charts/alpha-1.0.0.tgz]\n"))
	case "/helm-b/index.yaml":
		_, _ = w.Write([]byte("apiVersion: v1\nentries:\n  beta:\n    - name: beta\n      version: 2.0.0\n      urls: [charts/beta-2.0.0.tgz]\n"))
	default:
		http.NotFound(w, r)
	}
}

func requireStack(t *testing.T) {
	t.Helper()
	if testTS == nil {
		t.Skip("Docker unavailable; skipping server integration test")
	}
}

func req(t *testing.T, method, path string, body string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	rq, _ := http.NewRequest(method, testTS.URL+path, r)
	if body != "" {
		rq.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// reqNoRedirect issues a request without following redirects so the response's
// status and Location header can be asserted directly.
func reqNoRedirect(t *testing.T, method, path string) *http.Response {
	t.Helper()
	rq, _ := http.NewRequest(method, testTS.URL+path, nil)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(rq)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	_ = resp.Body.Close()
	return resp
}

func TestServerHealthAndRoot(t *testing.T) {
	requireStack(t)
	if resp, _ := req(t, "GET", "/health", ""); resp.StatusCode != 200 {
		t.Errorf("health: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/ready", ""); resp.StatusCode != 200 {
		t.Errorf("ready: %d", resp.StatusCode)
	}
	if resp := reqNoRedirect(t, "GET", "/"); resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/ui/" {
		t.Errorf("root redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, b := req(t, "GET", "/version", ""); resp.StatusCode != 200 || !strings.Contains(string(b), "test-version") {
		t.Errorf("version: %d %s", resp.StatusCode, b)
	}
	if resp, _ := req(t, "GET", "/api/v2/health", ""); resp.StatusCode != 200 {
		t.Errorf("health v2: %d", resp.StatusCode)
	}
}

func TestServerRemoteAndProxy(t *testing.T) {
	requireStack(t)
	create := fmt.Sprintf(`{"name":"srv-remote","package_type":"generic","repo_type":"remote","base_url":%q,"stale_on_error":true}`, upstream.URL)
	if resp, b := req(t, "POST", "/api/v2/remotes", create); resp.StatusCode != 201 {
		t.Fatalf("create remote: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-remote", "")

	if resp, _ := req(t, "GET", "/api/v2/remotes/srv-remote", ""); resp.StatusCode != 200 {
		t.Errorf("get remote: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v2/remotes", ""); resp.StatusCode != 200 {
		t.Errorf("list remotes: %d", resp.StatusCode)
	}

	// Proxy fetch: miss then hit.
	resp, b := req(t, "GET", "/api/v1/remote/srv-remote/data/file.bin", "")
	if resp.StatusCode != 200 || string(b) != "upstream blob payload" {
		t.Fatalf("proxy miss: %d %s", resp.StatusCode, b)
	}
	if src := resp.Header.Get("X-Artifact-Source"); src != "remote" {
		t.Errorf("expected remote source, got %q", src)
	}
	resp, _ = req(t, "GET", "/api/v1/remote/srv-remote/data/file.bin", "")
	if resp.Header.Get("X-Artifact-Source") != "cache" {
		t.Errorf("second fetch should be cache: %q", resp.Header.Get("X-Artifact-Source"))
	}

	// Objects listing + stats now that we have an artifact.
	if resp, _ := req(t, "GET", "/api/v2/remotes/srv-remote/objects", ""); resp.StatusCode != 200 {
		t.Errorf("objects: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v2/stats", ""); resp.StatusCode != 200 {
		t.Errorf("stats: %d", resp.StatusCode)
	}
	for _, p := range []string{"/api/v2/stats/top-remotes", "/api/v2/stats/top-files-by-hits", "/api/v2/stats/top-files-by-bandwidth"} {
		if resp, _ := req(t, "GET", p, ""); resp.StatusCode != 200 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
}

func TestServerLocalUpload(t *testing.T) {
	requireStack(t)
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-local","package_type":"generic","repo_type":"local"}`); resp.StatusCode != 201 {
		t.Fatalf("create local: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-local", "")

	rq, _ := http.NewRequest("PUT", testTS.URL+"/api/v2/remotes/srv-local/files/dir/hello.bin", strings.NewReader("local payload"))
	rq.Header.Set("Content-Type", "text/plain") // exercise the content-type branch
	resp, err := http.DefaultClient.Do(rq)
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("upload: %v %d", err, resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp, b := req(t, "GET", "/api/v1/local/srv-local/dir/hello.bin", "")
	if resp.StatusCode != 200 || string(b) != "local payload" {
		t.Errorf("download local: %d %s", resp.StatusCode, b)
	}
	// Also download via the v2 files endpoint.
	if resp, b := req(t, "GET", "/api/v2/remotes/srv-local/files/dir/hello.bin", ""); resp.StatusCode != 200 || string(b) != "local payload" {
		t.Errorf("v2 download: %d %s", resp.StatusCode, b)
	}
}

func TestServerVirtualMerge(t *testing.T) {
	requireStack(t)
	for _, m := range []string{"a", "b"} {
		body := fmt.Sprintf(`{"name":"srv-helm-%s","package_type":"helm","repo_type":"remote","base_url":"%s/helm-%s","stale_on_error":true}`, m, upstream.URL, m)
		if resp, b := req(t, "POST", "/api/v2/remotes", body); resp.StatusCode != 201 {
			t.Fatalf("create helm-%s: %d %s", m, resp.StatusCode, b)
		}
		defer req(t, "DELETE", "/api/v2/remotes/srv-helm-"+m, "")
	}
	if resp, b := req(t, "POST", "/api/v2/virtuals", `{"name":"srv-vh","package_type":"helm","members":["srv-helm-a","srv-helm-b"]}`); resp.StatusCode != 201 {
		t.Fatalf("create virtual: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/virtuals/srv-vh", "")

	resp, b := req(t, "GET", "/api/v1/virtual/srv-vh/index.yaml", "")
	if resp.StatusCode != 200 {
		t.Fatalf("virtual fetch: %d %s", resp.StatusCode, b)
	}
	s := string(b)
	if !strings.Contains(s, "alpha") || !strings.Contains(s, "beta") {
		t.Errorf("merged index missing charts: %s", s)
	}
}

func TestServerProbe(t *testing.T) {
	requireStack(t)
	create := fmt.Sprintf(`{"name":"srv-probe","package_type":"generic","repo_type":"remote","base_url":%q,"stale_on_error":true}`, upstream.URL)
	req(t, "POST", "/api/v2/remotes", create)
	defer req(t, "DELETE", "/api/v2/remotes/srv-probe", "")

	// Reachable path -> status 200 in the probe body.
	if resp, b := req(t, "POST", "/api/v2/probe", `{"remote":"srv-probe","path":"data/file.bin"}`); resp.StatusCode != 200 || !strings.Contains(string(b), `"status":200`) {
		t.Errorf("probe reachable: %d %s", resp.StatusCode, b)
	}
	// Missing upstream path -> upstream error reported (502) in the body.
	if resp, b := req(t, "POST", "/api/v2/probe", `{"remote":"srv-probe","path":"missing"}`); resp.StatusCode != 200 || !strings.Contains(string(b), `"status":502`) {
		t.Errorf("probe missing: %d %s", resp.StatusCode, b)
	}
	// Unknown remote -> 404 in the body.
	if resp, b := req(t, "POST", "/api/v2/probe", `{"remote":"nope","path":"x"}`); resp.StatusCode != 200 || !strings.Contains(string(b), `"status":404`) {
		t.Errorf("probe unknown: %d %s", resp.StatusCode, b)
	}
	// Bad requests.
	if resp, _ := req(t, "POST", "/api/v2/probe", `{}`); resp.StatusCode != 400 {
		t.Errorf("probe missing fields: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "POST", "/api/v2/probe", `not json`); resp.StatusCode != 400 {
		t.Errorf("probe invalid json: %d", resp.StatusCode)
	}
}

func put(t *testing.T, path string, body []byte) (*http.Response, []byte) {
	t.Helper()
	rq, _ := http.NewRequest("PUT", testTS.URL+path, bytes.NewReader(body))
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestServerLocalPyPI(t *testing.T) {
	requireStack(t)
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-pypi","package_type":"pypi","repo_type":"local"}`); resp.StatusCode != 201 {
		t.Fatalf("create pypi local: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-pypi", "")

	if resp, b := put(t, "/api/v2/remotes/srv-pypi/files/foo-1.0-py3-none-any.whl", []byte("wheel bytes")); resp.StatusCode != 201 {
		t.Fatalf("upload wheel: %d %s", resp.StatusCode, b)
	}
	// Re-uploading the same file is rejected.
	if resp, _ := put(t, "/api/v2/remotes/srv-pypi/files/foo-1.0-py3-none-any.whl", []byte("again")); resp.StatusCode != 409 {
		t.Errorf("expected 409 on overwrite, got %d", resp.StatusCode)
	}
	// Invalid pypi filename rejected.
	if resp, _ := put(t, "/api/v2/remotes/srv-pypi/files/not-a-package.txt", []byte("x")); resp.StatusCode != 400 {
		t.Errorf("expected 400 for bad filename, got %d", resp.StatusCode)
	}

	if resp, b := req(t, "GET", "/api/v1/local/srv-pypi/simple/", ""); resp.StatusCode != 200 || !strings.Contains(string(b), "foo") {
		t.Errorf("simple index: %d %s", resp.StatusCode, b)
	}
	if resp, b := req(t, "GET", "/api/v1/local/srv-pypi/simple/foo/", ""); resp.StatusCode != 200 || !strings.Contains(string(b), "foo-1.0-py3-none-any.whl") {
		t.Errorf("package index: %d %s", resp.StatusCode, b)
	}
}

var primaryHrefRE = regexp.MustCompile(`href="(repodata/[0-9a-f]{64}-primary\.xml\.gz)"`)

// rpmPrimary fetches repomd.xml under base and the primary it references,
// returning the unzipped primary or "" while either is not served yet.
func rpmPrimary(t *testing.T, base string) string {
	t.Helper()
	resp, repomd := req(t, "GET", base+"/repodata/repomd.xml", "")
	if resp.StatusCode != 200 {
		return ""
	}
	m := primaryHrefRE.FindSubmatch(repomd)
	if m == nil {
		t.Fatalf("%s repomd has no primary href: %s", base, repomd)
	}
	resp, gz := req(t, "GET", base+"/"+string(m[1]), "")
	if resp.StatusCode != 200 {
		return ""
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("%s primary not gzip: %v", base, err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// awaitPrimary polls until base serves a primary that ok accepts.
func awaitPrimary(t *testing.T, base, what string, ok func(string) bool) string {
	t.Helper()
	var primary string
	for i := 0; i < 80; i++ {
		if primary = rpmPrimary(t, base); primary != "" && ok(primary) {
			return primary
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("%s: %s never served: %s", base, what, primary)
	return ""
}

// TestServerLocalRPMRepodata drives a local rpm repo through the real stack:
// an empty repo serves a valid index, and an upload and a delete each show in
// repodata built in the background and served from the shared cache.
func TestServerLocalRPMRepodata(t *testing.T) {
	requireStack(t)
	rpm := testsupport.MinimalRPM("e2e-testpkg", "1.0", "1", "noarch")
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-rpm","package_type":"rpm","repo_type":"local"}`); resp.StatusCode != 201 {
		t.Fatalf("create rpm local: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-rpm", "")
	const base = "/api/v1/local/srv-rpm"

	awaitPrimary(t, base, "empty index", func(p string) bool { return strings.Contains(p, `packages="0"`) })

	if resp, b := put(t, "/api/v2/remotes/srv-rpm/files/e2e-testpkg-1.0-1.noarch.rpm", rpm); resp.StatusCode != 201 {
		t.Fatalf("upload rpm: %d %s", resp.StatusCode, b)
	}
	awaitPrimary(t, base, "uploaded package", func(p string) bool { return strings.Contains(p, "<name>e2e-testpkg</name>") })

	var built bool
	if err := testSrv.db.Pool.QueryRow(context.Background(),
		`SELECT repomd_hash IS NOT NULL FROM rpm_repodata WHERE remote_name = 'srv-rpm'`).Scan(&built); err != nil || !built {
		t.Fatalf("local repodata not recorded in rpm_repodata: built=%v err=%v", built, err)
	}

	if resp, b := req(t, "DELETE", "/api/v2/remotes/srv-rpm/files/Packages/e2e-testpkg-1.0-1.noarch.rpm", ""); resp.StatusCode != 204 {
		t.Fatalf("delete rpm: %d %s", resp.StatusCode, b)
	}
	awaitPrimary(t, base, "index without the deleted package", func(p string) bool { return !strings.Contains(p, "e2e-testpkg") })
}

// TestServerVirtualServesLocalRPMFromCache checks a virtual reads its local rpm
// member's published set: a row that no build has picked up yet, which a
// per-request build would list, stays out of the merged index.
func TestServerVirtualServesLocalRPMFromCache(t *testing.T) {
	requireStack(t)
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-rpm-vm","package_type":"rpm","repo_type":"local"}`); resp.StatusCode != 201 {
		t.Fatalf("create rpm local: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-rpm-vm", "")
	if resp, b := put(t, "/api/v2/remotes/srv-rpm-vm/files/cachedpkg-1.0-1.noarch.rpm", testsupport.MinimalRPM("cachedpkg", "1.0", "1", "noarch")); resp.StatusCode != 201 {
		t.Fatalf("upload rpm: %d %s", resp.StatusCode, b)
	}
	awaitPrimary(t, "/api/v1/local/srv-rpm-vm", "uploaded package", func(p string) bool { return strings.Contains(p, "<name>cachedpkg</name>") })

	// One statement, so no build can see the row before the fingerprint claims it is built.
	if _, err := testSrv.db.Pool.Exec(context.Background(), `
		WITH ins AS (
			INSERT INTO rpm_metadata (repo_name, file_path, content_hash, name, version, release, arch)
			VALUES ('srv-rpm-vm', 'Packages/unbuilt-1-1.noarch.rpm', 'sha256:unbuilt', 'unbuiltpkg', '1', '1', 'noarch')
			RETURNING id)
		UPDATE rpm_repodata SET fp_generation = fp_generation + 1 FROM ins WHERE remote_name = 'srv-rpm-vm'
	`); err != nil {
		t.Fatal(err)
	}
	var current bool
	if err := testSrv.db.Pool.QueryRow(context.Background(), `
		SELECT g.fp_generation = n.generation FROM rpm_repodata g JOIN rpm_metadata_generation n ON n.repo_name = g.remote_name
		 WHERE g.remote_name = 'srv-rpm-vm'`).Scan(&current); err != nil || !current {
		t.Fatalf("hand-inserted row left the set looking stale: current=%v err=%v", current, err)
	}

	if resp, b := req(t, "POST", "/api/v2/virtuals", `{"name":"srv-vrpm","package_type":"rpm","members":["srv-rpm-vm"]}`); resp.StatusCode != 201 {
		t.Fatalf("create virtual: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/virtuals/srv-vrpm", "")
	primary := awaitPrimary(t, "/api/v1/virtual/srv-vrpm", "merged index", func(p string) bool { return strings.Contains(p, "<name>cachedpkg</name>") })
	if strings.Contains(primary, "unbuiltpkg") {
		t.Fatal("virtual built its local member's repodata per request instead of reading the published set")
	}
}

// TestServerVirtualWaitsForColdLocalRPMMember asks a virtual for its index
// while its local member has never been built: the virtual never builds the
// member itself, and serves the upload once the member's own build lands.
func TestServerVirtualWaitsForColdLocalRPMMember(t *testing.T) {
	requireStack(t)
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-rpm-cold","package_type":"rpm","repo_type":"local"}`); resp.StatusCode != 201 {
		t.Fatalf("create rpm local: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-rpm-cold", "")
	if resp, b := req(t, "POST", "/api/v2/virtuals", `{"name":"srv-vrpm-cold","package_type":"rpm","members":["srv-rpm-cold"]}`); resp.StatusCode != 201 {
		t.Fatalf("create virtual: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/virtuals/srv-vrpm-cold", "")
	if resp, b := put(t, "/api/v2/remotes/srv-rpm-cold/files/coldpkg-1.0-1.noarch.rpm", testsupport.MinimalRPM("coldpkg", "1.0", "1", "noarch")); resp.StatusCode != 201 {
		t.Fatalf("upload rpm: %d %s", resp.StatusCode, b)
	}

	var built bool
	if err := testSrv.db.Pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM rpm_repodata WHERE remote_name = 'srv-rpm-cold' AND repomd_hash IS NOT NULL)`).Scan(&built); err != nil {
		t.Fatal(err)
	}
	if built {
		t.Skip("a periodic sweep built the member before the virtual asked")
	}
	awaitPrimary(t, "/api/v1/virtual/srv-vrpm-cold", "cold member's upload", func(p string) bool { return strings.Contains(p, "<name>coldpkg</name>") })
}

func TestServerObjectEviction(t *testing.T) {
	requireStack(t)
	create := fmt.Sprintf(`{"name":"srv-evict","package_type":"generic","repo_type":"remote","base_url":%q,"stale_on_error":true}`, upstream.URL)
	req(t, "POST", "/api/v2/remotes", create)
	defer req(t, "DELETE", "/api/v2/remotes/srv-evict", "")

	resp, _ := req(t, "GET", "/api/v1/remote/srv-evict/data/file.bin", "")
	_ = resp.Body.Close()
	if resp, _ := req(t, "DELETE", "/api/v2/remotes/srv-evict/objects/data/file.bin", ""); resp.StatusCode >= 400 {
		t.Errorf("evict object: %d", resp.StatusCode)
	}
}

func TestServerValidationErrors(t *testing.T) {
	requireStack(t)
	if resp, _ := req(t, "POST", "/api/v2/remotes", `{"name":"bad","package_type":"bogus","base_url":"https://x"}`); resp.StatusCode != 400 {
		t.Errorf("invalid package type: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "POST", "/api/v2/remotes", `{"name":"bad","package_type":"generic","repo_type":"remote"}`); resp.StatusCode != 400 {
		t.Errorf("missing base_url: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "POST", "/api/v2/remotes", `not json`); resp.StatusCode != 400 {
		t.Errorf("invalid json: %d", resp.StatusCode)
	}
	// Invalid regex pattern -> 400 from ValidatePatterns.
	if resp, _ := req(t, "POST", "/api/v2/remotes", `{"name":"badre","package_type":"generic","repo_type":"remote","base_url":"https://x","blocklist":["[unterminated"]}`); resp.StatusCode != 400 {
		t.Errorf("invalid regex: %d", resp.StatusCode)
	}
}

func TestServerDockerAndHead(t *testing.T) {
	requireStack(t)
	create := fmt.Sprintf(`{"name":"srv-docker","package_type":"generic","repo_type":"remote","base_url":%q,"stale_on_error":true}`, upstream.URL)
	req(t, "POST", "/api/v2/remotes", create)
	defer req(t, "DELETE", "/api/v2/remotes/srv-docker", "")

	// Docker registry ping.
	if resp, _ := req(t, "GET", "/v2/", ""); resp.StatusCode != 200 {
		t.Errorf("docker ping: %d", resp.StatusCode)
	}
	// HEAD through the docker route resolves metadata (uncached -> upstream).
	rq, _ := http.NewRequest("HEAD", testTS.URL+"/v2/srv-docker/data/file.bin", nil)
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("head status: %d", resp.StatusCode)
	}
}

func TestServerRemoteUpdateAndVirtualCRUD(t *testing.T) {
	requireStack(t)
	req(t, "POST", "/api/v2/remotes", `{"name":"srv-upd","package_type":"helm","repo_type":"remote","base_url":"https://a.example.com","stale_on_error":true}`)
	defer req(t, "DELETE", "/api/v2/remotes/srv-upd", "")
	if resp, b := req(t, "PUT", "/api/v2/remotes/srv-upd", `{"package_type":"helm","base_url":"https://b.example.com","stale_on_error":true}`); resp.StatusCode != 200 {
		t.Errorf("update remote: %d %s", resp.StatusCode, b)
	}

	req(t, "POST", "/api/v2/virtuals", `{"name":"srv-v2","package_type":"helm","members":["srv-upd"]}`)
	defer req(t, "DELETE", "/api/v2/virtuals/srv-v2", "")
	if resp, _ := req(t, "GET", "/api/v2/virtuals/srv-v2", ""); resp.StatusCode != 200 {
		t.Errorf("get virtual: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v2/virtuals", ""); resp.StatusCode != 200 {
		t.Errorf("list virtuals: %d", resp.StatusCode)
	}
	if resp, b := req(t, "PUT", "/api/v2/virtuals/srv-v2", `{"package_type":"helm","members":["srv-upd"]}`); resp.StatusCode != 200 {
		t.Errorf("update virtual: %d %s", resp.StatusCode, b)
	}
}

func TestServerRemoteServeStaleRoundTrip(t *testing.T) {
	requireStack(t)
	if resp, b := req(t, "POST", "/api/v2/remotes", `{"name":"srv-ss","package_type":"rpm","repo_type":"remote","base_url":"https://a.example.com","serve_stale":true}`); resp.StatusCode != 201 {
		t.Fatalf("create remote: %d %s", resp.StatusCode, b)
	}
	defer req(t, "DELETE", "/api/v2/remotes/srv-ss", "")
	get := func(want string) {
		t.Helper()
		if _, b := req(t, "GET", "/api/v2/remotes/srv-ss", ""); !strings.Contains(string(b), want) {
			t.Errorf("get remote: want %s in %s", want, b)
		}
	}
	get(`"serve_stale":true`)
	if resp, b := req(t, "PUT", "/api/v2/remotes/srv-ss", `{"package_type":"rpm","base_url":"https://a.example.com"}`); resp.StatusCode != 200 {
		t.Fatalf("update remote: %d %s", resp.StatusCode, b)
	}
	get(`"serve_stale":false`)
}

func TestServerLocalRemoveAndMissing(t *testing.T) {
	requireStack(t)
	req(t, "POST", "/api/v2/remotes", `{"name":"srv-rm","package_type":"generic","repo_type":"local"}`)
	defer req(t, "DELETE", "/api/v2/remotes/srv-rm", "")

	put(t, "/api/v2/remotes/srv-rm/files/a/b.bin", []byte("payload"))
	if resp, _ := req(t, "DELETE", "/api/v2/remotes/srv-rm/files/a/b.bin", ""); resp.StatusCode >= 400 {
		t.Errorf("delete local file: %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v1/local/srv-rm/a/b.bin", ""); resp.StatusCode != 404 {
		t.Errorf("expected 404 for removed file, got %d", resp.StatusCode)
	}
}

func TestServerLocalUploadErrors(t *testing.T) {
	requireStack(t)
	// Uploading to a remote-type repo is rejected.
	create := fmt.Sprintf(`{"name":"srv-uerr","package_type":"generic","repo_type":"remote","base_url":%q,"stale_on_error":true}`, upstream.URL)
	req(t, "POST", "/api/v2/remotes", create)
	defer req(t, "DELETE", "/api/v2/remotes/srv-uerr", "")
	if resp, _ := put(t, "/api/v2/remotes/srv-uerr/files/x.bin", []byte("x")); resp.StatusCode != 400 {
		t.Errorf("upload to remote repo should be 400, got %d", resp.StatusCode)
	}

	// Duplicate generic upload is a conflict.
	req(t, "POST", "/api/v2/remotes", `{"name":"srv-dup","package_type":"generic","repo_type":"local"}`)
	defer req(t, "DELETE", "/api/v2/remotes/srv-dup", "")
	put(t, "/api/v2/remotes/srv-dup/files/dup.bin", []byte("one"))
	if resp, _ := put(t, "/api/v2/remotes/srv-dup/files/dup.bin", []byte("two")); resp.StatusCode != 409 {
		t.Errorf("duplicate upload should be 409, got %d", resp.StatusCode)
	}

	// Download of a missing local file is 404.
	if resp, _ := req(t, "GET", "/api/v1/local/srv-dup/does/not/exist", ""); resp.StatusCode != 404 {
		t.Errorf("missing local download should be 404, got %d", resp.StatusCode)
	}
	// Unknown virtual is 404.
	if resp, _ := req(t, "GET", "/api/v1/virtual/nope/index.yaml", ""); resp.StatusCode != 404 {
		t.Errorf("unknown virtual should be 404, got %d", resp.StatusCode)
	}
}

func TestServerEvents(t *testing.T) {
	requireStack(t)
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(testTS.URL + "/api/v2/events")
	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("events status: %d", resp.StatusCode)
		}
	}
	// A timeout is expected for a streaming endpoint; the handler still ran.
}

// resetAfterRun undoes the shutdown state Run leaves on the shared testSrv.
func resetAfterRun(t *testing.T) {
	t.Cleanup(func() {
		testSrv.drain.draining.Store(false)
		testSrv.closeBy = time.Time{}
	})
}

func TestRunOnListener(t *testing.T) {
	requireStack(t)
	resetAfterRun(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- testSrv.RunOnListener(ctx, ln) }()

	base := "http://" + ln.Addr().String()
	ok := false
	for i := 0; i < 50; i++ {
		if resp, e := http.Get(base + "/health"); e == nil {
			_ = resp.Body.Close()
			ok = resp.StatusCode == 200
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ok {
		t.Error("server did not serve /health")
	}
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("RunOnListener returned error: %v", err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("RunOnListener did not shut down")
	}
}

func TestRun(t *testing.T) {
	requireStack(t)
	resetAfterRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- testSrv.Run(ctx) }()
	time.Sleep(300 * time.Millisecond) // let it bind and start serving
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Errorf("Run returned error: %v", err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("Run did not shut down")
	}
}

func TestServerVirtualUnreachableMembers(t *testing.T) {
	requireStack(t)
	req(t, "POST", "/api/v2/remotes", `{"name":"srv-vdead","package_type":"helm","repo_type":"remote","base_url":"http://127.0.0.1:1"}`)
	defer req(t, "DELETE", "/api/v2/remotes/srv-vdead", "")
	req(t, "POST", "/api/v2/virtuals", `{"name":"srv-vbad","package_type":"helm","members":["srv-vdead"]}`)
	defer req(t, "DELETE", "/api/v2/virtuals/srv-vbad", "")
	if resp, _ := req(t, "GET", "/api/v1/virtual/srv-vbad/index.yaml", ""); resp.StatusCode != 502 {
		t.Errorf("virtual with dead members = %d, want 502", resp.StatusCode)
	}

	// A virtual whose only member does not exist serves an empty index.
	req(t, "POST", "/api/v2/virtuals", `{"name":"srv-vgone","package_type":"helm","members":["nonexistent-member"]}`)
	defer req(t, "DELETE", "/api/v2/virtuals/srv-vgone", "")
	if resp, b := req(t, "GET", "/api/v1/virtual/srv-vgone/index.yaml", ""); resp.StatusCode != 200 || !strings.Contains(string(b), "entries: {}") {
		t.Errorf("virtual with only missing members = %d %s, want 200 and an empty index", resp.StatusCode, b)
	}
}

func TestServerVirtualLocalPyPIMerge(t *testing.T) {
	requireStack(t)
	for _, n := range []string{"a", "b"} {
		req(t, "POST", "/api/v2/remotes", `{"name":"srv-pm-`+n+`","package_type":"pypi","repo_type":"local"}`)
		defer req(t, "DELETE", "/api/v2/remotes/srv-pm-"+n, "")
	}
	put(t, "/api/v2/remotes/srv-pm-a/files/foo-1.0-py3-none-any.whl", []byte("foo"))
	put(t, "/api/v2/remotes/srv-pm-b/files/bar-2.0-py3-none-any.whl", []byte("bar"))
	req(t, "POST", "/api/v2/virtuals", `{"name":"srv-pmv","package_type":"pypi","members":["srv-pm-a","srv-pm-b"]}`)
	defer req(t, "DELETE", "/api/v2/virtuals/srv-pmv", "")

	resp, b := req(t, "GET", "/api/v1/virtual/srv-pmv/simple/", "")
	if resp.StatusCode != 200 {
		t.Fatalf("virtual pypi index: %d %s", resp.StatusCode, b)
	}
	if s := string(b); !strings.Contains(s, "foo") || !strings.Contains(s, "bar") {
		t.Errorf("merged local pypi index missing packages: %s", s)
	}
}

func TestServerProxyErrors(t *testing.T) {
	requireStack(t)
	// Blocklisted path -> 403 propagated through handleProxy.
	block := fmt.Sprintf(`{"name":"srv-block","package_type":"generic","repo_type":"remote","base_url":%q,"blocklist":["\\.secret$"],"stale_on_error":true}`, upstream.URL)
	req(t, "POST", "/api/v2/remotes", block)
	defer req(t, "DELETE", "/api/v2/remotes/srv-block", "")
	if resp, _ := req(t, "GET", "/api/v1/remote/srv-block/x.secret", ""); resp.StatusCode != 403 {
		t.Errorf("blocklisted GET = %d, want 403", resp.StatusCode)
	}
	rq, _ := http.NewRequest("HEAD", testTS.URL+"/v2/srv-block/x.secret", nil)
	if resp, err := http.DefaultClient.Do(rq); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("blocklisted HEAD = %d, want 403", resp.StatusCode)
		}
	}

	// Unreachable upstream, no stale copy -> 502 bad gateway.
	dead := `{"name":"srv-dead","package_type":"generic","repo_type":"remote","base_url":"http://127.0.0.1:1","stale_on_error":false}`
	req(t, "POST", "/api/v2/remotes", dead)
	defer req(t, "DELETE", "/api/v2/remotes/srv-dead", "")
	if resp, _ := req(t, "GET", "/api/v1/remote/srv-dead/x", ""); resp.StatusCode != 502 {
		t.Errorf("dead upstream GET = %d, want 502", resp.StatusCode)
	}
}

func TestServerLocalMissingBlob(t *testing.T) {
	requireStack(t)
	req(t, "POST", "/api/v2/remotes", `{"name":"srv-ghost","package_type":"generic","repo_type":"local"}`)
	defer req(t, "DELETE", "/api/v2/remotes/srv-ghost", "")

	ctx := context.Background()
	// A local file whose blob object is absent from the store.
	if err := testSrv.db.UpsertBlob(ctx, "sha256:ghost", "blobs/sha256/ghost-missing", 5, "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := testSrv.db.CreateLocalFile(ctx, "srv-ghost", "ghost.bin", "sha256:ghost"); err != nil {
		t.Fatalf("create local file: %v", err)
	}

	if resp, _ := req(t, "GET", "/api/v1/local/srv-ghost/ghost.bin", ""); resp.StatusCode != 500 {
		t.Errorf("v1 download missing blob = %d, want 500", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v2/remotes/srv-ghost/files/ghost.bin", ""); resp.StatusCode != 500 {
		t.Errorf("v2 download missing blob = %d, want 500", resp.StatusCode)
	}
}

func TestServerBogusProviderType(t *testing.T) {
	requireStack(t)
	// Insert a remote with an unregistered package type directly, bypassing
	// validation, to exercise the provider-not-found branches.
	_, err := testSrv.db.Pool.Exec(context.Background(),
		`INSERT INTO remotes (name, package_type, repo_type, base_url) VALUES ($1,'bogus','remote','https://x')`, "srv-bogus")
	if err != nil {
		t.Fatalf("insert bogus remote: %v", err)
	}
	defer func() {
		_, _ = testSrv.db.Pool.Exec(context.Background(), `DELETE FROM remotes WHERE name='srv-bogus'`)
	}()

	if resp, _ := req(t, "GET", "/api/v1/remote/srv-bogus/x", ""); resp.StatusCode != 500 {
		t.Errorf("bogus provider GET = %d, want 500", resp.StatusCode)
	}
	rq, _ := http.NewRequest("HEAD", testTS.URL+"/v2/srv-bogus/x", nil)
	if resp, err := http.DefaultClient.Do(rq); err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode != 500 {
			t.Errorf("bogus provider HEAD = %d, want 500", resp.StatusCode)
		}
	}
	if resp, b := req(t, "POST", "/api/v2/probe", `{"remote":"srv-bogus","path":"x"}`); resp.StatusCode != 200 || !strings.Contains(string(b), `"status":500`) {
		t.Errorf("bogus provider probe: %d %s", resp.StatusCode, b)
	}
}

func TestServerNotFound(t *testing.T) {
	requireStack(t)
	if resp, _ := req(t, "GET", "/api/v2/remotes/does-not-exist", ""); resp.StatusCode != 404 {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
	if resp, _ := req(t, "GET", "/api/v1/remote/nope/x", ""); resp.StatusCode != 404 {
		t.Errorf("expected 404 for unknown remote, got %d", resp.StatusCode)
	}
	// Unknown local repo -> 404 in handleLocal.
	if resp, _ := req(t, "GET", "/api/v1/local/nope/x", ""); resp.StatusCode != 404 {
		t.Errorf("expected 404 for unknown local repo, got %d", resp.StatusCode)
	}
}

func TestHealthReportsStoreKey(t *testing.T) {
	requireStack(t)
	ctx := context.Background()
	if err := testSrv.cache.SetStoreHealth(ctx, false, time.Minute); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testSrv.cache.SetStoreHealth(ctx, true, time.Millisecond) }()
	if _, b := req(t, "GET", "/api/v2/health", ""); !strings.Contains(string(b), `"s3":"error"`) || !strings.Contains(string(b), `"status":"degraded"`) {
		t.Errorf("health with the store key down: %s", b)
	}
	if err := testSrv.cache.SetStoreHealth(ctx, true, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, b := req(t, "GET", "/api/v2/health", ""); !strings.Contains(string(b), `"s3":"ok"`) {
		t.Errorf("health with the store key up: %s", b)
	}
}
