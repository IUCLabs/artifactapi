package database

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
)

func (db *DB) InsertAlpineMetadata(ctx context.Context, meta *provider.AlpineMetadata) error {
	_, err := db.Pool.Exec(ctx, `
		INSERT INTO alpine_metadata (
			repo_name, file_path, content_hash, checksum,
			name, version, arch, download_size, installed_size,
			description, url, license, origin, maintainer,
			build_time, commit_hash, provider_priority,
			depends, provides, install_if, asset_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21)
		ON CONFLICT (repo_name, file_path) DO NOTHING
	`,
		meta.RepoName, meta.FilePath, meta.ContentHash, meta.Checksum,
		meta.Name, meta.Version, meta.Arch, meta.DownloadSize, meta.InstalledSize,
		meta.Description, meta.URL, meta.License, meta.Origin, meta.Maintainer,
		meta.BuildTime, meta.Commit, meta.ProviderPriority,
		strings.Join(meta.Depends, " "), strings.Join(meta.Provides, " "), strings.Join(meta.InstallIf, " "),
		meta.AssetID,
	)
	return err
}

func (db *DB) DeleteAlpineMetadata(ctx context.Context, repoName, filePath string) error {
	_, err := db.Pool.Exec(ctx, `DELETE FROM alpine_metadata WHERE repo_name = $1 AND file_path = $2`, repoName, filePath)
	return err
}

// FindAlpineApk loads the row an <arch>/<name>-<version>.apk download names.
func (db *DB) FindAlpineApk(ctx context.Context, repoName, arch, basename string) (provider.AlpineMetadata, error) {
	names, versions := provider.ApkNameVersions(basename)
	if len(names) == 0 {
		return provider.AlpineMetadata{}, provider.ErrUpstreamNotFound
	}
	row := db.Pool.QueryRow(ctx, `
		SELECT `+alpineCols+`
		FROM alpine_metadata
		WHERE repo_name = $1 AND arch = $2
			AND (name, version) IN (SELECT * FROM unnest($3::text[], $4::text[]))
		ORDER BY name, version, file_path
		LIMIT 1
	`, repoName, arch, names, versions)
	m, err := scanAlpine(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return provider.AlpineMetadata{}, provider.ErrUpstreamNotFound
	}
	return m, err
}

const alpineCols = `repo_name, file_path, content_hash, checksum,
			name, version, arch, download_size, installed_size,
			description, url, license, origin, maintainer,
			build_time, commit_hash, provider_priority,
			depends, provides, install_if, asset_id`

func scanAlpine(row pgx.Row) (provider.AlpineMetadata, error) {
	var m provider.AlpineMetadata
	var depends, provides, installIf string
	if err := row.Scan(
		&m.RepoName, &m.FilePath, &m.ContentHash, &m.Checksum,
		&m.Name, &m.Version, &m.Arch, &m.DownloadSize, &m.InstalledSize,
		&m.Description, &m.URL, &m.License, &m.Origin, &m.Maintainer,
		&m.BuildTime, &m.Commit, &m.ProviderPriority,
		&depends, &provides, &installIf, &m.AssetID,
	); err != nil {
		return m, err
	}
	m.Depends = strings.Fields(depends)
	m.Provides = strings.Fields(provides)
	m.InstallIf = strings.Fields(installIf)
	return m, nil
}

func (db *DB) ListAlpineMetadataEntries(ctx context.Context, repoName string) ([]provider.AlpineMetadata, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT `+alpineCols+`
		FROM alpine_metadata
		WHERE repo_name = $1
		ORDER BY name, version, arch, file_path
	`, repoName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []provider.AlpineMetadata
	for rows.Next() {
		m, err := scanAlpine(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}
