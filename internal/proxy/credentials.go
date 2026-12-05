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

const (
	credentialsTTL   = 5 * time.Minute
	credentialsRetry = time.Minute
)

type credentialEntry struct {
	username, password string
	fetched            time.Time
}

type credentialFailure struct {
	at  time.Time
	err error
}

// credentials resolves a remote's vault_credentials_path into its upstream
// username/password, caching each secret, reusing the last good copy while
// Vault is unreachable and reading each path at most once per retry interval
// while it fails.
type credentials struct {
	reader SecretReader
	ttl    time.Duration
	retry  time.Duration
	now    func() time.Time

	group    singleflight.Group
	mu       sync.Mutex
	entries  map[string]credentialEntry
	failures map[string]credentialFailure
}

func newCredentials(reader SecretReader) *credentials {
	return &credentials{
		reader: reader, ttl: credentialsTTL, retry: credentialsRetry, now: time.Now,
		entries: map[string]credentialEntry{}, failures: map[string]credentialFailure{},
	}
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

// rejectedCredentials drops the cached Vault secret of a remote whose upstream
// answered 401, so the next request re-reads it.
func (e *Engine) rejectedCredentials(remote models.Remote, err error) {
	if e.creds != nil && remote.VaultCredentialsPath != "" && upstreamStatus(err) == http.StatusUnauthorized {
		e.creds.invalidate(remote.VaultCredentialsPath)
	}
}

func (c *credentials) get(ctx context.Context, path string) (credentialEntry, error) {
	c.mu.Lock()
	cached, ok := c.entries[path]
	failed, hasFailed := c.failures[path]
	c.mu.Unlock()
	if ok && c.fresh(cached) {
		return cached, nil
	}
	if hasFailed && c.now().Sub(failed.at) < c.retry {
		if ok {
			return cached, nil
		}
		return credentialEntry{}, failed.err
	}

	ch := c.group.DoChan(path, func() (any, error) {
		return c.refresh(context.WithoutCancel(ctx), path)
	})
	select {
	case <-ctx.Done():
		return credentialEntry{}, ctx.Err()
	case r := <-ch:
		if r.Err == nil {
			return r.Val.(credentialEntry), nil
		}
		if ok {
			slog.Warn("vault credential refresh failed, reusing cached credentials", "path", path, "error", r.Err)
			return cached, nil
		}
		return credentialEntry{}, r.Err
	}
}

func (c *credentials) refresh(ctx context.Context, path string) (credentialEntry, error) {
	c.mu.Lock()
	cur, ok := c.entries[path]
	c.mu.Unlock()
	if ok && c.fresh(cur) {
		return cur, nil
	}
	ent, err := c.read(ctx, path)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failures[path] = credentialFailure{at: c.now(), err: err}
		return credentialEntry{}, err
	}
	delete(c.failures, path)
	c.entries[path] = ent
	return ent, nil
}

// invalidate drops the cached secret at path unless it was read within the
// retry interval, so a secret Vault still holds wrong is not re-read per request.
func (c *credentials) invalidate(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.entries[path]; ok && c.now().Sub(ent.fetched) >= c.retry {
		delete(c.entries, path)
	}
}

func (c *credentials) fresh(ent credentialEntry) bool {
	return c.now().Sub(ent.fetched) < c.ttl
}

func (c *credentials) read(ctx context.Context, path string) (credentialEntry, error) {
	fields, err := c.reader.Read(ctx, path)
	if err != nil {
		return credentialEntry{}, err
	}
	if fields["username"] == "" || fields["password"] == "" {
		return credentialEntry{}, fmt.Errorf("secret has no username and password fields")
	}
	return credentialEntry{username: fields["username"], password: fields["password"], fetched: c.now()}, nil
}
