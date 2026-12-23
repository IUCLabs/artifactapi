package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	// Unset the vars Load reads so the fallback defaults are exercised.
	for _, k := range []string{
		"LISTEN_ADDR", "METRICS_ADDR", "DBHOST", "DBPORT", "DBUSER", "DBPASS", "DBNAME", "DBSSL",
		"REDIS_URL", "MINIO_ENDPOINT", "MINIO_ACCESS_KEY", "MINIO_SECRET_KEY",
		"MINIO_BUCKET", "MINIO_SECURE", "MINIO_REGION",
		"S3_HEALTH_UP_THRESHOLD", "S3_HEALTH_DOWN_THRESHOLD", "S3_HEALTH_INTERVAL", "S3_HEALTH_TIMEOUT",
		"VAULT_HEALTH_TRANSIT_PROBE", "VAULT_HEALTH_INTERVAL",
		"SHUTDOWN_DRAIN_DELAY", "SHUTDOWN_TIMEOUT",
	} {
		old, ok := os.LookupEnv(k)
		_ = os.Unsetenv(k)
		if ok {
			t.Cleanup(func() { _ = os.Setenv(k, old) })
		}
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":8000" || cfg.MetricsAddr != ":9090" || cfg.DBPort != 5432 || cfg.DBUser != "artifacts" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.S3HealthUpThreshold != 3 || cfg.S3HealthDownThreshold != 3 || cfg.S3HealthInterval != 3*time.Second || cfg.S3HealthTimeout != 1500*time.Millisecond {
		t.Errorf("unexpected health probe defaults: %+v", cfg)
	}
	if cfg.VaultHealthTransitProbe || cfg.VaultHealthInterval != time.Minute {
		t.Errorf("unexpected vault health defaults: probe=%v interval=%v", cfg.VaultHealthTransitProbe, cfg.VaultHealthInterval)
	}
	if cfg.ShutdownDrainDelay != 10*time.Second || cfg.ShutdownTimeout != 15*time.Second {
		t.Errorf("unexpected shutdown defaults: drain=%v timeout=%v", cfg.ShutdownDrainDelay, cfg.ShutdownTimeout)
	}
	if cfg.RedisURL != "redis://localhost:6379" || cfg.S3Bucket != "artifacts" || cfg.S3Secure {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("LISTEN_ADDR", ":9999")
	t.Setenv("METRICS_ADDR", "")
	t.Setenv("DBHOST", "db.example.com")
	t.Setenv("DBPORT", "6000")
	t.Setenv("DBUSER", "u")
	t.Setenv("DBPASS", "pw")
	t.Setenv("DBNAME", "n")
	t.Setenv("DBSSL", "require")
	t.Setenv("MINIO_SECURE", "true")
	t.Setenv("MINIO_REGION", "us-east-1")
	t.Setenv("S3_HEALTH_UP_THRESHOLD", "5")
	t.Setenv("S3_HEALTH_DOWN_THRESHOLD", "2")
	t.Setenv("S3_HEALTH_INTERVAL", "500ms")
	t.Setenv("S3_HEALTH_TIMEOUT", "250ms")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ListenAddr != ":9999" || cfg.MetricsAddr != "" || cfg.DBHost != "db.example.com" || cfg.DBPort != 6000 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
	if cfg.S3HealthUpThreshold != 5 || cfg.S3HealthDownThreshold != 2 || cfg.S3HealthInterval != 500*time.Millisecond || cfg.S3HealthTimeout != 250*time.Millisecond {
		t.Errorf("health probe overrides not applied: %+v", cfg)
	}
	if !cfg.S3Secure {
		t.Error("MINIO_SECURE=true not parsed")
	}
	want := "postgres://u:pw@db.example.com:6000/n?sslmode=require"
	if got := cfg.DatabaseDSN(); got != want {
		t.Errorf("DSN = %q, want %q", got, want)
	}
}

func TestLoadInvalidPort(t *testing.T) {
	t.Setenv("DBPORT", "not-a-number")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid DBPORT")
	}
}

