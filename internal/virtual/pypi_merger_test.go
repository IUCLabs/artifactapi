package virtual_test

import (
	"strings"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/virtual"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestPyPIMerger_BasicMerge(t *testing.T) {
	m := &virtual.PyPIMerger{}

	member1 := virtual.MemberIndex{
		RemoteName: "pypi-a",
		Body: []byte(`<!DOCTYPE html>
<html><body>
  <a href="/simple/requests/">requests</a>
  <a href="/simple/flask/">flask</a>
</body></html>`),
	}

	member2 := virtual.MemberIndex{
		RemoteName: "pypi-b",
		Body: []byte(`<!DOCTYPE html>
<html><body>
  <a href="/simple/django/">django</a>
</body></html>`),
	}

	result, err := m.MergeIndexes([]virtual.MemberIndex{member1, member2}, "https://proxy.example.com")
	if err != nil {
		t.Fatal(err)
	}

	body := string(result)
	if !strings.Contains(body, "requests") {
		t.Error("expected requests")
	}
	if !strings.Contains(body, "flask") {
		t.Error("expected flask")
	}
	if !strings.Contains(body, "django") {
		t.Error("expected django")
	}
	if !strings.Contains(body, `<a href="requests/">requests</a>`) {
		t.Errorf("expected relative project link, got:\n%s", body)
	}
	if strings.Contains(body, "/api/v1/remote/") {
		t.Errorf("project links must resolve through the virtual, got:\n%s", body)
	}
}

func TestPyPIMerger_Dedup(t *testing.T) {
	m := &virtual.PyPIMerger{}

	idx := []byte(`<html><body>
  <a href="/simple/requests/">requests</a>
</body></html>`)

	members := []virtual.MemberIndex{
		{RemoteName: "a", Body: idx},
		{RemoteName: "b", Body: idx},
	}

	result, err := m.MergeIndexes(members, "")
	if err != nil {
		t.Fatal(err)
	}

	count := strings.Count(string(result), "<a ")
	if count != 1 {
		t.Errorf("expected 1 <a> tag for deduplicated requests, got %d\n%s", count, result)
	}
}

func TestPyPIMerger_Sorted(t *testing.T) {
	m := &virtual.PyPIMerger{}

	member := virtual.MemberIndex{
		RemoteName: "pypi",
		Body: []byte(`<html><body>
  <a href="/z/">zebra</a>
  <a href="/a/">alpha</a>
  <a href="/m/">middle</a>
</body></html>`),
	}

	result, err := m.MergeIndexes([]virtual.MemberIndex{member}, "")
	if err != nil {
		t.Fatal(err)
	}

	body := string(result)
	alphaIdx := strings.Index(body, "alpha")
	middleIdx := strings.Index(body, "middle")
	zebraIdx := strings.Index(body, "zebra")

	if alphaIdx > middleIdx || middleIdx > zebraIdx {
		t.Error("expected sorted output")
	}
}

