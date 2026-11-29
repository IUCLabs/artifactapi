package v2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/IUCLabs/artifactapi/internal/cache"
	"github.com/IUCLabs/artifactapi/internal/database"
	"github.com/IUCLabs/artifactapi/internal/keycrypt"
	"github.com/IUCLabs/artifactapi/internal/keycrypt/keycrypttest"
	"github.com/IUCLabs/artifactapi/internal/testsupport"
)

func healthJSON(t *testing.T, h *HealthHandler) map[string]string {
	t.Helper()
	w := httptest.NewRecorder()
	h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("health status code = %d", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	return body
}

func TestHealthS3State(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	ctx := context.Background()
	url, terminate, err := testsupport.StartRedis(ctx)
	if err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(terminate)

	db, err := database.New(testDSN)
	if err != nil {
		t.Fatalf("new db: %v", err)
	}
	t.Cleanup(db.Close)
	rc, err := cache.NewRedis(url)
	if err != nil {
		t.Fatalf("new redis: %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse redis url: %v", err)
	}
	raw := redis.NewClient(opts)
	t.Cleanup(func() { _ = raw.Close() })
	h := NewHealthHandler(db, rc, nil)

	cases := []struct {
		name       string
		set        func() error
		s3, status string
	}{
		{"missing key", func() error { return raw.Del(ctx, "s3:health").Err() }, "unknown", "ok"},
		{"probe up", func() error { return rc.SetStoreHealth(ctx, true, time.Minute) }, "ok", "ok"},
		{"probe down", func() error { return rc.SetStoreHealth(ctx, false, time.Minute) }, "error", "degraded"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.set(); err != nil {
				t.Fatal(err)
			}
			body := healthJSON(t, h)
			if body["s3"] != tc.s3 || body["status"] != tc.status {
				t.Errorf("s3=%q status=%q, want s3=%q status=%q", body["s3"], body["status"], tc.s3, tc.status)
			}
			if body["postgres"] != "ok" {
				t.Errorf("postgres = %q, want ok", body["postgres"])
			}
		})
	}

	t.Run("redis error", func(t *testing.T) {
		broken, err := cache.NewRedis(url)
		if err != nil {
			t.Fatal(err)
		}
		_ = broken.Close()
		body := healthJSON(t, NewHealthHandler(db, broken, nil))
		if body["s3"] != "unknown" || body["status"] != "ok" {
			t.Errorf("s3=%q status=%q, want unknown/ok", body["s3"], body["status"])
		}
	})
}

func TestHealthVault(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	ctx := context.Background()
	url, terminate, err := testsupport.StartRedis(ctx)
	if err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(terminate)
	db, err := database.New(testDSN)
	if err != nil {
		t.Fatalf("new db: %v", err)
	}
	t.Cleanup(db.Close)
	rc, err := cache.NewRedis(url)
	if err != nil {
		t.Fatalf("new redis: %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	if err := rc.SetStoreHealth(ctx, true, time.Minute); err != nil {
		t.Fatal(err)
	}

	t.Run("absent without transit", func(t *testing.T) {
		body := healthJSON(t, NewHealthHandler(db, rc, nil))
		if _, ok := body["vault"]; ok {
			t.Errorf("vault = %q, want absent", body["vault"])
		}
	})

	v := keycrypttest.NewVault(t)
	keys, err := keycrypt.New(ctx, keycrypt.Config{Mode: keycrypt.ModeTransit, Vault: v.Config()})
	if err != nil {
		t.Fatal(err)
	}
	sysHealth := keycrypt.HealthOptions{Interval: time.Minute}
	transitProbe := keycrypt.HealthOptions{TransitProbe: true, Interval: time.Minute}
	t.Run("sys health ok", func(t *testing.T) {
		h := NewHealthHandler(db, rc, nil).WithVault(keycrypt.NewHealth(keys, sysHealth, time.Second))
		body := healthJSON(t, h)
		if body["vault"] != "ok" || body["status"] != "ok" {
			t.Errorf("vault=%q status=%q, want ok/ok", body["vault"], body["status"])
		}
	})
	t.Run("sealed", func(t *testing.T) {
		v.Set(func(v *keycrypttest.Vault) { v.SysHealthCode = http.StatusServiceUnavailable })
		t.Cleanup(func() { v.Set(func(v *keycrypttest.Vault) { v.SysHealthCode = 0 }) })
		h := NewHealthHandler(db, rc, nil).WithVault(keycrypt.NewHealth(keys, sysHealth, time.Second))
		body := healthJSON(t, h)
		if body["vault"] != "error" || body["status"] != "degraded" {
			t.Errorf("vault=%q status=%q, want error/degraded", body["vault"], body["status"])
		}
	})
	t.Run("transit ok", func(t *testing.T) {
		h := NewHealthHandler(db, rc, nil).WithVault(keycrypt.NewHealth(keys, transitProbe, time.Second))
		body := healthJSON(t, h)
		if body["vault"] != "ok" || body["status"] != "ok" {
			t.Errorf("vault=%q status=%q, want ok/ok", body["vault"], body["status"])
		}
	})
	t.Run("probe fails", func(t *testing.T) {
		v.Set(func(v *keycrypttest.Vault) { v.FailEncrypt = true })
		t.Cleanup(func() { v.Set(func(v *keycrypttest.Vault) { v.FailEncrypt = false }) })
		h := NewHealthHandler(db, rc, nil).WithVault(keycrypt.NewHealth(keys, transitProbe, time.Second))
		body := healthJSON(t, h)
		if body["vault"] != "error" || body["status"] != "degraded" {
			t.Errorf("vault=%q status=%q, want error/degraded", body["vault"], body["status"])
		}
		if body["s3"] != "ok" || body["postgres"] != "ok" {
			t.Errorf("s3=%q postgres=%q, want ok", body["s3"], body["postgres"])
		}
	})
}
