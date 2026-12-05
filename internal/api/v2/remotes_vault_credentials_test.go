package v2

import (
	"testing"

	"github.com/IUCLabs/artifactapi/internal/database"
)

func TestVaultCredentialsPathValidation(t *testing.T) {
	if testDSN == "" {
		t.Skip("Docker unavailable")
	}
	db, err := database.New(testDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := NewRemotesHandler(db, nil, nil).Routes()
	const body = `"package_type":"docker","base_url":"https://registry-1.docker.io"`

	steps := []struct {
		name, method, path, json string
		want                     int
	}{
		{"create bad path", "POST", "/", `{"name":"vc-bad",` + body + `,"vault_credentials_path":"kv/../sys/raw"}`, 400},
		{"create local repo", "POST", "/", `{"name":"vc-local","package_type":"docker","repo_type":"local","vault_credentials_path":"kv/data/x"}`, 400},
		{"create valid", "POST", "/", `{"name":"vc-ok",` + body + `,"vault_credentials_path":"kv/data/dockerhub"}`, 201},
		{"update bad path", "PUT", "/vc-ok", `{` + body + `,"vault_credentials_path":"/kv/data/dockerhub"}`, 400},
		{"update to local repo", "PUT", "/vc-ok", `{"package_type":"docker","repo_type":"local","vault_credentials_path":"kv/data/dockerhub"}`, 400},
		{"update valid", "PUT", "/vc-ok", `{` + body + `,"vault_credentials_path":"kv/data/rotated"}`, 200},
	}
	for _, s := range steps {
		if c := do(t, h, s.method, s.path, s.json); c != s.want {
			t.Errorf("%s: %s %s = %d, want %d", s.name, s.method, s.path, c, s.want)
		}
	}
	for _, name := range []string{"vc-bad", "vc-local"} {
		if _, err := db.GetRemote(t.Context(), name); err == nil {
			t.Errorf("rejected remote %s was stored", name)
		}
	}
	if r, err := db.GetRemote(t.Context(), "vc-ok"); err != nil || r.VaultCredentialsPath != "kv/data/rotated" {
		t.Errorf("stored vault_credentials_path = %v, %v; want kv/data/rotated", r, err)
	}
}
