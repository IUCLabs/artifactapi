package keycrypt_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/IUCLabs/artifactapi/internal/keycrypt"
	"github.com/IUCLabs/artifactapi/internal/keycrypt/keycrypttest"
	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

func newHealthWith(t *testing.T, v *keycrypttest.Vault, opts keycrypt.HealthOptions) (*keycrypt.Health, *clock) {
	t.Helper()
	c, err := keycrypt.New(context.Background(), keycrypt.Config{Mode: keycrypt.ModeTransit, Vault: v.Config()})
	if err != nil {
		t.Fatal(err)
	}
	h := keycrypt.NewHealth(c, opts, time.Second)
	if h == nil {
		t.Fatal("NewHealth = nil for transit mode")
	}
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	h.SetClock(clk.now)
	return h, clk
}

func newHealth(t *testing.T, v *keycrypttest.Vault) (*keycrypt.Health, *clock) {
	return newHealthWith(t, v, keycrypt.HealthOptions{TransitProbe: true, Interval: time.Minute})
}

// settingsLoader is a swappable stored-settings source that counts reads.
type settingsLoader struct {
	mu    sync.Mutex
	s     models.Settings
	err   error
	reads atomic.Int32
}

func (l *settingsLoader) load(context.Context) (models.Settings, error) {
	l.reads.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s, l.err
}

func (l *settingsLoader) set(s models.Settings, err error) {
	l.mu.Lock()
	l.s, l.err = s, err
	l.mu.Unlock()
}

func boolp(v bool) *bool { return &v }
func intp(v int) *int    { return &v }

func TestSysHealthStatus(t *testing.T) {
	for code, healthy := range map[int]bool{
		http.StatusOK:                  true,
		http.StatusTooManyRequests:     true,
		472:                            true,
		473:                            true,
		http.StatusServiceUnavailable:  false,
		http.StatusNotImplemented:      false,
		http.StatusInternalServerError: false,
		http.StatusTemporaryRedirect:   false,
		http.StatusNotFound:            false,
		530:                            false,
	} {
		if err := keycrypt.SysHealthStatus(code); (err == nil) != healthy {
			t.Errorf("HTTP %d: err = %v, want healthy=%v", code, err, healthy)
		}
	}
}

func TestHealthOnlyForTransitWrites(t *testing.T) {
	v := keycrypttest.NewVault(t)
	ctx := context.Background()
	key := make([]byte, 32)
	for _, cfg := range []keycrypt.Config{
		{Mode: keycrypt.ModeNone},
		{Mode: keycrypt.ModeStatic, StaticKey: key},
		{Mode: keycrypt.ModeStatic, StaticKey: key, Vault: v.Config()},
	} {
		c, err := keycrypt.New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if h := keycrypt.NewHealth(c, keycrypt.HealthOptions{Interval: time.Minute}, time.Second); h != nil {
			t.Errorf("mode %s: NewHealth = %v, want nil", cfg.Mode, h)
		}
	}
}

func TestHealthDefaultUsesSysHealth(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Minute})
	ctx := context.Background()
	_, base := v.Stats()

	if err := h.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	if n := v.SysHealthCount(); n != 1 {
		t.Fatalf("sys/health calls = %d, want 1", n)
	}
	if _, n := v.Stats(); n != base {
		t.Fatalf("transit calls = %d, want none without the transit probe", n-base)
	}

	for code, healthy := range map[int]bool{429: true, 472: true, 473: true, 503: false, 501: false} {
		v.Set(func(v *keycrypttest.Vault) { v.SysHealthCode = code })
		clk.advance(time.Minute)
		if err := h.Check(ctx); (err == nil) != healthy {
			t.Errorf("HTTP %d: err = %v, want healthy=%v", code, err, healthy)
		}
	}
	if _, n := v.Stats(); n != base {
		t.Fatalf("transit calls = %d, want none without the transit probe", n-base)
	}
}

