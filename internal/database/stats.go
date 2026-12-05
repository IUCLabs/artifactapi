package database

import (
	"context"
	"sync"
	"time"

	"github.com/IUCLabs/golib/pg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

const (
	storageLockName         = "artifactapi-storage-metrics"
	storageStatementTimeout = "60s"
	storageUnlockWait       = 5 * time.Second
)

func (db *DB) GetOverviewStats(ctx context.Context) (*models.OverviewStats, error) {
	var stats models.OverviewStats

	err := db.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM remotes`).Scan(&stats.TotalRemotes)
	if err != nil {
		return nil, err
	}

	err = db.Pool.QueryRow(ctx, `SELECT COALESCE(COUNT(*), 0), COALESCE(SUM(b.size_bytes), 0)
		FROM artifacts a JOIN blobs b ON a.content_hash = b.content_hash`).
		Scan(&stats.TotalObjects, &stats.TotalBytes)
	if err != nil {
		return nil, err
	}

	err = db.Pool.QueryRow(ctx, `
		SELECT COALESCE(
			(SELECT COUNT(*) FROM artifacts) - (SELECT COUNT(DISTINCT content_hash) FROM artifacts),
			0
		)`).Scan(&stats.TotalBlobsDeduped)
	if err != nil {
		return nil, err
	}

	err = db.Pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(size_bytes), 0)
		FROM access_log
		WHERE cache_hit = TRUE AND created_at > NOW() - INTERVAL '30 days'
	`).Scan(&stats.BandwidthSaved30d)
	if err != nil {
		return nil, err
	}

	return &stats, nil
}

type RemoteStatRow struct {
	Name        string `json:"name"`
	ObjectCount int64  `json:"object_count"`
	TotalBytes  int64  `json:"total_bytes"`
	Requests30d int64  `json:"requests_30d"`
}