func TestLoadOIDC(t *testing.T) {
	t.Setenv("ARTIFACTAPI_OIDC_ISSUER", "https://vault.example/v1/identity/oidc")
	t.Setenv("ARTIFACTAPI_OIDC_AUDIENCE", " a, ,b ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.OIDCAudiences) != 2 || cfg.OIDCAudiences[0] != "a" || cfg.OIDCAudiences[1] != "b" {
		t.Errorf("audiences = %q", cfg.OIDCAudiences)
	}

	t.Setenv("ARTIFACTAPI_OIDC_AUDIENCE", "")
	if _, err := Load(); err == nil {
		t.Error("expected error for issuer without audience")
	}
}

func TestLoadAuthUploads(t *testing.T) {
	cfg, err := Load()
	if err != nil || cfg.AuthUploads {
		t.Fatalf("default: %v, AuthUploads=%v", err, cfg.AuthUploads)
	}
	t.Setenv("ARTIFACTAPI_AUTH_UPLOADS", "true")
	if _, err := Load(); err == nil {
		t.Error("expected error for AUTH_UPLOADS without issuer")
	}
	t.Setenv("ARTIFACTAPI_OIDC_ISSUER", "https://vault.example/v1/identity/oidc")
	t.Setenv("ARTIFACTAPI_OIDC_AUDIENCE", "artifactapi")
	if cfg, err := Load(); err != nil || !cfg.AuthUploads {
		t.Fatalf("enabled: %v, AuthUploads=%v", err, cfg.AuthUploads)
	}
	t.Setenv("ARTIFACTAPI_AUTH_UPLOADS", "maybe")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid ARTIFACTAPI_AUTH_UPLOADS")
	}
}

func TestLoadInvalidHealthProbe(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"up threshold":     {"S3_HEALTH_UP_THRESHOLD": "0"},
		"down threshold":   {"S3_HEALTH_DOWN_THRESHOLD": "x"},
		"interval":         {"S3_HEALTH_INTERVAL": "3"},
		"timeout":          {"S3_HEALTH_TIMEOUT": "-1s"},
		"timeout=interval": {"S3_HEALTH_INTERVAL": "2s", "S3_HEALTH_TIMEOUT": "2s"},
		"timeout>interval": {"S3_HEALTH_INTERVAL": "1s", "S3_HEALTH_TIMEOUT": "3s"},
		"up too high":      {"S3_HEALTH_UP_THRESHOLD": "101"},
		"interval too low": {"S3_HEALTH_INTERVAL": "499ms", "S3_HEALTH_TIMEOUT": "100ms"},
		"interval > 1h":    {"S3_HEALTH_INTERVAL": "1h1ms"},
		"timeout too low":  {"S3_HEALTH_TIMEOUT": "99ms"},
		"sub-ms timeout":   {"S3_HEALTH_TIMEOUT": "1500500us"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := Load(); err == nil {
				t.Errorf("%v must be rejected", env)
			}
		})
	}
}

func TestLoadGitHubAppAPIHosts(t *testing.T) {
	t.Setenv("GITHUB_APP_API_HOSTS", " GHE.example.com, ,ghe2.example.com:8443 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.GitHubAppAPIHosts) != 2 || cfg.GitHubAppAPIHosts[0] != "ghe.example.com" || cfg.GitHubAppAPIHosts[1] != "ghe2.example.com:8443" {
		t.Errorf("hosts = %q", cfg.GitHubAppAPIHosts)
	}
	for _, bad := range []string{"https://ghe.example.com", "ghe.example.com/api/v3", "ghe.example.com.", "ok.example.com,ghe.example.com:x"} {
		t.Setenv("GITHUB_APP_API_HOSTS", bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITHUB_APP_API_HOSTS") {
			t.Errorf("%q: err = %v; want a GITHUB_APP_API_HOSTS startup error", bad, err)
		}
	}
}

