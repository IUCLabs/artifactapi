package provider_test

import (
	"testing"

	"github.com/IUCLabs/artifactapi/internal/provider"
	_ "github.com/IUCLabs/artifactapi/internal/provider/docker"
	_ "github.com/IUCLabs/artifactapi/internal/provider/gems"
	_ "github.com/IUCLabs/artifactapi/internal/provider/goproxy"
	_ "github.com/IUCLabs/artifactapi/internal/provider/helm"
	_ "github.com/IUCLabs/artifactapi/internal/provider/npm"
	_ "github.com/IUCLabs/artifactapi/internal/provider/nuget"
	_ "github.com/IUCLabs/artifactapi/internal/provider/pypi"
	_ "github.com/IUCLabs/artifactapi/internal/provider/rpm"
	_ "github.com/IUCLabs/artifactapi/internal/provider/terraform"
	_ "github.com/IUCLabs/artifactapi/internal/provider/vcs"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func TestIsArtifact(t *testing.T) {
	for _, tc := range []struct {
		pt   models.PackageType
		path string
		want bool
	}{
		{models.PackageRPM, "Packages/h/hello-1.0.rpm", true},
		{models.PackageRPM, "repodata/repomd.xml", false},
		{models.PackageRPM, "repodata/abc-primary.xml.gz", false},
		{models.PackageNPM, "left-pad/-/left-pad-1.0.0.tgz", true},
		{models.PackageNPM, "left-pad", false},
		{models.PackageNPM, "left-pad?write=true", false},
		{models.PackageDocker, "app/blobs/sha256:00", true},
		{models.PackageDocker, "app/manifests/sha256:00", false},
		{models.PackageDocker, "app/manifests/latest", false},
		{models.PackageDocker, "app/tags/list", false},
		{models.PackageGoProxy, "example.com/m/@v/v1.0.0.zip", true},
		{models.PackageGoProxy, "example.com/m/@v/v1.0.0.mod", false},
		{models.PackageGoProxy, "example.com/m/@v/list", false},
		{models.PackageGems, "gems/rake-13.0.0.gem", true},
		{models.PackageGems, "quick/Marshal.4.8/rake-13.0.0.gemspec.rz", false},
		{models.PackageVCS, "o/r/archive/refs/heads/main.tar.gz", true},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/13.0.1/newtonsoft.json.13.0.1.nupkg", true},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/13.0.1/newtonsoft.json.13.0.1.snupkg", true},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/13.0.1/newtonsoft.json.nuspec", false},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/13.0.1/readme", false},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/13.0.1/icon", false},
		{models.PackageNuGet, "v3-flatcontainer/newtonsoft.json/index.json", false},
		{models.PackagePyPI, "packages/ab/cd/requests-2.31.0-py3-none-any.whl", true},
		{models.PackagePyPI, "packages/ab/cd/requests-2.31.0.tar.gz", true},
		{models.PackagePyPI, "packages/ab/cd/foo-1.0.zip", true},
		{models.PackagePyPI, "packages/ab/cd/foo-1.0-py2.7.egg", true},
		{models.PackagePyPI, "packages/ab/cd/requests-2.31.0-py3-none-any.whl.metadata", false},
		{models.PackagePyPI, "packages/ab/cd/requests-2.31.0.tar.gz.asc", false},
		{models.PackagePyPI, "packages/ab/cd/requests-2.31.0.tar.gz.sig", false},
		{models.PackagePyPI, "simple/requests/", false},
		{models.PackageTerraform, "hashicorp/aws/5.0.0/terraform-provider-aws_5.0.0_linux_amd64.zip", true},
		{models.PackageTerraform, "hashicorp/aws/5.0.0/terraform-provider-aws_5.0.0_SHA256SUMS", false},
		{models.PackageTerraform, "hashicorp/aws/5.0.0/terraform-provider-aws_5.0.0_SHA256SUMS.sig", false},
		{models.PackageHelm, "charts/nginx-1.2.3.tgz", true},
		{models.PackageHelm, "charts/nginx-1.2.3.tgz.prov", false},
		{models.PackageHelm, "index.yaml", false},
	} {
		p, err := provider.Get(tc.pt)
		if err != nil {
			t.Fatal(err)
		}
		if got := provider.IsArtifact(p, tc.path); got != tc.want {
			t.Errorf("%s %s: IsArtifact = %v, want %v", tc.pt, tc.path, got, tc.want)
		}
	}
	if !provider.IsArtifact(nil, "anything") {
		t.Error("nil provider should count as artifact")
	}
}
