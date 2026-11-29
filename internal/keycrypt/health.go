package keycrypt

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Health probe defaults: Vault is probed at most once per interval per replica.
const (
	DefaultHealthInterval = 30 * time.Second
	DefaultHealthTimeout  = 5 * time.Second
)

const healthProbe = "artifactapi-health-probe"

// Ping encrypts a fixed probe, which needs only the transit encrypt policy
// and exercises login and token renewal.
func (t *Transit) Ping(ctx context.Context) error {
	_, err := t.Encrypt(ctx, healthProbe, []byte(healthProbe))
	return err
}

// Health caches the outcome of a Vault transit probe.
type Health struct {
	ping     func(context.Context) error
	interval time.Duration
	timeout  time.Duration
	now      func() time.Time

	probe singleflight.Group

	mu      sync.Mutex
	err     error
	checked time.Time
}

// NewHealth returns a probe for c when it writes with Vault transit, else nil.
func NewHealth(c Cipher, interval, timeout time.Duration) *Health {
	t := writeTransit(c)
	if t == nil {
		return nil
	}
	return &Health{ping: t.Ping, interval: interval, timeout: timeout, now: time.Now}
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

// Check returns the last probe result, probing again once it is older than
// the interval. Concurrent callers share one probe bounded by the timeout.
func (h *Health) Check(ctx context.Context) error {
	h.mu.Lock()
	if !h.checked.IsZero() && h.now().Sub(h.checked) < h.interval {
		err := h.err
		h.mu.Unlock()
		return err
	}
	h.mu.Unlock()
	ch := h.probe.DoChan("probe", func() (any, error) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.timeout)
		defer cancel()
		err := h.ping(pctx)
		h.mu.Lock()
		h.err, h.checked = err, h.now()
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
