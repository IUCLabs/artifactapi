package models

import (
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

type RepoType string

const (
	RepoTypeRemote RepoType = "remote"
	RepoTypeLocal  RepoType = "local"
)

var validRepoTypes = map[RepoType]bool{
	RepoTypeRemote: true,
	RepoTypeLocal:  true,
}

func (r RepoType) Valid() bool {
	return validRepoTypes[r]
}

func (r RepoType) String() string {
	return string(r)
}

func ParseRepoType(s string) (RepoType, error) {
	rt := RepoType(s)
	if !rt.Valid() {
		return "", fmt.Errorf("unknown repo type: %q", s)
	}
	return rt, nil
}

type Remote struct {
	Name        string      `json:"name"`
	PackageType PackageType `json:"package_type"`
	RepoType    RepoType    `json:"repo_type"`
	BaseURL     string      `json:"base_url"`
	// Mirrorlist holds additional upstream mirror base URLs. The effective
	// upstream pool is [base_url] + mirrorlist, load-balanced round-robin with
	// failover by the proxy engine. Only valid on remote rpm/deb/apk repos.
	Mirrorlist []string `json:"mirrorlist,omitempty"`
	// MirrorStrategy selects how the proxy engine picks the starting upstream
	// from the pool: round_robin (default/empty) rotates, least_conn favors the
	// mirror with the fewest in-flight requests. Failover order is unchanged.
	MirrorStrategy string `json:"mirror_strategy,omitempty"`
	Description    string `json:"description,omitempty"`
	Username       string `json:"-"`
	Password       string `json:"-"`
	// GitHubApp names an API-managed GitHub App that authenticates this
	// remote's GitHub requests, overriding username/password and the server
	// credential.
	GitHubApp string `json:"github_app,omitempty"`
	// VaultCredentialsPath is the Vault logical path (after /v1/) of a secret
	// whose username and password fields authenticate upstream requests.
	VaultCredentialsPath string `json:"vault_credentials_path,omitempty"`
	// GitHubPrivate is the repo visibility the last sync of a github_* remote
	// recorded.
	GitHubPrivate bool `json:"-"`

	ImmutableTTL int  `json:"immutable_ttl"`
	MutableTTL   int  `json:"mutable_ttl"`
	CheckMutable bool `json:"check_mutable"`
	// SyncInterval (seconds) sets how often a github_* remote rescans releases
	// and rebuilds its index; 0 falls back to mutable_ttl.
	SyncInterval int `json:"sync_interval,omitempty"`

	// Upstream HTTP timeouts in seconds. 0 means use the server default.
	UpstreamDialTimeout           int `json:"upstream_dial_timeout,omitempty"`
	UpstreamTLSTimeout            int `json:"upstream_tls_timeout,omitempty"`
	UpstreamResponseHeaderTimeout int `json:"upstream_response_header_timeout,omitempty"`

	Patterns          []string `json:"patterns,omitempty"`
	Blocklist         []string `json:"blocklist,omitempty"`
	MutablePatterns   []string `json:"mutable_patterns,omitempty"`
	ImmutablePatterns []string `json:"immutable_patterns,omitempty"`

	BanTagsEnabled bool     `json:"ban_tags_enabled,omitempty"`
	BanTags        []string `json:"ban_tags,omitempty"`

	QuarantineEnabled bool `json:"quarantine_enabled,omitempty"`
	QuarantineDays    int  `json:"quarantine_days,omitempty"`

	StaleOnError bool `json:"stale_on_error"`
	// ServeStale lets an rpm/deb/alpine virtual merge this member's previous
	// index while it refreshes in the background.
	ServeStale bool `json:"serve_stale"`

	ReleasesRemote string `json:"releases_remote,omitempty"`
	ManagedBy      string `json:"managed_by,omitempty"`

	// CacheRepodata serves a github_rpm remote's repodata from a set built in
	// the background and shared by every replica, rebuilt when its metadata rows change.
	CacheRepodata bool `json:"cache_repodata"`

	// BreakerKey, when set, isolates this remote's circuit breaker and fetch
	// locks from other derived remotes sharing its Name; it is never stored.
	BreakerKey string `json:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BreakerName is the identity the proxy engine keys circuit and fetch-lock
// state on.
func (r Remote) BreakerName() string {
	if r.BreakerKey != "" {
		return r.BreakerKey
	}
	return r.Name
}

// Mirror balancing strategies for MirrorStrategy. An empty value is treated as
// round_robin, so existing remotes keep their current behavior.
const (
	MirrorStrategyRoundRobin = "round_robin"
	MirrorStrategyLeastConn  = "least_conn"
)

// mirrorlistPackageTypes are the package types for which a mirrorlist is
// allowed: OS package repos (rpm, deb, apk/alpine) that fetch many small files
// and benefit most from mirror load-balancing and failover.
var mirrorlistPackageTypes = map[PackageType]bool{
	PackageRPM:    true,
	PackageDeb:    true,
	PackageAlpine: true,
}

// UpstreamPool returns the ordered upstream base URLs for this remote: the
// primary base_url first, followed by any mirrorlist entries. The proxy engine
// load-balances round-robin across the pool and fails over between them.
func (r Remote) UpstreamPool() []string {
	pool := make([]string, 0, 1+len(r.Mirrorlist))
	if r.BaseURL != "" {
		pool = append(pool, r.BaseURL)
	}
	pool = append(pool, r.Mirrorlist...)
	return pool
}

// ValidateMirrorlist enforces that a mirrorlist is only configured on remote
// rpm/deb/apk repositories and that every entry is a parseable http/https URL.
func (r *Remote) ValidateMirrorlist() error {
	if len(r.Mirrorlist) == 0 {
		return nil
	}
	if r.RepoType != RepoTypeRemote {
		return fmt.Errorf("mirrorlist is only allowed on remote repositories")
	}
	if !mirrorlistPackageTypes[r.PackageType] {
		return fmt.Errorf("mirrorlist is only allowed for rpm, deb and alpine package types, not %q", r.PackageType)
	}
	for _, u := range r.Mirrorlist {
		parsed, err := url.ParseRequestURI(u)
		if err != nil {
			return fmt.Errorf("invalid mirrorlist url %q: %w", u, err)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return fmt.Errorf("mirrorlist url %q must be http or https", u)
		}
	}
	return nil
}

// ValidateMirrorStrategy enforces that mirror_strategy is one of the allowed
// values and that a non-default strategy (least_conn) is only set alongside a
// non-empty mirrorlist, where balancing is meaningful. An empty strategy is
// accepted and behaves as round_robin.
func (r *Remote) ValidateMirrorStrategy() error {
	switch r.MirrorStrategy {
	case "", MirrorStrategyRoundRobin, MirrorStrategyLeastConn:
	default:
		return fmt.Errorf("invalid mirror_strategy %q: must be %q or %q", r.MirrorStrategy, MirrorStrategyRoundRobin, MirrorStrategyLeastConn)
	}
	if r.MirrorStrategy == MirrorStrategyLeastConn && len(r.Mirrorlist) == 0 {
		return fmt.Errorf("mirror_strategy %q requires a non-empty mirrorlist", r.MirrorStrategy)
	}
	return nil
}

// SyncPeriod is the background sync cadence: sync_interval, else mutable_ttl,
// else def.
func (r Remote) SyncPeriod(def time.Duration) time.Duration {
	if r.SyncInterval > 0 {
		return time.Duration(r.SyncInterval) * time.Second
	}
	if r.MutableTTL > 0 {
		return time.Duration(r.MutableTTL) * time.Second
	}
	return def
}

// SyncSchedule is the sync_interval and the stable per-remote phase offsetting
// its slots, so remotes sharing an interval spread across it; both zero when
// sync_interval is unset.
func (r Remote) SyncSchedule() (interval, phase time.Duration) {
	if r.SyncInterval <= 0 {
		return 0, 0
	}
	interval = time.Duration(r.SyncInterval) * time.Second
	return interval, syncPhase(r.Name, interval)
}

func syncPhase(name string, period time.Duration) time.Duration {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return time.Duration(h.Sum64() % uint64(period))
}

// MaxSyncInterval caps sync_interval at 30 days (seconds).
const MaxSyncInterval = 30 * 24 * 60 * 60

// ValidateSyncInterval rejects a sync_interval outside 0..MaxSyncInterval, or
// one set on a type without a background syncer.
func (r *Remote) ValidateSyncInterval() error {
	if r.SyncInterval < 0 || r.SyncInterval > MaxSyncInterval {
		return fmt.Errorf("sync_interval must be between 0 and %d, got %d", MaxSyncInterval, r.SyncInterval)
	}
	switch r.PackageType {
	case PackageGitHubRPM, PackageGitHubDeb, PackageGitHubAlpine:
	default:
		if r.SyncInterval > 0 {
			return fmt.Errorf("sync_interval is only valid on github_rpm, github_deb and github_alpine remotes")
		}
	}
	return nil
}

// DefaultQuarantineDays matches the remotes.quarantine_days column default.
const DefaultQuarantineDays = 3

// ValidateQuarantine rejects an enabled quarantine with no window.
func (r *Remote) ValidateQuarantine() error {
	if r.QuarantineEnabled && r.QuarantineDays < 1 {
		return fmt.Errorf("quarantine_days must be at least 1 when quarantine_enabled is set")
	}
	return nil
}

// ValidatePatterns ensures every configured regex compiles. Storing an
// invalid pattern would otherwise be silently dropped at match time, which
// for the blocklist is a fail-open: a mistyped deny rule becomes a no-op.
func (r *Remote) ValidatePatterns() error {
	groups := []struct {
		field    string
		patterns []string
	}{
		{"patterns", r.Patterns},
		{"blocklist", r.Blocklist},
		{"mutable_patterns", r.MutablePatterns},
		{"immutable_patterns", r.ImmutablePatterns},
		{"ban_tags", r.BanTags},
	}
	for _, g := range groups {
		for _, p := range g.patterns {
			if _, err := regexp.Compile(p); err != nil {
				return fmt.Errorf("invalid regex in %s: %q: %w", g.field, p, err)
			}
		}
	}
	return nil
}

// ValidateVaultCredentials checks vault_credentials_path is a secret path on
// a remote repository that does not also use a GitHub App.
func (r *Remote) ValidateVaultCredentials() error {
	p := r.VaultCredentialsPath
	if p == "" {
		return nil
	}
	if r.RepoType != RepoTypeRemote {
		return errors.New("vault_credentials_path is only allowed on remote repositories")
	}
	if r.GitHubApp != "" {
		return errors.New("vault_credentials_path cannot be combined with github_app")
	}
	if !validVaultPath(p) {
		return fmt.Errorf("invalid vault_credentials_path %q: want a KV secret path such as kv/data/artifactapi/dockerhub", p)
	}
	return nil
}

var reservedVaultMounts = []string{"sys", "auth", "identity", "cubbyhole"}

// validVaultPath reports whether p is a relative Vault logical path with
// non-empty segments, no traversal, query or fragment, outside Vault's system
// mounts and not a KV v2 metadata path.
func validVaultPath(p string) bool {
	if p == "" || strings.ContainsAny(p, "?#%\\ ") {
		return false
	}
	segs := strings.Split(p, "/")
	if slices.Contains(reservedVaultMounts, segs[0]) {
		return false
	}
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || (i > 0 && seg == "metadata") {
			return false
		}
	}
	return true
}

type RemoteWithStats struct {
	Remote
	Stats RemoteStats `json:"stats"`
}