func TestPyPIMerger_FileLinks(t *testing.T) {
	m := &virtual.PyPIMerger{}

	remote := virtual.MemberIndex{
		RemoteName: "pypi",
		RepoType:   models.RepoTypeRemote,
		BaseURL:    "https://files.pythonhosted.org",
		Body: []byte(`<!DOCTYPE html><html><body><h1>Links for requests</h1>
<a href="https://files.pythonhosted.org/packages/f9/9b/requests-2.32.3-py3-none-any.whl#sha256=70761c" data-requires-python="&gt;=3.8" data-dist-info-metadata="sha256=aa11" data-core-metadata="sha256=aa11">requests-2.32.3-py3-none-any.whl</a><br />
<a href="https://files.pythonhosted.org/packages/63/70/requests-2.32.3.tar.gz#sha256=55365" data-requires-python="&gt;=3.8" >requests-2.32.3.tar.gz</a><br />
</body></html>`),
	}
	local := virtual.MemberIndex{
		RemoteName: "pypi-internal",
		RepoType:   models.RepoTypeLocal,
		Path:       "simple/requests/",
		Body: []byte(`<!DOCTYPE html>
<html><body>
<a href="requests/requests-9.0.0-py3-none-any.whl#sha256=beef">requests-9.0.0-py3-none-any.whl</a>
</body></html>`),
	}

	out, err := m.MergeIndexes([]virtual.MemberIndex{remote, local}, "https://aa.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	for _, want := range []string{
		`<a href="https://aa.example.com/api/v1/remote/pypi/packages/f9/9b/requests-2.32.3-py3-none-any.whl#sha256=70761c" data-requires-python="&gt;=3.8" data-dist-info-metadata="sha256=aa11" data-core-metadata="sha256=aa11">requests-2.32.3-py3-none-any.whl</a>`,
		`<a href="https://aa.example.com/api/v1/remote/pypi/packages/63/70/requests-2.32.3.tar.gz#sha256=55365" data-requires-python="&gt;=3.8">requests-2.32.3.tar.gz</a>`,
		`<a href="https://aa.example.com/api/v1/local/pypi-internal/requests/requests-9.0.0-py3-none-any.whl#sha256=beef">requests-9.0.0-py3-none-any.whl</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\nin:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/https://") || strings.Contains(body, "files.pythonhosted.org") {
		t.Errorf("upstream file host leaked into merged index:\n%s", body)
	}

	localRoot := virtual.MemberIndex{
		RemoteName: "pypi-internal",
		RepoType:   models.RepoTypeLocal,
		Path:       "simple/",
		Body:       []byte(`<a href="Requests/">Requests</a>`),
	}
	out, err = m.MergeIndexes([]virtual.MemberIndex{localRoot}, "https://aa.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	if want := `<a href="requests/">Requests</a>`; !strings.Contains(string(out), want) {
		t.Errorf("missing %s in:\n%s", want, out)
	}
}

func TestPyPIMerger_JSONMember(t *testing.T) {
	m := &virtual.PyPIMerger{}

	remote := virtual.MemberIndex{
		RemoteName: "pypi",
		RepoType:   models.RepoTypeRemote,
		Body: []byte(`{"meta":{"api-version":"1.1"},"name":"idna","files":[
{"filename":"idna-3.10-py3-none-any.whl","url":"https://files.pythonhosted.org/packages/76/idna-3.10-py3-none-any.whl","hashes":{"sha256":"9461"},"requires-python":">=3.6","core-metadata":{"sha256":"cc22"},"yanked":false},
{"filename":"idna-3.0.tar.gz","url":"https://files.pythonhosted.org/packages/00/idna-3.0.tar.gz","hashes":{"sha256":"0001"},"yanked":"broken"}]}`),
	}

	out, err := m.MergeIndexes([]virtual.MemberIndex{remote}, "https://aa.example.com")
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	for _, want := range []string{
		`<a href="https://aa.example.com/api/v1/remote/pypi/packages/76/idna-3.10-py3-none-any.whl#sha256=9461" data-requires-python="&gt;=3.6" data-dist-info-metadata="sha256=cc22" data-core-metadata="sha256=cc22">idna-3.10-py3-none-any.whl</a>`,
		`<a href="https://aa.example.com/api/v1/remote/pypi/packages/00/idna-3.0.tar.gz#sha256=0001" data-yanked="broken">idna-3.0.tar.gz</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\nin:\n%s", want, body)
		}
	}

	root := virtual.MemberIndex{
		RemoteName: "pypi",
		RepoType:   models.RepoTypeRemote,
		Body:       []byte(`{"meta":{"api-version":"1.0"},"projects":[{"name":"Foo_Bar"}]}`),
	}
	out, err = m.MergeIndexes([]virtual.MemberIndex{root}, "https://aa.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if want := `<a href="foo-bar/">Foo_Bar</a>`; !strings.Contains(string(out), want) {
		t.Errorf("missing %s in:\n%s", want, out)
	}
}