func (db *DB) GetTopRemotes(ctx context.Context, limit int) ([]RemoteStatRow, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT r.name,
			COALESCE(a.cnt, 0) AS object_count,
			COALESCE(a.total_bytes, 0) AS total_bytes,
			COALESCE(l.req_count, 0) AS requests_30d
		FROM remotes r
		LEFT JOIN (
			SELECT remote_name, COUNT(*) AS cnt, SUM(b.size_bytes) AS total_bytes
			FROM artifacts a JOIN blobs b ON a.content_hash = b.content_hash
			GROUP BY remote_name
		) a ON r.name = a.remote_name
		LEFT JOIN (
			SELECT remote_name, COUNT(*) AS req_count
			FROM access_log
			WHERE created_at > NOW() - INTERVAL '30 days'
			GROUP BY remote_name
		) l ON r.name = l.remote_name
		ORDER BY COALESCE(a.total_bytes, 0) DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []RemoteStatRow
	for rows.Next() {
		var r RemoteStatRow
		if err := rows.Scan(&r.Name, &r.ObjectCount, &r.TotalBytes, &r.Requests30d); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

type FileStatRow struct {
	RemoteName  string `json:"remote_name"`
	Path        string `json:"path"`
	AccessCount int64  `json:"access_count"`
	SizeBytes   int64  `json:"size_bytes"`
}

func (db *DB) GetTopFilesByHits(ctx context.Context, limit int) ([]FileStatRow, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT a.remote_name, a.path, a.access_count, b.size_bytes
		FROM artifacts a
		JOIN blobs b ON a.content_hash = b.content_hash
		ORDER BY a.access_count DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []FileStatRow
	for rows.Next() {
		var r FileStatRow
		if err := rows.Scan(&r.RemoteName, &r.Path, &r.AccessCount, &r.SizeBytes); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

type BandwidthStatRow struct {
	RemoteName string `json:"remote_name"`
	Path       string `json:"path"`
	Bandwidth  int64  `json:"bandwidth"`
	Requests   int64  `json:"requests"`
}

func (db *DB) GetTopFilesByBandwidth(ctx context.Context, limit int) ([]BandwidthStatRow, error) {
	rows, err := db.Pool.Query(ctx, `
		SELECT remote_name, path,
			COALESCE(SUM(size_bytes), 0) AS bandwidth,
			COUNT(*) AS requests
		FROM access_log
		WHERE created_at > NOW() - INTERVAL '30 days'
		GROUP BY remote_name, path
		ORDER BY bandwidth DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []BandwidthStatRow
	for rows.Next() {
		var r BandwidthStatRow
		if err := rows.Scan(&r.RemoteName, &r.Path, &r.Bandwidth, &r.Requests); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

type RemoteStorageRow struct {
	Name        string
	ObjectCount int64
	TotalBytes  int64
}

// GetRemoteStorage returns a row for every configured repo with its stored
// object count (cached artifacts of a remote, files of a local repo) and the
// bytes of the distinct blobs they reference, zero when empty; a blob shared
// across repos counts under each.
func (db *DB) GetRemoteStorage(ctx context.Context) ([]RemoteStorageRow, error) {
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	return remoteStorage(ctx, conn)
}

func remoteStorage(ctx context.Context, conn *pgxpool.Conn) ([]RemoteStorageRow, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '`+storageStatementTimeout+`'`); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL max_parallel_workers_per_gather = 0`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT r.name, COALESCE(s.cnt, 0), COALESCE(s.total_bytes, 0)
		FROM remotes r
		LEFT JOIN (
			SELECT name, COUNT(*) AS cnt, SUM(size_bytes) FILTER (WHERE first) AS total_bytes
			FROM (
				SELECT o.name, b.size_bytes,
					ROW_NUMBER() OVER (PARTITION BY o.name, o.content_hash) = 1 AS first
				FROM (
					SELECT remote_name AS name, content_hash FROM artifacts
					UNION ALL
					SELECT repo_name AS name, content_hash FROM local_files
				) o JOIN blobs b ON o.content_hash = b.content_hash
			) t
			GROUP BY name
		) s ON s.name = r.name
		ORDER BY r.name
	`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (RemoteStorageRow, error) {
		var r RemoteStorageRow
		err := row.Scan(&r.Name, &r.ObjectCount, &r.TotalBytes)
		return r, err
	})
}

// StorageLeader runs the storage query on at most one replica: it holds a
// session advisory lock on a dedicated connection until a ping or query fails
// or Release is called. A crashed leader's lock frees when postgres notices
// its session is gone; behind a session-mode pooler a lost node can hold it
// until TCP keepalive gives up.
type StorageLeader struct {
	db   *DB
	mu   sync.Mutex
	conn *pgxpool.Conn
}

func (db *DB) NewStorageLeader() *StorageLeader { return &StorageLeader{db: db} }

// RemoteStorage returns GetRemoteStorage's rows and true when this replica
// holds the lock, or false without querying when another replica does.
func (l *StorageLeader) RemoteStorage(ctx context.Context) ([]RemoteStorageRow, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		if err := l.conn.Ping(ctx); err != nil {
			l.drop(ctx)
		}
	}
	if l.conn == nil {
		conn, err := l.db.Pool.Acquire(ctx)
		if err != nil {
			return nil, false, err
		}
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, pg.LockKey(storageLockName)).Scan(&ok); err != nil {
			conn.Release()
			return nil, false, err
		}
		if !ok {
			conn.Release()
			return nil, false, nil
		}
		l.conn = conn
	}
	rows, err := remoteStorage(ctx, l.conn)
	if err != nil {
		l.release(ctx)
		return nil, false, err
	}
	return rows, true, nil
}

// Release gives up the lock, if held.
func (l *StorageLeader) Release(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.release(ctx)
}

func (l *StorageLeader) release(ctx context.Context) {
	conn := l.conn
	if conn == nil {
		return
	}
	l.conn = nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storageUnlockWait)
	defer cancel()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, pg.LockKey(storageLockName)); err != nil {
		_ = conn.Hijack().Close(ctx)
		return
	}
	conn.Release()
}

// drop closes the held connection without unlocking, ending its session.
func (l *StorageLeader) drop(ctx context.Context) {
	conn := l.conn
	l.conn = nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storageUnlockWait)
	defer cancel()
	_ = conn.Hijack().Close(ctx)
}
