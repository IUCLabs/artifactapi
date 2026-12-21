package database

import (
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"time"

	"github.com/IUCLabs/artifactapi/internal/provider"
)

func (db *DB) InsertRPMMetadata(ctx context.Context, meta *provider.RPMMetadata) error {
	requiresJSON, _ := json.Marshal(meta.Requires)
	providesJSON, _ := json.Marshal(meta.Provides)
	conflictsJSON, _ := json.Marshal(meta.Conflicts)
	obsoletesJSON, _ := json.Marshal(meta.Obsoletes)
	filesJSON, _ := json.Marshal(meta.Files)
	changelogsJSON, _ := json.Marshal(meta.Changelogs)

	_, err := db.Pool.Exec(ctx, `
		INSERT INTO rpm_metadata (
			repo_name, file_path, content_hash,
			name, epoch, version, release, arch,
			summary, description, rpm_size, installed_size,
			license, vendor, build_group, build_host, source_rpm, url, packager,
			requires, provides, conflicts, obsoletes, files, changelogs, asset_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26)
		ON CONFLICT (repo_name, file_path) DO NOTHING
	`,
		meta.RepoName, meta.FilePath, meta.ContentHash,
		meta.Name, meta.Epoch, meta.Version, meta.Release, meta.Arch,
		meta.Summary, meta.Description, meta.RPMSize, meta.InstalledSize,
		meta.License, meta.Vendor, meta.Group, meta.BuildHost, meta.SourceRPM, meta.URL, meta.Packager,
		requiresJSON, providesJSON, conflictsJSON, obsoletesJSON, filesJSON, changelogsJSON, meta.AssetID,
	)
	return err
}

func (db *DB) DeleteRPMMetadata(ctx context.Context, repoName, filePath string) error {
	_, err := db.Pool.Exec(ctx, `DELETE FROM rpm_metadata WHERE repo_name = $1 AND file_path = $2`, repoName, filePath)
	return err
}

// RPMMetadataFingerprint returns a repo's row count and its generation, which
// migration 0021's trigger bumps in the same transaction as every row inserted
// or deleted. Both come from one snapshot, so rows read afterwards are at least
// as new as the generation (issue #58).
func (db *DB) RPMMetadataFingerprint(ctx context.Context, repoName string) (count, generation int64, err error) {
	err = db.Pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM rpm_metadata WHERE repo_name = $1),
		       coalesce((SELECT generation FROM rpm_metadata_generation WHERE repo_name = $1), 0)
	`, repoName).Scan(&count, &generation)
	return count, generation, err
}

// RPMAsset returns the GitHub release asset recorded for a synced file, or
// provider.ErrUpstreamNotFound when the file has no row.
func (db *DB) RPMAsset(ctx context.Context, repoName, filePath string) (provider.GitHubAssetRef, error) {
	return assetRef(ctx, db, "rpm_metadata", "rpm_size", repoName, filePath)
}

type RPMMetadataRow struct {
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
	Requires      json.RawMessage
	Provides      json.RawMessage
	Conflicts     json.RawMessage
	Obsoletes     json.RawMessage
	Files         json.RawMessage
	Changelogs    json.RawMessage
	AssetID       int64
	CreatedAt     time.Time
}

func (db *DB) ListRPMMetadataEntries(ctx context.Context, repoName string) ([]provider.RPMMetadata, error) {
	rows, err := db.ListRPMMetadata(ctx, repoName)
	if err != nil {
		return nil, err
	}
	return rpmEntriesFromRows(rows), nil
}

// rpmEntriesFromRows keeps every row (callers diff/prune on the full set); an
// undecodable JSONB field is left empty rather than failing the repo.
func rpmEntriesFromRows(rows []RPMMetadataRow) []provider.RPMMetadata {
	result := make([]provider.RPMMetadata, 0, len(rows))
	for _, r := range rows {
		meta := provider.RPMMetadata{
			RepoName:      r.RepoName,
			FilePath:      r.FilePath,
			ContentHash:   r.ContentHash,
			Name:          r.Name,
			Epoch:         r.Epoch,
			Version:       r.Version,
			Release:       r.Release,
			Arch:          r.Arch,
			Summary:       r.Summary,
			Description:   r.Description,
			RPMSize:       r.RPMSize,
			InstalledSize: r.InstalledSize,
			License:       r.License,
			Vendor:        r.Vendor,
			Group:         r.Group,
			BuildHost:     r.BuildHost,
			SourceRPM:     r.SourceRPM,
			URL:           r.URL,
			Packager:      r.Packager,
			AssetID:       r.AssetID,
			CreatedAt:     r.CreatedAt,
		}
		for _, f := range []struct {
			name string
			raw  json.RawMessage
			dst  any
		}{
			{"requires", r.Requires, &meta.Requires},
			{"provides", r.Provides, &meta.Provides},
			{"conflicts", r.Conflicts, &meta.Conflicts},
			{"obsoletes", r.Obsoletes, &meta.Obsoletes},
			{"files", r.Files, &meta.Files},
			{"changelogs", r.Changelogs, &meta.Changelogs},
		} {
			if len(f.raw) == 0 {
				continue
			}
			if err := json.Unmarshal(f.raw, f.dst); err != nil {
				slog.Warn("leaving undecodable rpm metadata field empty", "repo", r.RepoName, "file", r.FilePath, "package", r.Name, "field", f.name, "error", err)
				reflect.ValueOf(f.dst).Elem().SetZero()
			}
		}
		result = append(result, meta)
	}
	return result
}

func (db *DB) ListRPMMetadata(ctx context.Context, repoName string) ([]RPMMetadataRow, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT repo_name, file_path, content_hash,
			name, epoch, version, release, arch,
			summary, description, rpm_size, installed_size,
			license, vendor, build_group, build_host, source_rpm, url, packager,
			requires, provides, conflicts, obsoletes, files, changelogs,
			asset_id, created_at
		FROM rpm_metadata
		WHERE repo_name = $1
		ORDER BY name, epoch, version, release, arch, file_path
	`, repoName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []RPMMetadataRow
	for rows.Next() {
		var r RPMMetadataRow
		if err := rows.Scan(
			&r.RepoName, &r.FilePath, &r.ContentHash,
			&r.Name, &r.Epoch, &r.Version, &r.Release, &r.Arch,
			&r.Summary, &r.Description, &r.RPMSize, &r.InstalledSize,
			&r.License, &r.Vendor, &r.Group, &r.BuildHost, &r.SourceRPM, &r.URL, &r.Packager,
			&r.Requires, &r.Provides, &r.Conflicts, &r.Obsoletes, &r.Files, &r.Changelogs,
			&r.AssetID, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
