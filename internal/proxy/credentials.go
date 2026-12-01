package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/IUCLabs/artifactapi/pkg/models"
)

// SecretReader returns the string fields of the Vault secret at path.
type SecretReader interface {
	Read(ctx context.Context, path string) (map[string]string, error)
}

const credentialsTTL = 5 * time.Minute

type credentialEntry struct {
	username, password string
	fetched            time.Time
}

// credentials resolves a remote's vault_credentials_path into its upstream
// username/password, caching each secret and reusing the last good copy while
// Vault is unreachable.
type credentials struct {
	reader SecretReader
	ttl    time.Duration
	now    func() time.Time

	group   singleflight.Group
	mu      sync.Mutex
	entries map[string]credentialEntry
}

func newCredentials(reader SecretReader) *credentials {
	return &credentials{reader: reader, ttl: credentialsTTL, now: time.Now, entries: map[string]credentialEntry{}}
}

// SetSecretReader enables vault_credentials_path on remotes.
func (e *Engine) SetSecretReader(r SecretReader) {
	e.creds = newCredentials(r)
}

// withCredentials returns remote with the username/password named by its
// vault_credentials_path filled in.
func (e *Engine) withCredentials(ctx context.Context, remote models.Remote) (models.Remote, error) {
	path := remote.VaultCredentialsPath
	if path == "" {
		return remote, nil
	}
	if e.creds == nil {
		return remote, &ProxyError{Status: http.StatusBadGateway, Message: "remote sets vault_credentials_path but Vault is not configured"}
	}
	ent, err := e.creds.get(ctx, path)
	if err != nil {
		slog.Warn("upstream credentials unavailable", "remote", remote.Name, "path", path, "error", err)
		return remote, &ProxyError{Status: http.StatusBadGateway, Message: "upstream credentials unavailable"}
	}
	remote.Username, remote.Password = ent.username, ent.password
	return remote, nil
}

func (c *credentials) get(ctx context.Context, path string) (credentialEntry, error) {
	c.mu.Lock()
	cached, ok := c.entries[path]
	c.mu.Unlock()
	if ok && c.now().Sub(cached.fetched) < c.ttl {
		return cached, nil
	}
	v, err, _ := c.group.Do(path, func() (any, error) {
		fields, err := c.reader.Read(context.WithoutCancel(ctx), path)
		if err != nil {
			return nil, err
		}
		if fields["username"] == "" || fields["password"] == "" {
			return nil, fmt.Errorf("secret has no username and password fields")
		}
		ent := credentialEntry{username: fields["username"], password: fields["password"], fetched: c.now()}
		c.mu.Lock()
		c.entries[path] = ent
		c.mu.Unlock()
		return ent, nil
	})
	if err != nil {
		if ok {
			slog.Warn("vault credential refresh failed, reusing cached credentials", "path", path, "error", err)
			return cached, nil
		}
		return credentialEntry{}, err
	}
	return v.(credentialEntry), nil
}
