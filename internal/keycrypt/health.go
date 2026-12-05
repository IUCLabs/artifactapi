package keycrypt

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/IUCLabs/artifactapi/internal/metrics"
	"github.com/IUCLabs/artifactapi/pkg/models"
)

// Health probe defaults: Vault is probed at most once per interval per replica.
const (
	DefaultHealthInterval = 60 * time.Second
	DefaultHealthTimeout  = 5 * time.Second
)

// healthSettingsTTL bounds how stale the settings used by Check can be.
const (
	healthSettingsTTL     = time.Second
	healthSettingsTimeout = 2 * time.Second
)

const healthProbe = "artifactapi-health-probe"

// Ping encrypts a fixed probe, which needs only the transit encrypt policy
// and exercises login and token renewal.
func (t *Transit) Ping(ctx context.Context) error {
	_, err := t.Encrypt(ctx, healthProbe, []byte(healthProbe))
	return err
}

// SysHealth calls the unauthenticated GET /v1/sys/health, which Vault does
// not bill. Active, standby, DR secondary and performance standby are healthy.
func (t *Transit) SysHealth(ctx context.Context) error {
	start := time.Now()
	err := t.sysHealth(ctx)
	metrics.ObserveOp(metrics.VaultDuration, metrics.VaultErrors, "health", start, err)
	return err
}

func (t *Transit) sysHealth(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.cfg.Addr+"/v1/sys/health", nil)
	if err != nil {
		return err
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("vault sys/health: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	return sysHealthStatus(resp.StatusCode)
}

func sysHealthStatus(code int) error {
	switch code {
	case http.StatusOK, http.StatusTooManyRequests, 472, 473:
		return nil
	case http.StatusServiceUnavailable:
		return fmt.Errorf("vault sys/health: sealed (HTTP %d)", code)
	case http.StatusNotImplemented:
		return fmt.Errorf("vault sys/health: not initialized (HTTP %d)", code)
	}
	return fmt.Errorf("vault sys/health: HTTP %d", code)
}

// HealthOptions selects the Vault health check and how often it runs.
type HealthOptions struct {
	// TransitProbe replaces the sys/health check with a transit encrypt,
	// which also proves auth and policy but is a billed operation.
	TransitProbe bool
	Interval     time.Duration
}

// Apply overlays the set Vault health fields of s onto o.
func (o HealthOptions) Apply(s models.Settings) HealthOptions {
	if s.VaultHealthTransitProbe != nil {
		o.TransitProbe = *s.VaultHealthTransitProbe
	}
	if s.VaultHealthIntervalMs != nil {
		o.Interval = time.Duration(*s.VaultHealthIntervalMs) * time.Millisecond
	}
	return o
}

// Settings expresses o with its fields set.
func (o HealthOptions) Settings() models.Settings {
	probe, interval := o.TransitProbe, int(o.Interval.Milliseconds())
	return models.Settings{VaultHealthTransitProbe: &probe, VaultHealthIntervalMs: &interval}
}

// SettingsLoader reads the stored settings overrides.
type SettingsLoader func(context.Context) (models.Settings, error)

// Health caches the outcome of a Vault health check.
type Health struct {
	sysHealth func(context.Context) error
	transit   func(context.Context) error
	defaults  HealthOptions
	timeout   time.Duration
	now       func() time.Time

	probe singleflight.Group

	mu        sync.Mutex
	load      SettingsLoader
	opts      HealthOptions
	loaded    time.Time
	failing   bool
	err       error
	checked   time.Time
	byTransit bool
}

// NewHealth returns a check for c when it writes with Vault transit, else nil.
func NewHealth(c Cipher, defaults HealthOptions, timeout time.Duration) *Health {
	t := writeTransit(c)
	if t == nil {
		return nil
	}
	return &Health{sysHealth: t.SysHealth, transit: t.Ping, defaults: defaults, opts: defaults, timeout: timeout, now: time.Now}
}

// WithSettings overlays load's settings on the defaults, re-read at most
// every healthSettingsTTL; on a failed or invalid read the last good
// options stay in force.
func (h *Health) WithSettings(load SettingsLoader) *Health {
	h.mu.Lock()
	h.load = load
	h.mu.Unlock()
	return h
}

func writeTransit(c Cipher) *Transit {
	switch c := c.(type) {
	case *Transit:
		return c
	case *Keyring:
		t, _ := c.write.(*Transit)
		return t
	}
	return nil
}

func (h *Health) options(ctx context.Context) HealthOptions {
	h.mu.Lock()
	load, opts := h.load, h.opts
	fresh := !h.loaded.IsZero() && h.now().Sub(h.loaded) < healthSettingsTTL
	h.mu.Unlock()
	if load == nil || fresh {
		return opts
	}
	v, _, _ := h.probe.Do("settings", func() (any, error) {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthSettingsTimeout)
		s, err := load(lctx)
		cancel()
		next := h.defaults.Apply(s)
		if err == nil {
			err = next.Settings().Validate()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.loaded = h.now()
		if err != nil {
			if !h.failing {
				slog.Warn("vault health settings not applied, keeping last known", "error", err)
			}
			h.failing = true
			return h.opts, nil
		}
		h.failing = false
		h.opts = next
		return next, nil
	})
	return v.(HealthOptions)
}

// Check returns the last result, checking again once it is older than the
// interval or the check kind changed. Concurrent callers share one check
// bounded by the timeout.
func (h *Health) Check(ctx context.Context) error {
	opts := h.options(ctx)
	h.mu.Lock()
	if !h.checked.IsZero() && h.byTransit == opts.TransitProbe && h.now().Sub(h.checked) < opts.Interval {
		err := h.err
		h.mu.Unlock()
		return err
	}
	h.mu.Unlock()
	key, check := "sys-health", h.sysHealth
	if opts.TransitProbe {
		key, check = "transit", h.transit
	}
	ch := h.probe.DoChan(key, func() (any, error) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.timeout)
		defer cancel()
		err := check(pctx)
		h.mu.Lock()
		h.err, h.checked, h.byTransit = err, h.now(), opts.TransitProbe
		h.mu.Unlock()
		return nil, err
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case r := <-ch:
		return r.Err
	}
}
