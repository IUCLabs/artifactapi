package database

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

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
