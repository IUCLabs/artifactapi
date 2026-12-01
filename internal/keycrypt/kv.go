package keycrypt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// KV reads Vault secrets with the same Kubernetes auth session as Transit.
type KV struct {
	s *Transit
}

// NewKV builds a KV reader; it does not contact Vault.
func NewKV(cfg VaultConfig) (*KV, error) {
	if err := cfg.validateFor("vault kv", nil); err != nil {
		return nil, err
	}
	s, err := newTransit(cfg)
	if err != nil {
		return nil, err
	}
	return &KV{s: s}, nil
}

// Read returns the string fields of the secret at path, the logical path after
// /v1/: <mount>/data/<name> for KV v2, <mount>/<name> for KV v1.
func (k *KV) Read(ctx context.Context, path string) (map[string]string, error) {
	path = strings.Trim(path, "/")
	if path == "" || strings.ContainsAny(path, "?#") || strings.Contains(path, "..") {
		return nil, fmt.Errorf("vault kv: invalid path %q", path)
	}
	for attempt := 0; ; attempt++ {
		token, err := k.s.ensureToken(ctx)
		if err != nil {
			return nil, err
		}
		status, resp, err := k.s.do(ctx, http.MethodGet, "/v1/"+path, token, nil)
		if err != nil {
			return nil, fmt.Errorf("vault kv read %s: %w", path, err)
		}
		if status == http.StatusForbidden && attempt == 0 && !k.s.tokenValid(ctx, token) {
			Zero(resp)
			k.s.invalidate(token)
			continue
		}
		if status != http.StatusOK {
			msg := vaultErrors(resp)
			Zero(resp)
			return nil, fmt.Errorf("vault kv read %s: HTTP %d%s", path, status, msg)
		}
		fields, err := kvFields(resp)
		Zero(resp)
		if err != nil {
			return nil, fmt.Errorf("vault kv read %s: %w", path, err)
		}
		return fields, nil
	}
}

func kvFields(resp []byte) (map[string]string, error) {
	var outer struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp, &outer); err != nil || outer.Data == nil {
		return nil, errors.New("unexpected response")
	}
	data := outer.Data
	if inner, ok := data["data"]; ok {
		if _, v2 := data["metadata"]; v2 {
			data = nil
			if err := json.Unmarshal(inner, &data); err != nil || data == nil {
				return nil, errors.New("secret has no data")
			}
		}
	}
	fields := make(map[string]string, len(data))
	for k, raw := range data {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			fields[k] = s
		}
	}
	return fields, nil
}
