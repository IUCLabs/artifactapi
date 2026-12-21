package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// localRPMRemote matches a local rpm repo, which always serves shared repodata.
const localRPMRemote = `(r.repo_type = '` + string(models.RepoTypeLocal) + `' AND r.package_type = '` + string(models.PackageRPM) + `')`

// sharedRepodataRemote matches, as alias r of remotes, a repo whose repodata is
// built in the background and shared: every local rpm repo, and a github_rpm
// remote with cache_repodata.
const sharedRepodataRemote = `(r.cache_repodata OR ` + localRPMRemote + `)`

// RPMRepodata returns the shared repodata built for a repo, or nil
// when none has been built yet. Generation is -1 once invalidated.
func (db *DB) RPMRepodata(ctx context.Context, remoteName string) (*provider.RPMRepodataIndex, error) {
	var idx provider.RPMRepodataIndex
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(fp_generation, -1), repomd_hash, primary_hash, filelists_hash, other_hash,
		       COALESCE(prev_primary_hash, ''), COALESCE(prev_filelists_hash, ''), COALESCE(prev_other_hash, '')
		  FROM rpm_repodata
		 WHERE remote_name = $1 AND repomd_hash IS NOT NULL
	`, remoteName).Scan(&idx.Generation, &idx.Repomd, &idx.Primary, &idx.Filelists, &idx.Other,
		&idx.PrevPrimary, &idx.PrevFilelists, &idx.PrevOther)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &idx, nil
}

// ClaimRPMRepodataBuild claims the per-repo build lease. It succeeds only for a
// shared-repodata repo whose stored generation differs from rpm_metadata's
// current one, whose lease is free or expired and whose failure backoff has
// passed, so every replica can poll it cheaply and at most one builds. A
// github_rpm remote is not built until its first scan has stored rows, so
// clients never cache an empty index for a new remote; a local repo with no
// packages is really empty, so it builds and publishes an empty index. The
// repo's row is locked FOR SHARE so a claim racing UpdateRemote waits and
// re-reads cache_repodata instead of re-inserting the row that UpdateRemote
// just dropped.
func (db *DB) ClaimRPMRepodataBuild(ctx context.Context, remoteName, owner string, lease time.Duration) (bool, error) {
	return claimRPMRepodataBuild(ctx, db.Pool, remoteName, owner, lease)
}

func claimRPMRepodataBuild(ctx context.Context, q querier, remoteName, owner string, lease time.Duration) (bool, error) {
	row := q.QueryRow(ctx, `
		INSERT INTO rpm_repodata AS g (remote_name, build_lease_owner, build_lease_expires)
		SELECT r.name, $2, now() + make_interval(secs => $3)
		  FROM remotes r
		 WHERE r.name = $1 AND `+sharedRepodataRemote+`
		   AND (`+localRPMRemote+`
		        OR EXISTS (SELECT 1 FROM rpm_metadata m WHERE m.repo_name = $1)
		        OR EXISTS (SELECT 1 FROM rpm_repodata e WHERE e.remote_name = $1))
		   FOR SHARE OF r
		ON CONFLICT (remote_name) DO UPDATE
			SET build_lease_owner   = $2,
			    build_lease_expires = now() + make_interval(secs => $3)
			WHERE (g.build_lease_expires IS NULL OR g.build_lease_expires < now())
			  AND (g.build_retry_at IS NULL OR g.build_retry_at <= now())
			  AND (g.repomd_hash IS NOT NULL
			       OR EXISTS (SELECT 1 FROM rpm_metadata m WHERE m.repo_name = $1)
			       OR EXISTS (SELECT 1 FROM remotes r WHERE r.name = $1 AND `+localRPMRemote+`))
			  AND NOT EXISTS (
			      SELECT 1 WHERE coalesce((SELECT n.generation FROM rpm_metadata_generation n WHERE n.repo_name = $1), 0) = g.fp_generation)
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

// ListLocalRPMRepos names every local rpm repo, for the background repodata
// builder to sweep.
func (db *DB) ListLocalRPMRepos(ctx context.Context) ([]string, error) {
	rows, err := db.Pool.Query(ctx, `SELECT r.name FROM remotes r WHERE `+localRPMRemote+` ORDER BY r.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// PublishRPMRepodata records a built set, moves each data file it replaces to
// the previous set, clears any failure backoff and frees the lease. It returns
// false when owner no longer holds the lease, leaving a newer owner's result
// alone, or when the repo no longer shares repodata. idx's Prev fields are
// ignored.
func (db *DB) PublishRPMRepodata(ctx context.Context, remoteName, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	tag, err := db.Pool.Exec(ctx, `
		UPDATE rpm_repodata
		   SET fp_generation = $3, fp_count = NULL, fp_max_id = NULL,
		       prev_primary_hash   = CASE WHEN primary_hash   IS DISTINCT FROM $5 THEN primary_hash   ELSE prev_primary_hash   END,
		       prev_filelists_hash = CASE WHEN filelists_hash IS DISTINCT FROM $6 THEN filelists_hash ELSE prev_filelists_hash END,
		       prev_other_hash     = CASE WHEN other_hash     IS DISTINCT FROM $7 THEN other_hash     ELSE prev_other_hash     END,
		       repomd_hash = $4, primary_hash = $5, filelists_hash = $6, other_hash = $7,
		       built_at = now(), build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = 0, build_retry_at = NULL
		 WHERE remote_name = $1 AND build_lease_owner = $2
		   AND EXISTS (SELECT 1 FROM remotes r WHERE r.name = $1 AND `+sharedRepodataRemote+`)
	`, remoteName, owner, idx.Generation, idx.Repomd, idx.Primary, idx.Filelists, idx.Other)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseRPMRepodataBuild frees a lease whose build failed, keeping the
// previously published set, and gates the next claim with exponential backoff
// from the consecutive-failure count, capped at maxBackoff.
func (db *DB) ReleaseRPMRepodataBuild(ctx context.Context, remoteName, owner string, backoff, maxBackoff time.Duration) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE rpm_repodata
		   SET build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = build_failures + 1,
		       build_retry_at = now() + make_interval(secs => LEAST($3 * power(2, LEAST(build_failures, 20)), $4))
		 WHERE remote_name = $1 AND build_lease_owner = $2
	`, remoteName, owner, backoff.Seconds(), maxBackoff.Seconds())
	return err
}

// AbandonRPMRepodataBuild frees a lease whose build was cut short by shutdown,
// without counting a failure, so another replica can build at once.
func (db *DB) AbandonRPMRepodataBuild(ctx context.Context, remoteName, owner string) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE rpm_repodata SET build_lease_owner = '', build_lease_expires = NULL
		 WHERE remote_name = $1 AND build_lease_owner = $2
	`, remoteName, owner)
	return err
}

// InvalidateRPMRepodata forces the next claim to rebuild while the current set
// keeps serving, but only while hash is one of the current set's files: a
// missing blob of a set already replaced needs no rebuild. It reports whether
// the set was invalidated.
func (db *DB) InvalidateRPMRepodata(ctx context.Context, remoteName, hash string) (bool, error) {
	tag, err := db.Pool.Exec(ctx, `
		UPDATE rpm_repodata SET fp_generation = NULL
		 WHERE remote_name = $1 AND $2 IN (repomd_hash, primary_hash, filelists_hash, other_hash)
	`, remoteName, hash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
