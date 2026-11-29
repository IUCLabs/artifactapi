package keycrypt_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/artifactapi/internal/keycrypt"
	"github.com/IUCLabs/artifactapi/internal/keycrypt/keycrypttest"
)

func newHealth(t *testing.T, v *keycrypttest.Vault) (*keycrypt.Health, *clock) {
	t.Helper()
	c, err := keycrypt.New(context.Background(), keycrypt.Config{Mode: keycrypt.ModeTransit, Vault: v.Config()})
	if err != nil {
		t.Fatal(err)
	}
	h := keycrypt.NewHealth(c, time.Minute, time.Second)
	if h == nil {
		t.Fatal("NewHealth = nil for transit mode")
	}
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	h.SetClock(clk.now)
	return h, clk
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
		if h := keycrypt.NewHealth(c, time.Minute, time.Second); h != nil {
			t.Errorf("mode %s: NewHealth = %v, want nil", cfg.Mode, h)
		}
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

func TestHealthDenied(t *testing.T) {
	v := keycrypttest.NewVault(t)
	h, clk := newHealth(t, v)
	v.Set(func(v *keycrypttest.Vault) { v.DenyTransit = true })
	clk.advance(time.Minute)
	if err := h.Check(context.Background()); err == nil {
		t.Fatal("denied transit: want error")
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
	h := keycrypt.NewHealth(c, time.Minute, 50*time.Millisecond)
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
