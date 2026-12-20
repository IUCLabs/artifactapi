package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
)

// RPMRepodata returns the shared repodata built for a github_rpm remote, or nil
// when none has been built yet. Count and MaxID are -1 once invalidated.
func (db *DB) RPMRepodata(ctx context.Context, remoteName string) (*provider.RPMRepodataIndex, error) {
	var idx provider.RPMRepodataIndex
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(fp_count, -1), COALESCE(fp_max_id, -1), repomd_hash, primary_hash, filelists_hash, other_hash
		  FROM github_rpm_repodata
		 WHERE remote_name = $1 AND repomd_hash IS NOT NULL
	`, remoteName).Scan(&idx.Count, &idx.MaxID, &idx.Repomd, &idx.Primary, &idx.Filelists, &idx.Other)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &idx, nil
}

// ClaimRPMRepodataBuild claims the per-remote build lease. It succeeds only for
// a cache_repodata remote whose stored fingerprint differs from rpm_metadata's
// current one and whose lease is free or expired, so every replica can poll it
// cheaply and at most one builds. A remote is not built until its first scan
// has stored rows, so clients never cache an empty index for a new remote.
func (db *DB) ClaimRPMRepodataBuild(ctx context.Context, remoteName, owner string, lease time.Duration) (bool, error) {
	row := db.Pool.QueryRow(ctx, `
		INSERT INTO github_rpm_repodata AS g (remote_name, build_lease_owner, build_lease_expires)
		SELECT r.name, $2, now() + make_interval(secs => $3)
		  FROM remotes r
		 WHERE r.name = $1 AND r.cache_repodata
		   AND (EXISTS (SELECT 1 FROM rpm_metadata m WHERE m.repo_name = $1)
		        OR EXISTS (SELECT 1 FROM github_rpm_repodata e WHERE e.remote_name = $1))
		ON CONFLICT (remote_name) DO UPDATE
			SET build_lease_owner   = $2,
			    build_lease_expires = now() + make_interval(secs => $3)
			WHERE (g.build_lease_expires IS NULL OR g.build_lease_expires < now())
			  AND (g.repomd_hash IS NOT NULL OR EXISTS (SELECT 1 FROM rpm_metadata m WHERE m.repo_name = $1))
			  AND NOT EXISTS (
			      SELECT 1 FROM (SELECT count(*) AS c, coalesce(max(m.id), 0) AS id FROM rpm_metadata m WHERE m.repo_name = $1) f
			       WHERE f.c = g.fp_count AND f.id = g.fp_max_id)
		RETURNING 1
	`, remoteName, owner, lease.Seconds())
	var one int
	if err := row.Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PublishRPMRepodata records a built set and frees the lease. It returns false
// when owner no longer holds the lease, leaving a newer owner's result alone.
func (db *DB) PublishRPMRepodata(ctx context.Context, remoteName, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	tag, err := db.Pool.Exec(ctx, `
		UPDATE github_rpm_repodata
		   SET fp_count = $3, fp_max_id = $4,
		       repomd_hash = $5, primary_hash = $6, filelists_hash = $7, other_hash = $8,
		       built_at = now(), build_lease_owner = '', build_lease_expires = NULL
		 WHERE remote_name = $1 AND build_lease_owner = $2
	`, remoteName, owner, idx.Count, idx.MaxID, idx.Repomd, idx.Primary, idx.Filelists, idx.Other)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseRPMRepodataBuild frees a lease whose build failed, keeping the
// previously published set.
func (db *DB) ReleaseRPMRepodataBuild(ctx context.Context, remoteName, owner string) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE github_rpm_repodata SET build_lease_owner = '', build_lease_expires = NULL
		 WHERE remote_name = $1 AND build_lease_owner = $2
	`, remoteName, owner)
	return err
}

// InvalidateRPMRepodata forces the next claim to rebuild while the current set
// keeps serving.
func (db *DB) InvalidateRPMRepodata(ctx context.Context, remoteName string) error {
	_, err := db.Pool.Exec(ctx, `UPDATE github_rpm_repodata SET fp_count = NULL, fp_max_id = NULL WHERE remote_name = $1`, remoteName)
	return err
}
