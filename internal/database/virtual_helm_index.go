package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

var errEmptyHelmIndexFingerprint = errors.New("virtual helm index: empty fingerprint")

// helmVirtual matches, as alias v of virtuals, a virtual that serves a shared helm index.
const helmVirtual = `(v.package_type = '` + string(models.PackageHelm) + `')`

// VirtualHelmIndex is a helm virtual's shared index record. Hash is empty
// until the first build publishes; Missing names the members it was built
// without; BuildFailures counts failed builds since the last publish.
type VirtualHelmIndex struct {
	Hash          string
	Fingerprint   string
	Missing       []string
	BuiltAt       time.Time
	BuildFailures int
}

// Published reports whether an index has been built to serve.
func (i *VirtualHelmIndex) Published() bool { return i != nil && i.Hash != "" }

// VirtualHelmIndex returns a helm virtual's index record, or nil when no
// build was ever claimed. Fingerprint is empty once invalidated.
func (db *DB) VirtualHelmIndex(ctx context.Context, virtualName string) (*VirtualHelmIndex, error) {
	var idx VirtualHelmIndex
	var builtAt *time.Time
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(index_hash, ''), COALESCE(fingerprint, ''), missing_members, built_at, build_failures
		  FROM virtual_helm_index
		 WHERE virtual_name = $1
	`, virtualName).Scan(&idx.Hash, &idx.Fingerprint, &idx.Missing, &builtAt, &idx.BuildFailures)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if builtAt != nil {
		idx.BuiltAt = *builtAt
	}
	return &idx, nil
}

// ClaimVirtualHelmIndexBuild claims the per-virtual build lease. It succeeds
// only for a helm virtual whose index was built from another fingerprint (a
// NULL one never matches) or longer than maxAge ago, whose lease is free or
// expired and whose backoff has passed or was set for another fingerprint
// than this one, so a failing upstream never delays a member or chart change.
// The virtual's row is locked
// FOR SHARE so a claim racing UpdateVirtual re-reads package_type.
func (db *DB) ClaimVirtualHelmIndexBuild(ctx context.Context, virtualName, fingerprint, owner string, lease, maxAge time.Duration) (bool, error) {
	row := db.Pool.QueryRow(ctx, `
		INSERT INTO virtual_helm_index AS g (virtual_name, build_lease_owner, build_lease_expires)
		SELECT v.name, $3, now() + make_interval(secs => $4)
		  FROM virtuals v
		 WHERE v.name = $1 AND `+helmVirtual+`
		   FOR SHARE OF v
		ON CONFLICT (virtual_name) DO UPDATE
			SET build_lease_owner   = $3,
			    build_lease_expires = now() + make_interval(secs => $4)
			WHERE (g.build_lease_expires IS NULL OR g.build_lease_expires < now())
			  AND (g.build_retry_at IS NULL OR g.build_retry_at <= now()
			       OR ($2 IS DISTINCT FROM g.fingerprint AND $2 IS DISTINCT FROM g.attempt_fingerprint))
			  AND (g.fingerprint IS DISTINCT FROM $2 OR g.built_at IS NULL
			       OR g.built_at < now() - make_interval(secs => $5))
		RETURNING 1
	`, virtualName, fingerprint, owner, lease.Seconds(), maxAge.Seconds())
	var one int
	if err := row.Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PublishVirtualHelmIndex records hash as the index built from fingerprint
// without the missing members, keeps the index it replaces as the previous
// one, clears any backoff and frees the lease. It returns false when owner no
// longer holds the lease or the virtual is no longer helm.
func (db *DB) PublishVirtualHelmIndex(ctx context.Context, virtualName, owner, fingerprint, hash string, missing []string) (bool, error) {
	if fingerprint == "" {
		return false, errEmptyHelmIndexFingerprint
	}
	tag, err := db.Pool.Exec(ctx, `
		UPDATE virtual_helm_index
		   SET fingerprint = $3,
		       prev_index_hash = CASE WHEN index_hash IS DISTINCT FROM $4 THEN index_hash ELSE prev_index_hash END,
		       index_hash = $4, missing_members = $5,
		       built_at = now(), build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = 0, build_retry_at = NULL, attempt_fingerprint = NULL
		 WHERE virtual_name = $1 AND build_lease_owner = $2
		   AND EXISTS (SELECT 1 FROM virtuals v WHERE v.name = $1 AND `+helmVirtual+`)
	`, virtualName, owner, fingerprint, hash, append([]string{}, missing...))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseVirtualHelmIndexBuild frees a lease whose build of fingerprint
// failed, keeping the published index, and gates the next claim of that
// fingerprint with exponential backoff capped at maxBackoff.
func (db *DB) ReleaseVirtualHelmIndexBuild(ctx context.Context, virtualName, owner, fingerprint string, backoff, maxBackoff time.Duration) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE virtual_helm_index
		   SET build_lease_owner = '', build_lease_expires = NULL,
		       build_failures = build_failures + 1, attempt_fingerprint = $3,
		       build_retry_at = now() + make_interval(secs => LEAST($4 * power(2, LEAST(build_failures, 20)), $5))
		 WHERE virtual_name = $1 AND build_lease_owner = $2
	`, virtualName, owner, fingerprint, backoff.Seconds(), maxBackoff.Seconds())
	return err
}

// HoldVirtualHelmIndexBuild frees a lease whose build of fingerprint was not
// published so the current index keeps serving, and gates the next claim of
// that fingerprint for retry without counting a failure.
func (db *DB) HoldVirtualHelmIndexBuild(ctx context.Context, virtualName, owner, fingerprint string, retry time.Duration) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE virtual_helm_index
		   SET build_lease_owner = '', build_lease_expires = NULL, attempt_fingerprint = $3,
		       build_retry_at = now() + make_interval(secs => $4)
		 WHERE virtual_name = $1 AND build_lease_owner = $2
	`, virtualName, owner, fingerprint, retry.Seconds())
	return err
}

// AbandonVirtualHelmIndexBuild frees a lease cut short by shutdown without
// counting a failure, so another replica can build at once.
func (db *DB) AbandonVirtualHelmIndexBuild(ctx context.Context, virtualName, owner string) error {
	_, err := db.Pool.Exec(ctx, `
		UPDATE virtual_helm_index SET build_lease_owner = '', build_lease_expires = NULL
		 WHERE virtual_name = $1 AND build_lease_owner = $2
	`, virtualName, owner)
	return err
}

// InvalidateVirtualHelmIndex forces the next claim to rebuild while the
// current index keeps serving, but only while hash is still the current one.
func (db *DB) InvalidateVirtualHelmIndex(ctx context.Context, virtualName, hash string) (bool, error) {
	tag, err := db.Pool.Exec(ctx, `
		UPDATE virtual_helm_index SET fingerprint = NULL
		 WHERE virtual_name = $1 AND index_hash = $2
	`, virtualName, hash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// HelmMetadataFingerprint summarises a local helm repo's charts, changing
// whenever one is uploaded, replaced or deleted. It is empty for no charts.
func (db *DB) HelmMetadataFingerprint(ctx context.Context, repoName string) (string, error) {
	var fp string
	err := db.Pool.QueryRow(ctx, `
		SELECT COALESCE(md5(string_agg(file_path || ' ' || content_hash || ' ' || COALESCE(created_at::text, ''), E'\n' ORDER BY file_path)), '')
		  FROM helm_metadata WHERE repo_name = $1
	`, repoName).Scan(&fp)
	return fp, err
}
