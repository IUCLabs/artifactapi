package keycrypt

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// Config selects the write mode and holds every configured cipher; a cipher
// configured besides the selected mode is decrypt-only.
type Config struct {
	Mode      string
	StaticKey []byte
	Vault     VaultConfig
}

// VaultConfig configures transit mode with Vault Kubernetes auth.
type VaultConfig struct {
	Addr         string
	Role         string
	K8sMount     string
	TokenPath    string
	TransitMount string
	TransitKey   string
	CACert       string
	// AllowInsecureHTTP permits an http:// VAULT_ADDR.
	AllowInsecureHTTP bool
}

// Default paths for transit mode.
const (
	DefaultK8sMount     = "kubernetes"
	DefaultTokenPath    = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultTransitMount = "transit"
)

// ConfigFromEnv reads GITHUB_APP_KEY_ENCRYPTION* and VAULT_* via getenv
// (which returns def when the variable is unset) and validates the result.
func ConfigFromEnv(getenv func(key, def string) string) (Config, error) {
	cfg := Config{
		Mode: strings.TrimSpace(getenv("GITHUB_APP_KEY_ENCRYPTION", ModeNone)),
		Vault: VaultConfig{
			Addr:         strings.TrimSpace(getenv("VAULT_ADDR", "")),
			Role:         strings.TrimSpace(getenv("VAULT_K8S_ROLE", "")),
			K8sMount:     strings.TrimSpace(getenv("VAULT_K8S_MOUNT", DefaultK8sMount)),
			TokenPath:    strings.TrimSpace(getenv("VAULT_K8S_TOKEN_PATH", DefaultTokenPath)),
			TransitMount: strings.TrimSpace(getenv("VAULT_TRANSIT_MOUNT", DefaultTransitMount)),
			TransitKey:   strings.TrimSpace(getenv("VAULT_TRANSIT_KEY", "")),
			CACert:       strings.TrimSpace(getenv("VAULT_CACERT", "")),
		},
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeNone
	}
	insecure, err := strconv.ParseBool(getenv("VAULT_ALLOW_INSECURE_HTTP", "false"))
	if err != nil {
		return Config{}, errors.New("VAULT_ALLOW_INSECURE_HTTP must be true or false")
	}
	cfg.Vault.AllowInsecureHTTP = insecure
	if raw := getenv("GITHUB_APP_KEY_ENCRYPTION_KEY", ""); raw != "" {
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
		if err != nil {
			return Config{}, errors.New("GITHUB_APP_KEY_ENCRYPTION_KEY must be standard base64")
		}
		cfg.StaticKey = key
	}
	return cfg, cfg.Validate()
}

// HasStatic reports whether a static key is configured.
func (c Config) HasStatic() bool { return len(c.StaticKey) > 0 }

// HasTransit reports whether Vault transit is configured (VAULT_TRANSIT_KEY set).
func (c Config) HasTransit() bool { return strings.TrimSpace(c.Vault.TransitKey) != "" }

// Validate rejects unknown modes, a selected mode without its settings, and
// malformed settings for any configured cipher.
func (c Config) Validate() error {
	switch c.Mode {
	case ModeNone, "", ModeStatic, ModeTransit:
	default:
		return fmt.Errorf("invalid GITHUB_APP_KEY_ENCRYPTION %q: want none, static or transit", c.Mode)
	}
	if (c.Mode == ModeStatic || c.HasStatic()) && len(c.StaticKey) != 32 {
		return errors.New("GITHUB_APP_KEY_ENCRYPTION_KEY must be base64 of exactly 32 bytes (required for GITHUB_APP_KEY_ENCRYPTION=static)")
	}
	if c.Mode == ModeTransit || c.HasTransit() {
		return c.Vault.validate()
	}
	return nil
}

func (v VaultConfig) validate() error {
	return v.validateFor("vault transit", []struct{ name, val string }{
		{"VAULT_TRANSIT_MOUNT", v.TransitMount}, {"VAULT_TRANSIT_KEY", v.TransitKey},
	})
}

// HasAuth reports whether Vault Kubernetes auth is configured.
func (v VaultConfig) HasAuth() bool {
	return strings.TrimSpace(v.Addr) != "" && strings.TrimSpace(v.Role) != ""
}

func (v VaultConfig) validateFor(use string, extra []struct{ name, val string }) error {
	var missing []string
	for _, f := range append([]struct{ name, val string }{
		{"VAULT_ADDR", v.Addr}, {"VAULT_K8S_ROLE", v.Role}, {"VAULT_K8S_MOUNT", v.K8sMount},
		{"VAULT_K8S_TOKEN_PATH", v.TokenPath},
	}, extra...) {
		if strings.TrimSpace(f.val) == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%s requires %s", use, strings.Join(missing, ", "))
	}
	u, err := url.Parse(v.Addr)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Opaque != "" {
		return errors.New("invalid VAULT_ADDR: want an https URL such as https://vault:8200")
	}
	safe := u.Scheme + "://" + u.Host
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(v.Addr, "#") || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("invalid VAULT_ADDR for %s: want scheme://host[:port] with no credentials, path, query or fragment", safe)
	}
	if u.Scheme == "http" && !v.AllowInsecureHTTP {
		return fmt.Errorf("VAULT_ADDR %s uses http: use https or set VAULT_ALLOW_INSECURE_HTTP=true", safe)
	}
	for _, f := range []struct{ name, val string }{
		{"VAULT_K8S_MOUNT", v.K8sMount}, {"VAULT_TRANSIT_MOUNT", v.TransitMount}, {"VAULT_TRANSIT_KEY", v.TransitKey},
	} {
		if strings.ContainsAny(f.val, "?#") || strings.Contains(f.val, "..") || (f.name == "VAULT_TRANSIT_KEY" && strings.Contains(f.val, "/")) {
			return fmt.Errorf("invalid %s %q", f.name, f.val)
		}
	}
	return nil
}
