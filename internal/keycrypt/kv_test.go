package keycrypt_test

import (
	"context"
	"strings"
	"testing"

	"github.com/IUCLabs/artifactapi/internal/keycrypt"
	"github.com/IUCLabs/artifactapi/internal/keycrypt/keycrypttest"
)

func newKV(t *testing.T, v *keycrypttest.Vault) *keycrypt.KV {
	t.Helper()
	cfg := v.Config()
	cfg.TransitMount, cfg.TransitKey = "", ""
	kv, err := keycrypt.NewKV(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return kv
}

func TestKVReadV2AndV1(t *testing.T) {
	v := keycrypttest.NewVault(t)
	v.Set(func(v *keycrypttest.Vault) {
		v.KV = map[string]any{
			"kv/data/artifactapi/dockerhub": map[string]any{
				"data":     map[string]any{"username": "bot", "password": "pat", "n": 3},
				"metadata": map[string]any{"version": 2},
			},
			"secret/dockerhub": map[string]any{"username": "v1bot", "password": "v1pat"},
		}
	})
	kv := newKV(t, v)

	got, err := kv.Read(context.Background(), "kv/data/artifactapi/dockerhub")
	if err != nil {
		t.Fatal(err)
	}
	if got["username"] != "bot" || got["password"] != "pat" {
		t.Errorf("v2 fields = %v", got)
	}
	if _, ok := got["n"]; ok {
		t.Error("non-string field should be dropped")
	}

	got, err = kv.Read(context.Background(), "secret/dockerhub")
	if err != nil || got["username"] != "v1bot" || got["password"] != "v1pat" {
		t.Errorf("v1 fields = %v, %v", got, err)
	}
	if n := len(v.Logins()); n != 1 {
		t.Errorf("logins = %d, want the token reused", n)
	}
}

func TestKVReadReloginsAfterRevoke(t *testing.T) {
	v := keycrypttest.NewVault(t)
	v.Set(func(v *keycrypttest.Vault) { v.KV = map[string]any{"secret/x": map[string]any{"password": "p"}} })
	kv := newKV(t, v)
	if _, err := kv.Read(context.Background(), "secret/x"); err != nil {
		t.Fatal(err)
	}
	v.Revoke()
	if got, err := kv.Read(context.Background(), "secret/x"); err != nil || got["password"] != "p" {
		t.Fatalf("after revoke: %v, %v", got, err)
	}
	if n := len(v.Logins()); n != 2 {
		t.Errorf("logins = %d, want a fresh login after revoke", n)
	}
}

func TestKVReadErrors(t *testing.T) {
	v := keycrypttest.NewVault(t)
	kv := newKV(t, v)
	if _, err := kv.Read(context.Background(), "secret/missing"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("missing secret: %v", err)
	}
	for _, p := range []string{"", "secret/../sys", "secret/x?list=true"} {
		if _, err := kv.Read(context.Background(), p); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
}

func TestNewKVNeedsAuthOnly(t *testing.T) {
	v := keycrypttest.NewVault(t)
	cfg := v.Config()
	cfg.TransitKey = ""
	if _, err := keycrypt.NewKV(cfg); err != nil {
		t.Errorf("kv should not need a transit key: %v", err)
	}
	cfg.Role = ""
	if _, err := keycrypt.NewKV(cfg); err == nil || !strings.Contains(err.Error(), "VAULT_K8S_ROLE") {
		t.Errorf("missing role: %v", err)
	}
	if !v.Config().HasAuth() || (keycrypt.VaultConfig{Addr: "https://v"}).HasAuth() {
		t.Error("HasAuth wants both VAULT_ADDR and VAULT_K8S_ROLE")
	}
}
