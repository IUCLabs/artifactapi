package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/internal/provider"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

var errEmptyRepodataFingerprint = errors.New("virtual rpm repodata: empty fingerprint")

// rpmVirtual matches, as alias v of virtuals, a virtual that serves shared rpm repodata.
const rpmVirtual = `(v.package_type = '` + string(models.PackageRPM) + `')`

// VirtualRPMRepodata returns the merged repodata built for an rpm virtual, or
// nil when none has been built yet. Fingerprint survives invalidation.
func (db *DB) VirtualRPMRepodata(ctx context.Context, virtualName string) (*provider.RPMRepodataIndex, error) {
	var idx provider.RPMRepodataIndex
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(fingerprint, ''), invalidated, repomd_hash, primary_hash, filelists_hash, other_hash,
		       COALESCE(prev_primary_hash, ''), COALESCE(prev_filelists_hash, ''), COALESCE(prev_other_hash, '')
		  FROM virtual_rpm_repodata
		 WHERE virtual_name = $1 AND repomd_hash IS NOT NULL
	`, virtualName).Scan(&idx.Fingerprint, &idx.Invalidated, &idx.Repomd, &idx.Primary, &idx.Filelists, &idx.Other,
		&idx.PrevPrimary, &idx.PrevFilelists, &idx.PrevOther)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &idx, nil
}

// ClaimVirtualRPMRepodataBuild claims the per-virtual build lease. It succeeds
// only for an rpm virtual whose stored set is still the one published names
// ("" for none), whose stored fingerprint differs from fingerprint or was
// invalidated, whose lease is free or expired and whose failure backoff has
// passed. Backoff only gates a retry of the fingerprint that failed;
// a changed one claims at once with its failure count reset. The virtual's row is locked FOR SHARE so a claim racing
// UpdateVirtual waits and re-reads package_type instead of re-inserting the row
// UpdateVirtual just dropped. An empty fingerprint is an error: its set could
// never be published.
func (db *DB) ClaimVirtualRPMRepodataBuild(ctx context.Context, virtualName, fingerprint, published, owner string, lease time.Duration) (bool, error) {
	return claimVirtualRPMRepodataBuild(ctx, db.Pool, virtualName, fingerprint, published, owner, lease)
}

func claimVirtualRPMRepodataBuild(ctx context.Context, q querier, virtualName, fingerprint, published, owner string, lease time.Duration) (bool, error) {
	if fingerprint == "" {
		return false, errEmptyRepodataFingerprint
	}
	row := q.QueryRow(ctx, `
		INSERT INTO virtual_rpm_repodata AS g (virtual_name, build_lease_owner, build_lease_expires, build_fingerprint)
		SELECT v.name, $3, now() + make_interval(secs => $4), $2
		  FROM virtuals v
		 WHERE v.name = $1 AND `+rpmVirtual+`
		   AND ($5 = '' OR EXISTS (SELECT 1 FROM virtual_rpm_repodata WHERE virtual_name = $1))
		   FOR SHARE OF v
		ON CONFLICT (virtual_name) DO UPDATE
			SET build_lease_owner   = $3,
			    build_lease_expires = now() + make_interval(secs => $4),
			    build_fingerprint   = $2,
			    build_failures      = CASE WHEN g.build_fingerprint IS DISTINCT FROM $2 THEN 0 ELSE g.build_failures END,
			    build_retry_at      = CASE WHEN g.build_fingerprint IS DISTINCT FROM $2 THEN NULL ELSE g.build_retry_at END
			WHERE (g.build_lease_expires IS NULL OR g.build_lease_expires < now())
			  AND (g.build_retry_at IS NULL OR g.build_retry_at <= now() OR g.build_fingerprint IS DISTINCT FROM $2)
			  AND (g.invalidated OR g.fingerprint IS DISTINCT FROM $2)
			  AND COALESCE(g.fingerprint, '') = $5
		RETURNING 1
	`, virtualName, fingerprint, owner, lease.Seconds(), published)
	var one int
	if err := row.Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PublishVirtualRPMRepodata records a built set under idx.Fingerprint, moves
// each data file it replaces to the previous set, clears any failure backoff
// and frees the lease. It returns false when owner no longer holds the lease or
// the virtual is no longer rpm. idx's Prev fields are ignored. An empty
// fingerprint is an error: no claim could ever match it.
func (db *DB) PublishVirtualRPMRepodata(ctx context.Context, virtualName, owner string, idx provider.RPMRepodataIndex) (bool, error) {
	if idx.Fingerprint == "" {
		return false, errEmptyRepodataFingerprint
	}
	tag, err := db.Pool.Exec(ctx, `
		UPDATE virtual_rpm_repodata
		   SET fingerprint = $3, invalidated = false,
		       prev_primary_hash   = CASE WHEN primary_hash   IS DISTINCT FROM $5 THEN primary_hash   ELSE prev_primary_hash   END,
		       prev_filelists_hash = CASE WHEN filelists_hash IS DISTINCT FROM $6 THEN filelists_hash ELSE prev_filelists_hash END,
		       prev_other_hash     = CASE WHEN other_hash     IS DISTINCT FROM $7 THEN other_hash     ELSE prev_other_hash     END,
		       repomd_hash = $4, primary_hash = $5, filelists_hash = $6, other_hash = $7,
		       built_at = now(), build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = 0, build_retry_at = NULL
		 WHERE virtual_name = $1 AND build_lease_owner = $2
		   AND EXISTS (SELECT 1 FROM virtuals v WHERE v.name = $1 AND `+rpmVirtual+`)
	`, virtualName, owner, idx.Fingerprint, idx.Repomd, idx.Primary, idx.Filelists, idx.Other)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseVirtualRPMRepodataBuild frees a lease whose build failed, keeping the
// published set, and gates the next claim with exponential backoff capped at
// maxBackoff.
func (db *DB) ReleaseVirtualRPMRepodataBuild(ctx context.Context, virtualName, owner string, backoff, maxBackoff time.Duration) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE virtual_rpm_repodata
		   SET build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = build_failures + 1,
		       build_retry_at = now() + make_interval(secs => LEAST($3 * power(2, LEAST(build_failures, 20)), $4))
		 WHERE virtual_name = $1 AND build_lease_owner = $2
	`, virtualName, owner, backoff.Seconds(), maxBackoff.Seconds())
	return err
}

// AbandonVirtualRPMRepodataBuild frees a lease cut short by shutdown without
// counting a failure, so another replica can build at once.
func (db *DB) AbandonVirtualRPMRepodataBuild(ctx context.Context, virtualName, owner string) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE virtual_rpm_repodata SET build_lease_owner = '', build_lease_expires = NULL
		 WHERE virtual_name = $1 AND build_lease_owner = $2
	`, virtualName, owner)
	return err
}

// InvalidateVirtualRPMRepodata forces the next claim to rebuild while the
// current set keeps serving, but only while hash is one of the current set's
// files. Its fingerprint is kept, so the rebuild still knows which members fed
// it. It reports whether the set was invalidated.
func (db *DB) InvalidateVirtualRPMRepodata(ctx context.Context, virtualName, hash string) (bool, error) {
	tag, err := db.Pool.Exec(ctx, `
		UPDATE virtual_rpm_repodata SET invalidated = true
		 WHERE virtual_name = $1 AND $2 IN (repomd_hash, primary_hash, filelists_hash, other_hash)
	`, virtualName, hash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
