package provider

import (
	"context"
	"time"
)

type RPMMetadataReader interface {
	ListRPMMetadataEntries(ctx context.Context, repoName string) ([]RPMMetadata, error)
}

type RPMMetadata struct {
	RepoName      string
	FilePath      string
	ContentHash   string
	Name          string
	Epoch         int
	Version       string
	Release       string
	Arch          string
	Summary       string
	Description   string
	RPMSize       int64
	InstalledSize int64
	License       string
	Vendor        string
	Group         string
	BuildHost     string
	SourceRPM     string
	URL           string
	Packager      string
	Requires      []RPMDep
	Provides      []RPMDep
	Conflicts     []RPMDep
	Obsoletes     []RPMDep
	Files         []RPMFile
	Changelogs    []RPMChangelog
	// AssetID is the GitHub release asset a github_rpm row was derived from.
	AssetID int64
	// CreatedAt is the persisted upload timestamp; used as a stable, replica-independent
	// value for the repodata <time>/<revision> fields so generated indexes are deterministic.
	CreatedAt time.Time
}

type RPMDep struct {
	Name    string `json:"name"`
	Flags   string `json:"flags,omitempty"`
	Epoch   string `json:"epoch,omitempty"`
	Version string `json:"version,omitempty"`
	Release string `json:"release,omitempty"`
}

type RPMFile struct {
	Path string `json:"path"`
	Type string `json:"type,omitempty"`
}

type RPMChangelog struct {
	Author string `json:"author"`
	Date   int64  `json:"date"`
	Text   string `json:"text"`
}

// RPMRepodataIndex names a built repodata set by the content hashes
// (sha256:<hex>) of its files, and the rpm_metadata generation it was built
// from (or, for a virtual, the Fingerprint of its members). The Prev hashes
// are the data files of the set it replaced, kept so a client holding the
// previous repomd can still fetch what it references. Invalidated marks a
// virtual's set due a rebuild while Fingerprint still names what fed it.
type RPMRepodataIndex struct {
	Generation                            int64
	Fingerprint                           string
	Invalidated                           bool
	Repomd, Primary, Filelists, Other     string
	PrevPrimary, PrevFilelists, PrevOther string
}
