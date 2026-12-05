package database

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
)

func (db *DB) InsertDebMetadata(ctx context.Context, meta *provider.DebMetadata) error {
	_, err := db.Pool.Exec(ctx, `
		INSERT INTO deb_metadata (
			repo_name, file_path, content_hash,
			name, version, architecture, control,
			size, md5, sha256, asset_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (repo_name, file_path) DO NOTHING
	`,
		meta.RepoName, meta.FilePath, meta.ContentHash,
		meta.Name, meta.Version, meta.Architecture, meta.Control,
		meta.Size, meta.MD5, meta.SHA256, meta.AssetID,
	)
	return err
}

func (db *DB) DeleteDebMetadata(ctx context.Context, repoName, filePath string) error {
	_, err := db.Pool.Exec(ctx, `DELETE FROM deb_metadata WHERE repo_name = $1 AND file_path = $2`, repoName, filePath)
	return err
}

func (db *DB) ListDebMetadataEntries(ctx context.Context, repoName string) ([]provider.DebMetadata, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT repo_name, file_path, content_hash,
			name, version, architecture, control,
			size, md5, sha256, asset_id, created_at
		FROM deb_metadata
		WHERE repo_name = $1
		ORDER BY name, version, architecture, file_path
	`, repoName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []provider.DebMetadata
	for rows.Next() {
		var m provider.DebMetadata
		if err := rows.Scan(
			&m.RepoName, &m.FilePath, &m.ContentHash,
			&m.Name, &m.Version, &m.Architecture, &m.Control,
			&m.Size, &m.MD5, &m.SHA256, &m.AssetID, &m.CreatedAt,
		); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

// DebAsset returns the GitHub release asset recorded for a synced file, or
// provider.ErrUpstreamNotFound when the file has no row.
func (db *DB) DebAsset(ctx context.Context, repoName, filePath string) (provider.GitHubAssetRef, error) {
	return assetRef(ctx, db, "deb_metadata", "size", repoName, filePath)
}

func assetRef(ctx context.Context, db *DB, table, sizeCol, repoName, filePath string) (provider.GitHubAssetRef, error) {
	var a provider.GitHubAssetRef
	err := db.Pool.QueryRow(ctx, `SELECT asset_id, COALESCE(`+sizeCol+`, 0) FROM `+table+` WHERE repo_name = $1 AND file_path = $2`, repoName, filePath).Scan(&a.ID, &a.Size)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.GitHubAssetRef{}, provider.ErrUpstreamNotFound
	}
	return a, err
}