func TestSysHealthMetered(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Minute})
	ctx := context.Background()
	errs := testutil.ToFloat64(metrics.VaultErrors.WithLabelValues("health"))
	calls := healthSamples(t)

	if err := h.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	if got := testutil.ToFloat64(metrics.VaultErrors.WithLabelValues("health")); got != errs {
		t.Fatalf("health errors = %v, want unchanged %v on a healthy vault", got, errs)
	}
	if got := healthSamples(t); got != calls+1 {
		t.Fatalf("health duration samples = %d, want %d", got, calls+1)
	}

	v.Set(func(v *keycrypttest.Vault) { v.SysHealthCode = http.StatusServiceUnavailable })
	clk.advance(time.Minute)
	if err := h.Check(ctx); err == nil {
		t.Fatal("sealed vault: want error")
	}
	if got := testutil.ToFloat64(metrics.VaultErrors.WithLabelValues("health")); got != errs+1 {
		t.Fatalf("health errors = %v, want %v after a sealed check", got, errs+1)
	}
}

func healthSamples(t *testing.T) uint64 {
	t.Helper()
	m := &dto.Metric{}
	if err := metrics.VaultDuration.WithLabelValues("health").(prometheus.Metric).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestHealthSysHealthUnreachable(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, _ := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Minute})
	v.Close()
	if err := h.Check(context.Background()); err == nil {
		t.Fatal("unreachable vault: want error")
	}
}

func TestHealthTransitProbeOptIn(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, _ := newHealth(t, v)
	_, base := v.Stats()
	if err := h.Check(context.Background()); err != nil {
		t.Fatalf("check: %v", err)
	}
	if _, n := v.Stats(); n != base+1 {
		t.Fatalf("transit calls = %d, want 1", n-base)
	}
	if n := v.SysHealthCount(); n != 0 {
		t.Fatalf("sys/health calls = %d, want the transit probe to replace it", n)
	}
}

func TestHealthCachesProbe(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealth(t, v)
	ctx := context.Background()
	_, base := v.Stats()

	if err := h.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}
	if err := h.Check(ctx); err != nil {
		t.Fatalf("cached check: %v", err)
	}
	if _, n := v.Stats(); n != base+1 {
		t.Fatalf("transit calls = %d, want one probe within the interval", n-base)
	}

	v.Set(func(v *keycrypttest.Vault) { v.FailEncrypt = true })
	if err := h.Check(ctx); err != nil {
		t.Fatalf("cached result should still be ok: %v", err)
	}
	clk.advance(time.Minute)
	if err := h.Check(ctx); err == nil {
		t.Fatal("check after interval with failing encrypt: want error")
	}
	if err := h.Check(ctx); err == nil {
		t.Fatal("failure should be cached for the interval")
	}

	v.Set(func(v *keycrypttest.Vault) { v.FailEncrypt = false })
	clk.advance(time.Minute)
	if err := h.Check(ctx); err != nil {
		t.Fatalf("recovered check: %v", err)
	}
}

func TestHealthIntervalHonoured(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: 10 * time.Second})
	ctx := context.Background()
	if err := h.Check(ctx); err != nil {
		t.Fatal(err)
	}
	v.Set(func(v *keycrypttest.Vault) { v.SysHealthCode = http.StatusServiceUnavailable })
	clk.advance(9 * time.Second)
	if err := h.Check(ctx); err != nil || v.SysHealthCount() != 1 {
		t.Fatalf("within interval: err = %v, calls = %d; want cached ok", err, v.SysHealthCount())
	}
	clk.advance(time.Second)
	if err := h.Check(ctx); err == nil || v.SysHealthCount() != 2 {
		t.Fatalf("at interval: err = %v, calls = %d; want a fresh sealed check", err, v.SysHealthCount())
	}
}

