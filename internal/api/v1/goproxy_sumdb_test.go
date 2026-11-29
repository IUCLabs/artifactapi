package v1

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

type sumdbUpstream struct {
	mu    sync.Mutex
	hits  map[string]int
	auths []string
}

func (u *sumdbUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[path]
}

func sumdbTestServer(t *testing.T) (h *ProxyHandler, srvURL, remote string, up *sumdbUpstream) {
	t.Helper()
	h, srv := npmTestServer(t)
	up = &sumdbUpstream{hits: map[string]int{}}
	sumdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.mu.Lock()
		up.hits[r.URL.Path]++
		n := up.hits[r.URL.Path]
		up.auths = append(up.auths, r.Header.Get("Authorization"))
		up.mu.Unlock()
		if r.URL.Path == "/lookup/example.com/missing@v1.0.0" {
			http.Error(w, "not found: example.com/missing@v1.0.0", http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, "%s#%d", r.URL.Path, n)
	}))
	t.Cleanup(sumdb.Close)
	prev := goproxy.SumDBUpstream
	goproxy.SumDBUpstream = sumdb.URL
	t.Cleanup(func() { goproxy.SumDBUpstream = prev })

	remote = fmt.Sprintf("go-sumdb-%d", time.Now().UnixNano())
	if err := h.db.CreateRemote(context.Background(), &models.Remote{
		Name: remote, PackageType: models.PackageGoProxy, RepoType: models.RepoTypeRemote,
		BaseURL: "http://127.0.0.1:1", Username: "user", Password: "secret", MutableTTL: 3600,
	}); err != nil {
		t.Fatal(err)
	}
	return h, srv.URL, remote, up
}

func sumdbRemoteBase(t *testing.T) (string, *sumdbUpstream) {
	t.Helper()
	_, srvURL, remote, up := sumdbTestServer(t)
	return srvURL + "/api/v1/remote/" + remote, up
}

func TestGoSumDBSupported(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	if code, _ := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/supported", ""); code != http.StatusOK {
		t.Fatalf("supported = %d, want 200", code)
	}
	if up.count("/supported") != 0 {
		t.Error("supported should be answered locally")
	}
}

func TestGoSumDBRejectsOtherNames(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	for _, p := range []string{
		"/sumdb/sum.golang.google.cn/supported",
		"/sumdb/evil.example.com/latest",
		"/sumdb/sum.golang.org/tile/8/0/12",
		"/sumdb/sum.golang.org/other",
	} {
		if code, _ := npmDo(t, http.MethodGet, base+p, ""); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	if len(up.hits) != 0 {
		t.Errorf("rejected paths reached upstream: %v", up.hits)
	}
}

func TestGoSumDBCachesFullTiles(t *testing.T) {
	base, up := sumdbRemoteBase(t)
	for range 2 {
		code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/tile/8/0/x001/234", "")
		if code != http.StatusOK || body != "/tile/8/0/x001/234#1" {
			t.Fatalf("tile = %d %q", code, body)
		}
	}
	if n := up.count("/tile/8/0/x001/234"); n != 1 {
		t.Errorf("full tile upstream hits = %d, want 1", n)
	}
	for _, a := range up.auths {
		if a != "" {
			t.Errorf("remote credentials sent to sumdb: %q", a)
		}
	}
}

func TestGoSumDBDoesNotCacheMutable(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	for _, p := range []string{"/latest", "/tile/8/0/x001/235.p/17"} {
		for i := 1; i <= 2; i++ {
			code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org"+p, "")
			if want := fmt.Sprintf("%s#%d", p, i); code != http.StatusOK || body != want {
				t.Fatalf("GET %s = %d %q, want %q", p, code, body, want)
			}
		}
	}
}

func TestGoSumDBLookupPassthrough(t *testing.T) {
	base, _ := sumdbRemoteBase(t)
	code, body := npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/lookup/github.com/google/uuid@v1.6.0", "")
	if code != http.StatusOK || body != "/lookup/github.com/google/uuid@v1.6.0#1" {
		t.Fatalf("lookup = %d %q", code, body)
	}
	code, body = npmDo(t, http.MethodGet, base+"/sumdb/sum.golang.org/lookup/example.com/missing@v1.0.0", "")
	if code != http.StatusNotFound || body != "not found: example.com/missing@v1.0.0\n" {
		t.Fatalf("missing lookup = %d %q, want upstream 404", code, body)
	}
}

func TestGoSumDBVirtual(t *testing.T) {
	h, srvURL, remote, up := sumdbTestServer(t)
	local := npmRepo(t, h, models.PackageGoProxy)
	name := fmt.Sprintf("go-virt-%d", time.Now().UnixNano())
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{
		Name: name, PackageType: models.PackageGoProxy, Members: []string{local, remote},
	}); err != nil {
		t.Fatal(err)
	}
	vbase := srvURL + "/api/v1/virtual/" + name
	if code, _ := npmDo(t, http.MethodGet, vbase+"/sumdb/sum.golang.org/supported", ""); code != http.StatusOK {
		t.Fatalf("virtual supported = %d", code)
	}
	if code, body := npmDo(t, http.MethodGet, vbase+"/sumdb/sum.golang.org/latest", ""); code != http.StatusOK || body != "/latest#1" {
		t.Fatalf("virtual latest = %d %q", code, body)
	}
	if code, _ := npmDo(t, http.MethodGet, vbase+"/sumdb/other.example.com/supported", ""); code != http.StatusNotFound {
		t.Fatalf("virtual other sumdb = %d, want 404", code)
	}
	if up.count("/latest") != 1 {
		t.Errorf("latest upstream hits = %d, want 1", up.count("/latest"))
	}
}

func TestGoSumDBVirtualMemberLookupError(t *testing.T) {
	h, _, remote, up := sumdbTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/sumdb/sum.golang.org/latest", nil)
	rec := httptest.NewRecorder()
	virt := models.Virtual{Name: "v", PackageType: models.PackageGoProxy, Members: []string{remote}}
	if !h.serveVirtualGoSumDB(rec, req, virt, "sumdb/sum.golang.org/latest") {
		t.Fatal("sumdb path not handled")
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("member lookup error = %d, want 502", rec.Code)
	}
	if up.count("/latest") != 0 {
		t.Error("upstream reached despite member lookup error")
	}
}

func TestGoSumDBVirtualNoRemoteMember(t *testing.T) {
	h, srvURL, _, _ := sumdbTestServer(t)
	name := fmt.Sprintf("go-virt-nr-%d", time.Now().UnixNano())
	if err := h.db.CreateVirtual(context.Background(), &models.Virtual{
		Name: name, PackageType: models.PackageGoProxy, Members: []string{npmRepo(t, h, models.PackageGoProxy)},
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := npmDo(t, http.MethodGet, srvURL+"/api/v1/virtual/"+name+"/sumdb/sum.golang.org/latest", ""); code != http.StatusNotFound {
		t.Fatalf("virtual without remote member = %d, want 404", code)
	}
}
