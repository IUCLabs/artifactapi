package server

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
)

type fakeStorage struct {
	rows     []database.RemoteStorageRow
	leader   bool
	err      error
	calls    int
	releases int
}

func (f *fakeStorage) RemoteStorage(context.Context) ([]database.RemoteStorageRow, bool, error) {
	f.calls++
	return f.rows, f.leader, f.err
}

func (f *fakeStorage) Release(context.Context) { f.releases++ }

func TestMetricsRefreshReleasesStorageOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	storage := &fakeStorage{}
	done := make(chan struct{})
	go func() {
		runMetricsRefresh(ctx, storage, func(context.Context) error { return nil })
		close(done)
	}()
	cancel()
	<-done
	if storage.releases != 1 {
		t.Fatalf("Release called %d times on shutdown, want 1", storage.releases)
	}
}

func TestRefreshStorageExportsOnlyOnLeader(t *testing.T) {
	ctx := context.Background()
	leader := &fakeStorage{leader: true, rows: []database.RemoteStorageRow{{Name: "fs-leader", ObjectCount: 3, TotalBytes: 30}}}
	s := &Server{storage: leader}
	if err := s.refreshStorage(ctx); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.StoredBytes.WithLabelValues("fs-leader")); got != 30 {
		t.Fatalf("leader stored_bytes = %v, want 30", got)
	}

	follower := &fakeStorage{rows: leader.rows}
	s.storage = follower
	if err := s.refreshStorage(ctx); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(metrics.StoredObjects) + testutil.CollectAndCount(metrics.StoredBytes); n != 0 {
		t.Errorf("non-leader exports %d storage series, want 0", n)
	}
}

func TestRefreshStorageClearsGaugesOnError(t *testing.T) {
	ctx := context.Background()
	s := &Server{storage: &fakeStorage{leader: true, rows: []database.RemoteStorageRow{{Name: "fs-err", ObjectCount: 1}}}}
	if err := s.refreshStorage(ctx); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("statement timeout")
	s.storage = &fakeStorage{err: boom}
	if err := s.refreshStorage(ctx); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if n := testutil.CollectAndCount(metrics.StoredObjects); n != 0 {
		t.Errorf("failed refresh left %d storage series, want 0", n)
	}
}

func TestRefreshMetricsRefreshesStorageWhenListingFails(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://u:p@127.0.0.1:1/db?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	boom := errors.New("statement timeout")
	storage := &fakeStorage{err: boom}
	s := &Server{db: &database.DB{Pool: pool}, storage: storage}
	err = s.refreshMetrics(context.Background())
	if storage.calls != 1 {
		t.Fatalf("storage refreshed %d times, want 1", storage.calls)
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want it to include %v", err, boom)
	}
}
