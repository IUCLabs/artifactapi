package metrics

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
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

// RegisterPool exposes stat on Registry, replacing any pool registered earlier.
func RegisterPool(stat func() *pgxpool.Stat) error {
	c := NewPoolCollector(stat)
	Registry.Unregister(c)
	return Registry.Register(c)
}

// RemoteStorage is one remote's cached object count and size.
type RemoteStorage struct {
	Remote  string
	Objects int64
	Bytes   int64
}

var (
	storedMu      sync.Mutex
	storedRemotes = map[string]bool{}
)

// SetStorage replaces the per-remote storage gauges, dropping remotes that are
// gone. Live series are updated in place so a scrape never sees them missing.
func SetStorage(rows []RemoteStorage) {
	storedMu.Lock()
	defer storedMu.Unlock()
	next := make(map[string]bool, len(rows))
	for _, r := range rows {
		next[r.Remote] = true
		StoredObjects.WithLabelValues(r.Remote).Set(float64(r.Objects))
		StoredBytes.WithLabelValues(r.Remote).Set(float64(r.Bytes))
	}
	for name := range storedRemotes {
		if !next[name] {
			StoredObjects.DeleteLabelValues(name)
			StoredBytes.DeleteLabelValues(name)
		}
	}
	storedRemotes = next
}

// RunRefresh calls refresh after a random delay under jitter, then every
// interval give or take jitter/2, until ctx ends, so scrapes never hit the
// database and replicas started together drift apart.
func RunRefresh(ctx context.Context, interval, jitter time.Duration, refresh func(context.Context) error) {
	run := func() {
		rctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		if err := refresh(rctx); err != nil {
			slog.Warn("metrics refresh failed", "error", err)
		}
	}
	delay := jitterDelay(0, jitter, rand.Int64N)
	for {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		run()
		delay = jitterDelay(interval-jitter/2, jitter, rand.Int64N)
	}
}

const refreshTimeout = 2 * time.Minute

// jitterDelay returns base plus a uniform draw from [0, jitter), never less than zero.
func jitterDelay(base, jitter time.Duration, int64n func(int64) int64) time.Duration {
	d := base
	if jitter > 0 {
		d += time.Duration(int64n(int64(jitter)))
	}
	return max(d, 0)
}

// KnownGitHubApps lists the API-managed app names that currently have series.
func KnownGitHubApps() []string {
	families, _ := Registry.Gather()
	seen := map[string]bool{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() != "credential" && l.GetName() != "app" {
					continue
				}
				if name, ok := strings.CutPrefix(l.GetValue(), "app/"); ok {
					seen[name] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	return out
}

// ForgetGitHubApp drops the series labelled with the API-managed app name.
func ForgetGitHubApp(name string) {
	label := "app/" + name
	GitHubRateLimitRemaining.DeleteLabelValues(label)
	GitHubTokenMints.DeletePartialMatch(prometheus.Labels{"app": label})
}
