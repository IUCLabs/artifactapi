package metrics

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

type poolCollector struct {
	stat func() *pgxpool.Stat

	acquired, idle, constructing, total, max  *prometheus.Desc
	acquires, acquireSeconds, canceled, empty *prometheus.Desc
}

// NewPoolCollector exposes pgxpool statistics, read at scrape time.
func NewPoolCollector(stat func() *pgxpool.Stat) prometheus.Collector {
	d := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(ns+"_db_pool_"+name, help, nil, nil)
	}
	return &poolCollector{
		stat:           stat,
		acquired:       d("acquired_connections", "Connections currently checked out."),
		idle:           d("idle_connections", "Idle connections in the pool."),
		constructing:   d("constructing_connections", "Connections being established."),
		total:          d("total_connections", "Connections in the pool."),
		max:            d("max_connections", "Maximum pool size."),
		acquires:       d("acquires_total", "Successful connection acquires."),
		acquireSeconds: d("acquire_duration_seconds_total", "Cumulative time spent acquiring connections."),
		canceled:       d("canceled_acquires_total", "Acquires canceled by their context."),
		empty:          d("empty_acquires_total", "Acquires that waited because the pool was empty."),
	}
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.acquired, c.idle, c.constructing, c.total, c.max, c.acquires, c.acquireSeconds, c.canceled, c.empty} {
		ch <- d
	}
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.stat()
	g := prometheus.GaugeValue
	k := prometheus.CounterValue
	ch <- prometheus.MustNewConstMetric(c.acquired, g, float64(s.AcquiredConns()))
	ch <- prometheus.MustNewConstMetric(c.idle, g, float64(s.IdleConns()))
	ch <- prometheus.MustNewConstMetric(c.constructing, g, float64(s.ConstructingConns()))
	ch <- prometheus.MustNewConstMetric(c.total, g, float64(s.TotalConns()))
	ch <- prometheus.MustNewConstMetric(c.max, g, float64(s.MaxConns()))
	ch <- prometheus.MustNewConstMetric(c.acquires, k, float64(s.AcquireCount()))
	ch <- prometheus.MustNewConstMetric(c.acquireSeconds, k, s.AcquireDuration().Seconds())
	ch <- prometheus.MustNewConstMetric(c.canceled, k, float64(s.CanceledAcquireCount()))
	ch <- prometheus.MustNewConstMetric(c.empty, k, float64(s.EmptyAcquireCount()))
}

// RemoteStorage is one remote's cached object count and size.
type RemoteStorage struct {
	Remote  string
	Objects int64
	Bytes   int64
}

// SetStorage replaces the per-remote storage gauges, dropping remotes that are gone.
func SetStorage(rows []RemoteStorage) {
	StoredObjects.Reset()
	StoredBytes.Reset()
	for _, r := range rows {
		StoredObjects.WithLabelValues(r.Remote).Set(float64(r.Objects))
		StoredBytes.WithLabelValues(r.Remote).Set(float64(r.Bytes))
	}
}

// RunStorageRefresh loads per-remote storage totals now and every interval
// until ctx ends, so scrapes never hit the database.
func RunStorageRefresh(ctx context.Context, interval time.Duration, load func(context.Context) ([]RemoteStorage, error)) {
	refresh := func() {
		lctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		rows, err := load(lctx)
		if err != nil {
			slog.Warn("storage metrics refresh failed", "error", err)
			return
		}
		SetStorage(rows)
	}
	refresh()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			refresh()
		}
	}
}
