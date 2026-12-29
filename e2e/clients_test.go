//go:build e2e

package e2e

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/IUCLabs/artifactapi/e2e/upstreamstub"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

var (
	imgFedora    = img("library/fedora:44@sha256:15da97ed9aa94dd3d92c3925eb89520f6c80e07ea7ee24cba848d1f8b6912b3e")
	imgAlma      = img("library/almalinux:9.7@sha256:2d57aea965da8fbda97736ec5125c1b683ce271438038ea1906b2391e89b77d2")
	imgDebian    = img("library/debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0")
	imgAlpine    = img("library/alpine:3.23@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2")
	imgPython    = img("library/python:3.13-slim@sha256:7249d5587b78209a006dc4a3b5340678f84ea729239193aa559962cd8c1fce50")
	imgUV        = "ghcr.io/astral-sh/uv:python3.13-trixie-slim@sha256:00e2b362982a5ce19eb3a51453ed76af92ccaaedccc0236fae83b27d994ae0f3"
	imgNode      = img("library/node:24-alpine@sha256:116b800c3754b440ee0aa3ed2f20f5bf3d99a554bfd9adeea09ea8017f6e85f5")
	imgDockerCLI = img("library/docker:29-cli@sha256:4e60c31615e83523afbb59773b25d055c0da9edcd5f80a4c6a6eebad49de1a25")
	imgGo        = img("library/golang:1.26.0-alpine@sha256:d4c4845f5d60c6a974c6000ce58ae079328d03ab7f721a0734277e69905473e5")
	imgHelm      = img("alpine/helm:3.19.0@sha256:aef9b56f64e866207d9591d0abd8f6d767b36aadd12edf68f8a719716d9d29c9")
	imgRust      = img("library/rust:1-slim@sha256:3b199fd6db7d709274df56565b8f4003f9e30d7bfcff9d53148c86053b7855e2")
	imgRuby      = img("library/ruby:3.4-slim@sha256:f038b6952ce49d4d7bcbe2a6c194299f5c70b45fc6d9f9fec4798c4c0f61aed3")
	imgDotnet    = "mcr.microsoft.com/dotnet/sdk:10.0@sha256:8c6edfb26c85153f236d26efebd9ad349aec403583f343f201ee67838b23658d"
	imgOpenVox   = "ghcr.io/openvoxproject/openvoxagent:8.31.0@sha256:f0120b984c86e8de2a6a005d54981332117dbe7ca41d87e44ebef3e7425c17a0"
	imgTerraform = img("hashicorp/terraform:1.14.0@sha256:3abcdb56739bf9c61a0290cfd1a2e41ef9c3799c0e6fa7f3c467f883367d3ecb")
	imgCurl      = img("curlimages/curl:8.17.0@sha256:935d9100e9ba842cdb060de42472c7ca90cfe9a7c96e4dacb55e79e560b3ff40")
)

func TestClients(t *testing.T) {
	cases := []struct {
		name string
		test func(t *testing.T)
	}{
		{"dnf", testDNF},
		{"dnf-virtual", testDNFVirtual},
		{"apt", testAPT},
		{"apk", testAPK},
		{"pip", testPip},
		{"uv", testUV},
		{"pip-virtual", testPipVirtual},
		{"uv-virtual", testUVVirtual},
		{"npm", testNPM},
		{"npm-virtual", testNPMVirtual},
		{"docker", testDocker},
		{"go", testGo},
		{"go-virtual", testGoVirtual},
		{"helm", testHelm},
		{"cargo", testCargo},
		{"gem", testGem},
		{"dotnet", testDotnet},
		{"puppet", testPuppet},
		{"ansible-galaxy", testAnsibleGalaxy},
		{"terraform", testTerraform},
		{"curl-generic", testGeneric},
		{"npm-vcs", testVCS},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.test(t)
		})
	}
}