func TestHealthSettingsOverride(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Hour})
	l := &settingsLoader{}
	l.set(models.Settings{VaultHealthTransitProbe: boolp(true), VaultHealthIntervalMs: intp(5000)}, nil)
	h.WithSettings(l.load)
	ctx := context.Background()
	_, base := v.Stats()

	if err := h.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if _, n := v.Stats(); n != base+1 || v.SysHealthCount() != 0 {
		t.Fatalf("transit override: transit = %d, sys/health = %d; want transit only", n-base, v.SysHealthCount())
	}
	clk.advance(5 * time.Second)
	if err := h.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if _, n := v.Stats(); n != base+2 {
		t.Fatalf("interval override: transit calls = %d, want a recheck after 5s", n-base)
	}

	l.set(models.Settings{}, nil)
	clk.advance(time.Second)
	if err := h.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if v.SysHealthCount() != 1 {
		t.Fatalf("cleared override: sys/health calls = %d, want the check kind change to recheck at once", v.SysHealthCount())
	}
	clk.advance(30 * time.Minute)
	if err := h.Check(ctx); err != nil || v.SysHealthCount() != 1 {
		t.Fatalf("env interval of 1h: err = %v, calls = %d; want cached", err, v.SysHealthCount())
	}
}

func TestHealthSettingsReadThrottled(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Minute})
	l := &settingsLoader{}
	h.WithSettings(l.load)
	for range 5 {
		if err := h.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := l.reads.Load(); n != 1 {
		t.Fatalf("settings reads = %d, want 1 within a second", n)
	}
	clk.advance(time.Second)
	_ = h.Check(context.Background())
	if n := l.reads.Load(); n != 2 {
		t.Fatalf("settings reads = %d, want a re-read after a second", n)
	}
}

func TestHealthSettingsFailureKeepsLastGood(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealthWith(t, v, keycrypt.HealthOptions{Interval: time.Minute})
	l := &settingsLoader{}
	l.set(models.Settings{VaultHealthTransitProbe: boolp(true)}, nil)
	h.WithSettings(l.load)
	ctx := context.Background()
	_, base := v.Stats()
	if err := h.Check(ctx); err != nil {
		t.Fatal(err)
	}

	for name, set := range map[string]func(){
		"read error":       func() { l.set(models.Settings{}, errors.New("db down")) },
		"invalid interval": func() { l.set(models.Settings{VaultHealthIntervalMs: intp(10)}, nil) },
	} {
		set()
		clk.advance(time.Minute)
		if err := h.Check(ctx); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if v.SysHealthCount() != 0 {
			t.Fatalf("%s: fell back to sys/health, want the last good transit setting kept", name)
		}
	}
	if _, n := v.Stats(); n != base+3 {
		t.Fatalf("transit calls = %d, want 3", n-base)
	}
}

func TestHealthTimeout(t *testing.T) {
	v := keycrypttest.NewVault(t)
	c, err := keycrypt.New(context.Background(), keycrypt.Config{Mode: keycrypt.ModeTransit, Vault: v.Config()})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	v.Revoke()
	v.Set(func(v *keycrypttest.Vault) { v.BeforeLogin = func() { <-release } })
	h := keycrypt.NewHealth(c, keycrypt.HealthOptions{TransitProbe: true, Interval: time.Minute}, 50*time.Millisecond)
	start := time.Now()
	if err := h.Check(context.Background()); err == nil {
		t.Fatal("hung vault: want error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("check took %v, want bounded by the timeout", d)
	}
}

func TestHealthCoalescesConcurrentProbes(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealth(t, v)
	clk.advance(time.Minute)
	v.Revoke()
	_, base := v.Stats()
	logins := len(v.Logins())

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.Check(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(v.Logins()) - logins; n != 1 {
		t.Errorf("logins = %d, want 1", n)
	}
	if _, n := v.Stats(); n-base > 2 {
		t.Errorf("transit calls = %d, want one probe (plus the rejected try)", n-base)
	}
}

func TestHealthOptionsSettingsRoundTrip(t *testing.T) {
	d := keycrypt.HealthOptions{Interval: time.Minute}
	got := d.Apply(models.Settings{VaultHealthTransitProbe: boolp(true), VaultHealthIntervalMs: intp(2500)})
	if !got.TransitProbe || got.Interval != 2500*time.Millisecond {
		t.Fatalf("apply = %+v", got)
	}
	if got := d.Apply(models.Settings{}); got != d {
		t.Fatalf("apply of nothing = %+v, want defaults", got)
	}
	if s := got.Settings(); *s.VaultHealthTransitProbe != true || *s.VaultHealthIntervalMs != 2500 {
		t.Fatalf("settings = %+v", s)
	}
}
