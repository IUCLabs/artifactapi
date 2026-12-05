package server

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/metrics"
)

type fakeStorage struct {
	rows   []database.RemoteStorageRow
	leader bool
	err    error
	calls  int
}

func (f *fakeStorage) RemoteStorage(context.Context) ([]database.RemoteStorageRow, bool, error) {
	f.calls++
	return f.rows, f.leader, f.err
}

func (f *fakeStorage) Release(context.Context) {}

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