func testDNF(t *testing.T) {
	r := withRemote(t, "cl-rpm", models.PackageRPM, "https://repo.almalinux.org/almalinux")
	missThenHit(t, clientRun{image: imgAlma, script: `
rm -f /etc/yum.repos.d/*.repo
cat > /etc/yum.repos.d/aa.repo <<EOF
[aa-baseos]
name=aa-baseos
baseurl=$AA/api/v1/remote/cl-rpm/9/BaseOS/\$basearch/os/
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-AlmaLinux-9
EOF
dnf -y --setopt=retries=5 install tree
tree --version
`}, cached{r, re(`/Packages/tree-[^/]+\.rpm$`)})
}

// testDNFVirtual installs from an rpm virtual merging a local member and a
// small upstream repo, one package from each, with stock dnf on Fedora.
func testDNFVirtual(t *testing.T) {
	r := withRemote(t, "cl-vrpm-docker", models.PackageRPM, "https://download.docker.com/linux/fedora/44/x86_64/stable")
	local := withRepo(t, `{"name":"cl-vrpm-local","package_type":"rpm","repo_type":"local"}`, "cl-vrpm-local")
	const pkg = "e2e-testpkg-1.0-1.noarch.rpm"
	body, err := os.ReadFile("../e2e-docker/fixtures/rpmrepo/Packages/" + pkg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPut, apiURL("/api/v2/remotes/"+local+"/files/"+pkg), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload %s: %v", pkg, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s: status %d: %s", pkg, resp.StatusCode, b)
	}
	const virt = "cl-vrpm"
	withVirtualMembers(t, virt, models.PackageRPM, local, r)
	waitVirtualPrimary(t, virt, "e2e-testpkg", "docker-compose-plugin")

	missThenHit(t, clientRun{image: imgFedora, timeout: 4 * time.Minute, env: map[string]string{"VIRT": virt}, script: `
rm -f /etc/yum.repos.d/*.repo
cat > /etc/yum.repos.d/aa.repo <<EOF
[aa-virt]
name=aa-virt
baseurl=$AA/api/v1/virtual/$VIRT/
gpgcheck=0
EOF
# The upstream key is not imported, so verify package digests only.
echo '%_pkgverify_level digest' > /etc/rpm/macros.aa-e2e
dnf -y --setopt=retries=5 install docker-compose-plugin e2e-testpkg
/usr/libexec/docker/cli-plugins/docker-compose version
rpm -q e2e-testpkg
`}, cached{r, re(`^Packages/docker-compose-plugin-[^/]+\.rpm$`)})
}

// waitVirtualPrimary waits for virt's merged primary to list every name, as
// the background builder merges members as they become ready.
func waitVirtualPrimary(t *testing.T, virt string, names ...string) {
	t.Helper()
	href := re(`repodata/[0-9a-f]{64}-primary\.xml\.gz`)
	var last string
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		md, status := getBody(t, apiURL("/api/v1/virtual/"+virt+"/repodata/repomd.xml"))
		if status != http.StatusOK {
			last = fmt.Sprintf("repomd.xml: status %d", status)
			continue
		}
		gz, status := getBody(t, apiURL("/api/v1/virtual/"+virt+"/"+href.FindString(string(md))))
		if status != http.StatusOK {
			last = fmt.Sprintf("primary: status %d", status)
			continue
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			t.Fatalf("primary: %v", err)
		}
		primary, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("primary: %v", err)
		}
		missing := slices.DeleteFunc(slices.Clone(names), func(n string) bool {
			return bytes.Contains(primary, []byte("<name>"+n+"</name>"))
		})
		if len(missing) == 0 {
			return
		}
		last = fmt.Sprintf("primary lacks %v", missing)
	}
	t.Fatalf("virtual %s never merged %v: %s", virt, names, last)
}

func testAPT(t *testing.T) {
	r := withRemote(t, "cl-deb", models.PackageDeb, "https://deb.debian.org/debian")
	missThenHit(t, clientRun{image: imgDebian, script: `
rm -f /etc/apt/sources.list.d/* /etc/apt/sources.list
cat > /etc/apt/sources.list.d/aa.sources <<EOF
Types: deb
URIs: $AA/api/v1/remote/cl-deb
Suites: trixie
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
EOF
apt-get -o Acquire::Retries=5 update
apt-get -o Acquire::Retries=5 install -y --no-install-recommends tree
tree --version
`}, cached{r, re(`^pool/main/t/tree/tree_[^/]+\.deb$`)})
}