func TestPyPIMerger_HTMLFileHrefs(t *testing.T) {
	const proxy = "https://aa.example.com"
	remote := func(base, body string) virtual.MemberIndex {
		return virtual.MemberIndex{RemoteName: "up", RepoType: models.RepoTypeRemote, BaseURL: base, Path: "simple/x/", Body: []byte(body)}
	}
	cases := []struct {
		name   string
		member virtual.MemberIndex
		want   string
	}{
		{
			name:   "absolute under member base url",
			member: remote("https://nexus.example.com/repository/pypi/", `<a href="https://nexus.example.com/repository/pypi/packages/x-1.whl#sha256=ab">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl#sha256=ab">x-1.whl</a>`,
		},
		{
			name:   "absolute off host left alone",
			member: remote("https://nexus.example.com/repository/pypi", `<a href="https://elsewhere.example.org/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://elsewhere.example.org/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "absolute same host outside base path left alone",
			member: remote("https://nexus.example.com/repository/pypi", `<a href="https://nexus.example.com/repository/other/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://nexus.example.com/repository/other/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "parent-relative resolves against project page",
			member: remote("https://devpi.example.com", `<a href="../../packages/x-1.whl#sha256=ab">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl#sha256=ab">x-1.whl</a>`,
		},
		{
			name:   "artifactapi servePackageFiles layout",
			member: remote("https://other-aa.example.com/api/v1/local/pypi", `<a href="../../x/x-1.whl#sha256=ab">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/x/x-1.whl#sha256=ab">x-1.whl</a>`,
		},
		{
			name:   "page-relative stays under project page",
			member: remote("https://devpi.example.com", `<a href="x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/simple/x/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "root-relative maps onto member root",
			member: remote("https://devpi.example.com", `<a href="/packages/ab/x-1.whl#sha256=ab">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/ab/x-1.whl#sha256=ab">x-1.whl</a>`,
		},
		{
			name:   "root-relative outside path-prefixed base url left absolute",
			member: remote("https://nexus.example.com/repository/pypi", `<a href="/packages/x-1.whl#sha256=ab">x-1.whl</a>`),
			want:   `<a href="https://nexus.example.com/packages/x-1.whl#sha256=ab">x-1.whl</a>`,
		},
		{
			name:   "parent-relative escaping path-prefixed base url left absolute",
			member: remote("https://nexus.example.com/repository/pypi", `<a href="../../../other/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://nexus.example.com/repository/other/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "parent-relative within path-prefixed base url",
			member: remote("https://nexus.example.com/repository/pypi", `<a href="../../packages/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "data-href ignored",
			member: remote("https://devpi.example.com", `<a data-href="/wrong" href="/packages/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl" data-href="/wrong">x-1.whl</a>`,
		},
		{
			name:   "unparseable href dropped",
			member: remote("https://devpi.example.com", `<a href="%zz">bad.whl</a><a href="/packages/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "single-quoted href",
			member: remote("https://devpi.example.com", `<a href='/packages/x-1.whl'>x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl">x-1.whl</a>`,
		},
		{
			name:   "href not first attribute",
			member: remote("https://devpi.example.com", `<a data-requires-python="&gt;=3.8" href="/packages/x-1.whl">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl" data-requires-python="&gt;=3.8">x-1.whl</a>`,
		},
		{
			name:   "data-yanked and data-gpg-sig kept",
			member: remote("https://devpi.example.com", `<a href="/packages/x-1.whl" data-yanked="bad build" data-gpg-sig="false">x-1.whl</a>`),
			want:   `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl" data-yanked="bad build" data-gpg-sig="false">x-1.whl</a>`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := (&virtual.PyPIMerger{}).MergeIndexes([]virtual.MemberIndex{tc.member}, proxy)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("missing %s\nin:\n%s", tc.want, out)
			}
			if strings.Contains(string(out), "bad.whl") {
				t.Errorf("unparseable link kept:\n%s", out)
			}
		})
	}
}

func TestPyPIMerger_JSONFileAttrs(t *testing.T) {
	const href = `https://aa.example.com/api/v1/remote/pypi/packages/x-1.whl#sha256=ab`
	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"dist-info-metadata hash", `"dist-info-metadata":{"sha256":"dd"}`, ` data-dist-info-metadata="sha256=dd" data-core-metadata="sha256=dd"`},
		{"data-dist-info-metadata true", `"data-dist-info-metadata":true`, ` data-dist-info-metadata="true" data-core-metadata="true"`},
		{"core-metadata null falls back", `"core-metadata":null,"dist-info-metadata":true`, ` data-dist-info-metadata="true" data-core-metadata="true"`},
		{"core-metadata null alone", `"core-metadata":null`, ``},
		{"core-metadata false", `"core-metadata":false`, ``},
		{"requires-python null", `"requires-python":null`, ``},
		{"requires-python empty", `"requires-python":""`, ``},
		{"gpg-sig true", `"gpg-sig":true`, ` data-gpg-sig="true"`},
		{"gpg-sig false", `"gpg-sig":false`, ` data-gpg-sig="false"`},
		{"gpg-sig null", `"gpg-sig":null`, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			member := virtual.MemberIndex{
				RemoteName: "pypi",
				RepoType:   models.RepoTypeRemote,
				Body:       []byte(`{"meta":{"api-version":"1.1"},"files":[{"filename":"x-1.whl","url":"https://files.pythonhosted.org/packages/x-1.whl","hashes":{"sha256":"ab"},` + tc.extra + `}]}`),
			}
			out, err := (&virtual.PyPIMerger{}).MergeIndexes([]virtual.MemberIndex{member}, "https://aa.example.com")
			if err != nil {
				t.Fatal(err)
			}
			if want := `<a href="` + href + `"` + tc.want + `>x-1.whl</a>`; !strings.Contains(string(out), want) {
				t.Errorf("missing %s\nin:\n%s", want, out)
			}
		})
	}
}

func TestPyPIMerger_JSONFileURLs(t *testing.T) {
	cases := []struct {
		name string
		file string
		want string
	}{
		{"relative url", `"url":"../../packages/x-1.whl","hashes":{"sha256":"ab"}`, `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl#sha256=ab">x-1.whl</a>`},
		{"sha512 only", `"url":"/packages/x-1.whl","hashes":{"sha512":"cd"}`, `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl#sha512=cd">x-1.whl</a>`},
		{"sha256 preferred", `"url":"/packages/x-1.whl","hashes":{"md5":"ee","sha256":"ab","sha512":"cd"}`, `<a href="https://aa.example.com/api/v1/remote/up/packages/x-1.whl#sha256=ab">x-1.whl</a>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			member := virtual.MemberIndex{
				RemoteName: "up",
				RepoType:   models.RepoTypeRemote,
				BaseURL:    "https://devpi.example.com",
				Path:       "simple/x/",
				Body:       []byte(`{"meta":{"api-version":"1.1"},"files":[{"filename":"x-1.whl",` + tc.file + `}]}`),
			}
			out, err := (&virtual.PyPIMerger{}).MergeIndexes([]virtual.MemberIndex{member}, "https://aa.example.com")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("missing %s\nin:\n%s", tc.want, out)
			}
		})
	}
}

func TestPyPIMerger_ProjectDedupNormalized(t *testing.T) {
	members := []virtual.MemberIndex{
		{RemoteName: "a", Body: []byte(`<a href="/simple/foo-bar/">foo-bar</a>`)},
		{RemoteName: "b", Body: []byte(`<a href="/simple/Foo_Bar/">Foo_Bar</a>`)},
	}
	out, err := (&virtual.PyPIMerger{}).MergeIndexes(members, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), "<a "); n != 1 {
		t.Errorf("expected 1 project link, got %d:\n%s", n, out)
	}
}
