package database

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

var _ provider.ReleaseDownloadLister = (*DB)(nil)

// ReleaseDownloadPaths lists up to limit paths remoteName cached whose
// percent-decoded, lowercased start, after any leading slashes, is
// "<lowercased fullName>/releases/download/".
func (db *DB) ReleaseDownloadPaths(ctx context.Context, remoteName, fullName string, limit int) ([]string, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT path FROM artifacts WHERE remote_name = $1 AND path ~* $2 LIMIT $3
	`, remoteName, releaseDownloadPattern(fullName), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// releaseDownloadPattern is a case-insensitive regex anchored on any leading
// slashes then "<fullName>/releases/download/", each byte possibly percent-encoded.
func releaseDownloadPattern(fullName string) string {
	var b strings.Builder
	b.WriteString(`^(?:/|%2f)*`)
	for _, c := range []byte(strings.ToLower(fullName) + "/releases/download/") {
		lit := string(c)
		if c < 'a' || c > 'z' {
			if c < '0' || c > '9' {
				lit = `\` + lit
			}
			fmt.Fprintf(&b, "(?:%s|%%%02x)", lit, c)
			continue
		}
		fmt.Fprintf(&b, "(?:%s|%%%02x|%%%02x)", lit, c-'a'+'A', c)
	}
	return b.String()
}

func githubTables(pt models.PackageType) (syncState, metadata string, err error) {
	switch pt {
	case models.PackageGitHubRPM:
		return "github_rpm_sync_state", "rpm_metadata", nil
	case models.PackageGitHubDeb:
		return "github_deb_sync_state", "deb_metadata", nil
	case models.PackageGitHubAlpine:
		return "github_alpine_sync_state", "alpine_metadata", nil
	}
	return "", "", fmt.Errorf("no github sync state for package type %q", pt)
}

// GitHubRepoState returns the repo visibility and repo API ETag the last sync
// of a github_* remote recorded, false and "" before its first sync.
func (db *DB) GitHubRepoState(ctx context.Context, pt models.PackageType, remoteName string) (bool, string, error) {
	table, _, err := githubTables(pt)
	if err != nil {
		return false, "", err
	}
	var private bool
	var etag string
	err = db.Pool.QueryRow(ctx, `SELECT private, repo_etag FROM `+table+` WHERE remote_name = $1`, remoteName).Scan(&private, &etag)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	return private, etag, err
}

// SetGitHubRepoState records a github_* remote's repo visibility and repo API ETag.
func (db *DB) SetGitHubRepoState(ctx context.Context, pt models.PackageType, remoteName string, private bool, etag string) error {
	table, _, err := githubTables(pt)
	if err != nil {
		return err
	}
	_, err = db.Pool.Exec(ctx, `
		INSERT INTO `+table+` (remote_name, private, repo_etag)
		SELECT name, $2, $3 FROM remotes WHERE name = $1
		ON CONFLICT (remote_name) DO UPDATE SET private = EXCLUDED.private, repo_etag = EXCLUDED.repo_etag
	`, remoteName, private, etag)
	return err
}

var _ provider.ReleasesEvictMarker = (*DB)(nil)

// ReleasesEvictPending reports whether a github_* remote's releases_remote
// eviction is still owed, false before its first sync.
func (db *DB) ReleasesEvictPending(ctx context.Context, pt models.PackageType, remoteName string) (bool, error) {
	table, _, err := githubTables(pt)
	if err != nil {
		return false, err
	}
	var pending bool
	err = db.Pool.QueryRow(ctx, `SELECT releases_evict_pending FROM `+table+` WHERE remote_name = $1`, remoteName).Scan(&pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return pending, err
}

// SetReleasesEvictPending records whether a github_* remote's releases_remote
// eviction is still owed.
func (db *DB) SetReleasesEvictPending(ctx context.Context, pt models.PackageType, remoteName string, pending bool) error {
	table, _, err := githubTables(pt)
	if err != nil {
		return err
	}
	_, err = db.Pool.Exec(ctx, `
		INSERT INTO `+table+` (remote_name, releases_evict_pending)
		SELECT name, $2 FROM remotes WHERE name = $1
		ON CONFLICT (remote_name) DO UPDATE SET releases_evict_pending = EXCLUDED.releases_evict_pending
	`, remoteName, pending)
	return err
}

// HasMissingGitHubAssetIDs reports whether any synced row of a remote lacks a
// release asset id.
func (db *DB) HasMissingGitHubAssetIDs(ctx context.Context, pt models.PackageType, repoName string) (bool, error) {
	_, table, err := githubTables(pt)
	if err != nil {
		return false, err
	}
	var missing bool
	err = db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE repo_name = $1 AND asset_id = 0)`, repoName).Scan(&missing)
	return missing, err
}

// SetGitHubAssetID updates the release asset id of a synced row in place.
func (db *DB) SetGitHubAssetID(ctx context.Context, pt models.PackageType, repoName, filePath string, id int64) error {
	_, table, err := githubTables(pt)
	if err != nil {
		return err
	}
	_, err = db.Pool.Exec(ctx, `UPDATE `+table+` SET asset_id = $3 WHERE repo_name = $1 AND file_path = $2`, repoName, filePath, id)
	return err
}

// clearGitHubETags drops a remote's stored releases and repo ETags so its next
// sync reads the full listing.
func clearGitHubETags(ctx context.Context, tx pgx.Tx, remoteName string) error {
	for _, pt := range []models.PackageType{models.PackageGitHubRPM, models.PackageGitHubDeb, models.PackageGitHubAlpine} {
		table, _, _ := githubTables(pt)
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET etag = '', repo_etag = '' WHERE remote_name = $1`, remoteName); err != nil {
			return err
		}
	}
	return nil
}