func TestLoadGitHubAppKeyEncryption(t *testing.T) {
	cfg, err := Load()
	if err != nil || cfg.GitHubAppKeyEncryption.Mode != "none" {
		t.Fatalf("default: %+v, %v", cfg, err)
	}
	t.Setenv("GITHUB_APP_KEY_ENCRYPTION", "static")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GITHUB_APP_KEY_ENCRYPTION_KEY") {
		t.Fatalf("static without key: %v; want a startup error", err)
	}
	t.Setenv("GITHUB_APP_KEY_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if cfg, err = Load(); err != nil || len(cfg.GitHubAppKeyEncryption.StaticKey) != 32 {
		t.Fatalf("static: %v", err)
	}
}

func TestLoadVaultHealth(t *testing.T) {
	t.Setenv("VAULT_HEALTH_TRANSIT_PROBE", "true")
	t.Setenv("VAULT_HEALTH_INTERVAL", "90s")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.VaultHealthTransitProbe || cfg.VaultHealthInterval != 90*time.Second {
		t.Fatalf("probe=%v interval=%v", cfg.VaultHealthTransitProbe, cfg.VaultHealthInterval)
	}
}

func TestLoadInvalidVaultHealth(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"probe not bool":   {"VAULT_HEALTH_TRANSIT_PROBE": "maybe"},
		"interval no unit": {"VAULT_HEALTH_INTERVAL": "60"},
		"interval too low": {"VAULT_HEALTH_INTERVAL": "999ms"},
		"interval > 1h":    {"VAULT_HEALTH_INTERVAL": "1h1ms"},
		"sub-ms interval":  {"VAULT_HEALTH_INTERVAL": "1500500us"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := Load(); err == nil {
				t.Errorf("%v must be rejected", env)
			}
		})
	}
}

func TestLoadShutdownDurations(t *testing.T) {
	for name, tc := range map[string]struct {
		drain, timeout    string
		wantDrain, wantTO time.Duration
	}{
		"go durations":      {"2500ms", "5m", 2500 * time.Millisecond, 5 * time.Minute},
		"bare seconds":      {"30", "300", 30 * time.Second, 300 * time.Second},
		"padded":            {" 15 ", " 1m30s ", 15 * time.Second, 90 * time.Second},
		"drain may be zero": {"0", "1s", 0, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SHUTDOWN_DRAIN_DELAY", tc.drain)
			t.Setenv("SHUTDOWN_TIMEOUT", tc.timeout)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ShutdownDrainDelay != tc.wantDrain || cfg.ShutdownTimeout != tc.wantTO {
				t.Errorf("drain=%v timeout=%v, want %v %v", cfg.ShutdownDrainDelay, cfg.ShutdownTimeout, tc.wantDrain, tc.wantTO)
			}
		})
	}
}

func TestLoadInvalidShutdownDurations(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"drain garbage":             {"SHUTDOWN_DRAIN_DELAY": "soon"},
		"drain negative":            {"SHUTDOWN_DRAIN_DELAY": "-1s"},
		"drain fractional":          {"SHUTDOWN_DRAIN_DELAY": "1.5"},
		"timeout empty":             {"SHUTDOWN_TIMEOUT": ""},
		"timeout zero":              {"SHUTDOWN_TIMEOUT": "0"},
		"timeout negative":          {"SHUTDOWN_TIMEOUT": "-30"},
		"timeout overflow":          {"SHUTDOWN_TIMEOUT": "9223372037"},
		"drain negative overflow":   {"SHUTDOWN_DRAIN_DELAY": "-9223372037"},
		"timeout negative overflow": {"SHUTDOWN_TIMEOUT": "-18446744073"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil {
				t.Fatalf("%v must be rejected", env)
			}
			for k := range env {
				if !strings.Contains(err.Error(), k) {
					t.Errorf("error %q should name %s", err, k)
				}
			}
		})
	}
}