func testAPK(t *testing.T) {
	r := withRemote(t, "cl-apk", models.PackageAlpine, "https://dl-cdn.alpinelinux.org/alpine")
	missThenHit(t, clientRun{image: imgAlpine, script: `
echo "$AA/api/v1/remote/cl-apk/v3.23/main" > /etc/apk/repositories
apk add --no-cache tree
tree --version
`}, cached{r, re(`^v3\.23/main/x86_64/tree-[^/]+\.apk$`)})
}

func testPip(t *testing.T) {
	r := withRemote(t, "cl-pypi", models.PackagePyPI, "https://files.pythonhosted.org")
	missThenHit(t, clientRun{image: imgPython, script: `
pip install --no-cache-dir --retries 5 --index-url "$AA/api/v1/remote/cl-pypi/simple/" --trusted-host "${AA_HOST%:*}" six==1.17.0
python -c 'import six; print(six.__version__)'
`}, cached{r, re(`/six-1\.17\.0-py2\.py3-none-any\.whl$`)})
}

func testUV(t *testing.T) {
	r := withRemote(t, "cl-uv", models.PackagePyPI, "https://files.pythonhosted.org")
	missThenHit(t, clientRun{image: imgUV, script: `
uv pip install --system --no-cache --index-url "$AA/api/v1/remote/cl-uv/simple/" --allow-insecure-host "${AA_HOST%:*}" idna==3.10
python -c 'import idna; print(idna.__version__)'
`}, cached{r, re(`/idna-3\.10-py3-none-any\.whl$`)})
}

func testPipVirtual(t *testing.T) {
	r, virt := withPyPIVirtual(t, "cl-vpip")
	missThenHit(t, clientRun{image: imgPython, env: map[string]string{"VIRT": virt}, script: `
pip install --no-cache-dir --retries 5 --index-url "$AA/api/v1/virtual/$VIRT/simple/" --trusted-host "${AA_HOST%:*}" requests==2.32.3 aa-internal-pkg==0.1.0
python -c 'import requests, aa_internal_pkg; print(requests.__version__, aa_internal_pkg.VERSION)'
`}, cached{r, re(`/requests-2\.32\.3-py3-none-any\.whl$`)})
}

func testUVVirtual(t *testing.T) {
	r, virt := withPyPIVirtual(t, "cl-vuv")
	missThenHit(t, clientRun{image: imgUV, env: map[string]string{"VIRT": virt}, script: `
uv pip install --system --no-cache --index-url "$AA/api/v1/virtual/$VIRT/simple/" --allow-insecure-host "${AA_HOST%:*}" requests==2.32.3 aa-internal-pkg==0.1.0
python -c 'import requests, aa_internal_pkg; print(requests.__version__, aa_internal_pkg.VERSION)'
`}, cached{r, re(`/requests-2\.32\.3-py3-none-any\.whl$`)})
}

// withPyPIVirtual creates a pypi virtual over a local member holding only
// aa-internal-pkg and a pypi.org remote, returning the remote and virtual names.
func withPyPIVirtual(t *testing.T, prefix string) (string, string) {
	t.Helper()
	remote := withRemote(t, prefix+"-remote", models.PackagePyPI, "https://files.pythonhosted.org")
	local := prefix + "-local"
	createRemote(t, fmt.Sprintf(`{"name":%q,"package_type":"pypi","repo_type":"local"}`, local))
	t.Cleanup(func() { deleteRemote(t, local) })

	const whl = "aa_internal_pkg-0.1.0-py3-none-any.whl"
	req, err := http.NewRequest(http.MethodPut, apiURL("/api/v2/remotes/"+local+"/files/"+whl), bytes.NewReader(internalWheel(t)))
	if err != nil {
		t.Fatalf("build upload request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload %s: %v", whl, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s: status %d: %s", whl, resp.StatusCode, b)
	}

	virt := prefix + "-virt"
	resp, err = http.Post(apiURL("/api/v2/virtuals"), "application/json",
		strings.NewReader(fmt.Sprintf(`{"name":%q,"package_type":"pypi","members":[%q,%q]}`, virt, local, remote)))
	if err != nil {
		t.Fatalf("create virtual: %v", err)
	}
	b, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create virtual: status %d: %s", resp.StatusCode, b)
	}
	t.Cleanup(func() { deleteRequest(t, apiURL("/api/v2/virtuals/"+virt)) })
	return remote, virt
}

// internalWheel builds a minimal pure-Python wheel for aa-internal-pkg 0.1.0.
func internalWheel(t *testing.T) []byte {
	t.Helper()
	files := [][2]string{
		{"aa_internal_pkg/__init__.py", "VERSION = \"0.1.0\"\n"},
		{"aa_internal_pkg-0.1.0.dist-info/METADATA", "Metadata-Version: 2.1\nName: aa-internal-pkg\nVersion: 0.1.0\n"},
		{"aa_internal_pkg-0.1.0.dist-info/WHEEL", "Wheel-Version: 1.0\nGenerator: e2e\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var record strings.Builder
	for _, f := range files {
		w, err := zw.Create(f[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, f[1])
		sum := sha256.Sum256([]byte(f[1]))
		fmt.Fprintf(&record, "%s,sha256=%s,%d\n", f[0], base64.RawURLEncoding.EncodeToString(sum[:]), len(f[1]))
	}
	record.WriteString("aa_internal_pkg-0.1.0.dist-info/RECORD,,\n")
	w, err := zw.Create("aa_internal_pkg-0.1.0.dist-info/RECORD")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, record.String())
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testNPM(t *testing.T) {
	r := withRemote(t, "cl-npm", models.PackageNPM, "https://registry.npmjs.org")
	missThenHit(t, clientRun{image: imgNode, script: `
mkdir /w && cd /w
npm install --no-audit --no-fund --fetch-retries=5 --registry "$AA/api/v1/remote/cl-npm/" is-number@7.0.0
node -e 'require("is-number")'
`}, cached{r, re(`^is-number/-/is-number-7\.0\.0\.tgz$`)})
}

// testNPMVirtual drives npm, npm ci against a registry.npmjs.org lockfile,
// corepack pnpm and yarn berry through a virtual over a local and a remote.
func testNPMVirtual(t *testing.T) {
	r := withRemote(t, "cl-npmv-remote", models.PackageNPM, "https://registry.npmjs.org")
	local := withRepo(t, `{"name":"cl-npmv-local","package_type":"npm","repo_type":"local"}`, "cl-npmv-local")
	withVirtual(t, `{"name":"cl-npmv","package_type":"npm","members":["cl-npmv-local","cl-npmv-remote"]}`, "cl-npmv")
	missThenHit(t, clientRun{image: imgNode, timeout: 5 * time.Minute, env: map[string]string{"LOCAL": local}, script: `
V="$AA/api/v1/virtual/cl-npmv/"
L="$AA/api/v1/local/$LOCAL/"
export COREPACK_NPM_REGISTRY="${V%/}" COREPACK_ENABLE_DOWNLOAD_PROMPT=0
export YARN_UNSAFE_HTTP_WHITELIST="${AA_HOST%:*}" YARN_NPM_REGISTRY_SERVER="$V" YARN_ENABLE_TELEMETRY=0 YARN_ENABLE_IMMUTABLE_INSTALLS=false

mkdir -p /pub && cd /pub
echo '{"name":"aa-npmv-internal","version":"1.0.0","main":"index.js"}' > package.json
echo 'module.exports = 42' > index.js
npm config set "${L#http:}:_authToken" e2e
npm view aa-npmv-internal@1.0.0 version --registry "$L" | grep -q 1.0.0 || npm publish --registry "$L"

mkdir /npm && cd /npm
npm install --no-audit --no-fund --fetch-retries=5 --registry "$V" is-number@7.0.0 aa-npmv-internal@1.0.0
node -e 'require("is-number"); if (require("aa-npmv-internal") !== 42) process.exit(1)'

mkdir /ci && cd /ci
cat > gen.js <<'JS'
const v = process.env.V;
const pkgs = [["is-number", "7.0.0"], ["@isaacs/string-locale-compare", "1.1.0"], ["aa-npmv-internal", "1.0.0"]];
(async () => {
  const deps = {};
  const lock = {name: "ci", version: "1.0.0", lockfileVersion: 3, requires: true, packages: {"": {name: "ci", version: "1.0.0", dependencies: deps}}};
  for (const [name, ver] of pkgs) {
    const res = await fetch(v + name.replace("/", "%2f") + "/" + ver);
    if (!res.ok) throw new Error(name + "@" + ver + " version document: " + res.status);
    const man = await res.json();
    const base = name.split("/").pop();
    deps[name] = ver;
    lock.packages["node_modules/" + name] = {version: ver, resolved: "https://registry.npmjs.org/" + name + "/-/" + base + "-" + ver + ".tgz", integrity: man.dist.integrity};
  }
  const fs = require("fs");
  fs.writeFileSync("package.json", JSON.stringify({name: "ci", version: "1.0.0", dependencies: deps}));
  fs.writeFileSync("package-lock.json", JSON.stringify(lock));
})().catch(e => { console.error(e); process.exit(1); });
JS
V="$V" node gen.js
npm ci --no-audit --no-fund --fetch-retries=5 --registry "$V"
node -e 'require("is-number"); require("@isaacs/string-locale-compare"); if (require("aa-npmv-internal") !== 42) process.exit(1)'

corepack enable
mkdir /pnpm && cd /pnpm
echo '{"name":"p","version":"1.0.0","packageManager":"pnpm@9.15.0"}' > package.json
pnpm add --registry="$V" is-number@7.0.0 aa-npmv-internal@1.0.0
node -e 'require("is-number"); if (require("aa-npmv-internal") !== 42) process.exit(1)'

mkdir /yarn && cd /yarn
echo '{"name":"y","version":"1.0.0","packageManager":"yarn@4.5.3"}' > package.json
yarn add is-number@7.0.0 aa-npmv-internal@1.0.0
yarn node -e 'require("is-number"); if (require("aa-npmv-internal") !== 42) process.exit(1)'
`}, cached{r, re(`^is-number/-/is-number-7\.0\.0\.tgz$`)},
		cached{r, re(`^@isaacs/string-locale-compare/-/string-locale-compare-1\.1\.0\.tgz$`)},
		cached{r, re(`^pnpm/-/pnpm-9\.15\.0\.tgz$`)},
		cached{r, re(`^@yarnpkg/cli-dist/-/cli-dist-4\.5\.3\.tgz$`)})
}

func testDocker(t *testing.T) {
	r := withRemote(t, "cl-docker", models.PackageDocker, "https://registry-1.docker.io")
	sock := testcontainers.MustExtractDockerSocket(t.Context())
	// The daemon pulls via 127.0.0.1, so it must share the test's network namespace.
	missThenHit(t, clientRun{
		image: imgDockerCLI,
		binds: []string{sock + ":/var/run/docker.sock"},
		env:   map[string]string{"REF": "127.0.0.1:" + serverPort + "/cl-docker/library/busybox:1.36.1-musl"},
		script: `
docker image rm -f "$REF" >/dev/null 2>&1 || true
docker pull "$REF"
docker image rm -f "$REF"
`}, cached{r, re(`/blobs/sha256:[0-9a-f]{64}$`)})
}

func testGo(t *testing.T) {
	r := withRemote(t, "cl-go", models.PackageGoProxy, "https://proxy.golang.org")
	// sum.golang.org is unreachable from the client, so checksums verify only via the proxy's sumdb.
	missThenHit(t, clientRun{image: imgGo, script: `
echo "127.0.0.1 sum.golang.org" >> /etc/hosts
export GOPROXY="$AA/api/v1/remote/cl-go" GOFLAGS=-modcacherw GOMODCACHE=/tmp/modcache
go mod download -x github.com/google/uuid@v1.6.0
`}, cached{r, re(`^github\.com/google/uuid/@v/v1\.6\.0\.zip$`)})
	matching(t, cached{r, re(`^sumdb/sum\.golang\.org/tile/`)})
}

func testGoVirtual(t *testing.T) {
	r := withRemote(t, "cl-go-vm", models.PackageGoProxy, "https://proxy.golang.org")
	withVirtualMembers(t, "cl-go-virt", models.PackageGoProxy, r)
	missThenHit(t, clientRun{image: imgGo, script: `
echo "127.0.0.1 sum.golang.org" >> /etc/hosts
export GOPROXY="$AA/api/v1/virtual/cl-go-virt" GOFLAGS=-modcacherw GOMODCACHE=/tmp/modcache
go mod download -x github.com/google/uuid@v1.6.0
`}, cached{r, re(`^github\.com/google/uuid/@v/v1\.6\.0\.zip$`)})
	matching(t, cached{r, re(`^sumdb/sum\.golang\.org/tile/`)})
}

func testHelm(t *testing.T) {
	r := withRemote(t, "cl-helm", models.PackageHelm, "https://charts.jetstack.io")
	missThenHit(t, clientRun{image: imgHelm, script: `
helm pull cert-manager --repo "$AA/api/v1/remote/cl-helm" --version v1.16.2 -d /tmp
ls /tmp/cert-manager-v1.16.2.tgz
`}, cached{r, re(`^charts/cert-manager-v1\.16\.2\.tgz$`)})
}

func testCargo(t *testing.T) {
	r := withRemote(t, "cl-cargo", models.PackageCargo, "https://index.crates.io")
	missThenHit(t, clientRun{image: imgRust, script: `
export CARGO_HOME=/tmp/cargo CARGO_NET_RETRY=5
mkdir -p $CARGO_HOME /w/src && cd /w
cat > $CARGO_HOME/config.toml <<EOF
[source.crates-io]
replace-with = "aa"
[source.aa]
registry = "sparse+$AA/api/v1/remote/cl-cargo/"
EOF
cat > Cargo.toml <<EOF
[package]
name = "e2e"
version = "0.1.0"
edition = "2021"
[dependencies]
itoa = "=1.0.11"
EOF
echo 'fn main() {}' > src/main.rs
cargo fetch
`}, cached{r, re(`^crates/itoa/itoa-1\.0\.11\.crate$`)})
}

func testGem(t *testing.T) {
	r := withRemote(t, "cl-gems", models.PackageGems, "https://rubygems.org")
	missThenHit(t, clientRun{image: imgRuby, script: `
gem install --clear-sources --source "$AA/api/v1/remote/cl-gems/" --no-document rack -v 3.1.8
ruby -e 'require "rack"; puts Rack.release'
`}, cached{r, re(`^gems/rack-3\.1\.8\.gem$`)})
}

func testDotnet(t *testing.T) {
	r := withRemote(t, "cl-nuget", models.PackageNuGet, "https://api.nuget.org/v3/index.json")
	missThenHit(t, clientRun{
		image:   imgDotnet,
		tls:     true,
		timeout: 4 * time.Minute,
		env:     map[string]string{"DOTNET_CLI_TELEMETRY_OPTOUT": "1", "DOTNET_NOLOGO": "1", "NUGET_PACKAGES": "/tmp/nuget"},
		script: `
update-ca-certificates >/dev/null
mkdir /w && cd /w
cat > nuget.config <<EOF
<?xml version="1.0" encoding="utf-8"?>
<configuration>
  <packageSources>
    <clear />
    <add key="aa" value="$AA_TLS/api/v1/remote/cl-nuget/index.json" />
  </packageSources>
</configuration>
EOF
cat > e2e.csproj <<EOF
<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup><TargetFramework>net10.0</TargetFramework></PropertyGroup>
  <ItemGroup><PackageReference Include="Newtonsoft.Json" Version="13.0.3" /></ItemGroup>
</Project>
EOF
dotnet restore
`}, cached{r, re(`^v3-flatcontainer/newtonsoft\.json/13\.0\.3/newtonsoft\.json\.13\.0\.3\.nupkg$`)})
}

func testPuppet(t *testing.T) {
	r := withRemote(t, "cl-forge", models.PackagePuppet, "https://forgeapi.puppet.com")
	missThenHit(t, clientRun{image: imgOpenVox, script: `
export PATH=/opt/puppetlabs/bin:$PATH
puppet module install puppetlabs-stdlib --version 9.7.0 --ignore-dependencies --target-dir /tmp/modules --module_repository "$AA/api/v1/remote/cl-forge"
ls /tmp/modules/stdlib/metadata.json
`}, cached{r, re(`^v3/files/puppetlabs-stdlib-9\.7\.0\.tar\.gz$`)})
}

func testAnsibleGalaxy(t *testing.T) {
	col, err := upstreamstub.BuildCollection("e2e", "stub", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	r := withRemote(t, "cl-galaxy", models.PackageAnsible, upstreamstub.StartGalaxy(t, col))
	withRemote(t, "cl-galaxy-pypi", models.PackagePyPI, "https://files.pythonhosted.org")
	missThenHit(t, clientRun{image: imgPython, script: `
pip install --no-cache-dir --retries 5 -q --index-url "$AA/api/v1/remote/cl-galaxy-pypi/simple/" --trusted-host "${AA_HOST%:*}" ansible-core==2.19.4
ansible-galaxy collection install e2e.stub:==1.0.0 -p /tmp/collections -s "$AA/api/v1/remote/cl-galaxy/api/"
ls /tmp/collections/ansible_collections/e2e/stub/MANIFEST.json /tmp/collections/ansible_collections/e2e/stub/meta/runtime.yml
`}, cached{r, re(`^api/v3/plugin/ansible/content/published/collections/artifacts/e2e-stub-1\.0\.0\.tar\.gz$`)})
}

func testTerraform(t *testing.T) {
	rel := withRemote(t, "cl-tf-releases", models.PackageGeneric, "https://releases.hashicorp.com")
	withRemote(t, "cl-tf", models.PackageTerraform, "https://registry.terraform.io", `"releases_remote":"cl-tf-releases"`)
	missThenHit(t, clientRun{image: imgTerraform, script: `
mkdir /w && cd /w
cat > /tmp/tf.rc <<EOF
host "registry.terraform.io" {
  services = {
    "providers.v1" = "$AA/api/v1/remote/cl-tf/"
  }
}
EOF
cat > main.tf <<EOF
terraform {
  required_providers {
    null = {
      source  = "hashicorp/null"
      version = "3.2.4"
    }
  }
}
EOF
TF_CLI_CONFIG_FILE=/tmp/tf.rc terraform init -input=false
`}, cached{rel, re(`^terraform-provider-null/3\.2\.4/terraform-provider-null_3\.2\.4_linux_amd64\.zip$`)},
		cached{rel, re(`^terraform-provider-null/3\.2\.4/terraform-provider-null_3\.2\.4_SHA256SUMS$`)})
}

func testGeneric(t *testing.T) {
	r := withRemote(t, "cl-generic", models.PackageGeneric, "https://github.com")
	missThenHit(t, clientRun{image: imgCurl, script: `
curl -fsSL --retry 5 -o /tmp/yq "$AA/api/v1/remote/cl-generic/mikefarah/yq/releases/download/v4.44.3/yq_linux_amd64"
chmod +x /tmp/yq && /tmp/yq --version
`}, cached{r, re(`^mikefarah/yq/releases/download/v4\.44\.3/yq_linux_amd64$`)})
}

func testVCS(t *testing.T) {
	r := withRemote(t, "cl-vcs", models.PackageVCS, "https://github.com")
	missThenHit(t, clientRun{image: imgNode, script: `
mkdir /w && cd /w
npm install --no-audit --no-fund --fetch-retries=5 "$AA/api/v1/remote/cl-vcs/jonschlinkert/is-number/archive/refs/tags/7.0.0.tar.gz"
node -e 'require("is-number")'
`}, cached{r, re(`^jonschlinkert/is-number/archive/refs/tags/7\.0\.0\.tar\.gz$`)})
}
