package proxy

import (
	"net/url"
	"sync"
	"time"

	"github.com/docker/docker-credential-helpers/client"
	credspkg "github.com/docker/docker-credential-helpers/credentials"
	"github.com/sirupsen/logrus"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/client/auth"
	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
)

type execCredentials struct {
	m        sync.Mutex
	helper   client.ProgramFunc
	lifetime *time.Duration
	cache    map[string]cachedCredentials
}

type cachedCredentials struct {
	creds  *credspkg.Credentials
	expiry time.Time
}

func (c *execCredentials) Basic(u *url.URL) (string, string) {
	c.m.Lock()
	defer c.m.Unlock()

	now := time.Now()
	origin := challenge.CanonicalOrigin(u)
	if entry, ok := c.cache[origin]; ok && (c.lifetime == nil || now.Before(entry.expiry)) {
		return entry.creds.Username, entry.creds.Secret
	}

	creds, err := client.Get(c.helper, u.Host)
	if err != nil {
		logrus.Errorf("failed to run command: %v", err)
		return "", ""
	}
	if origin != "" && (c.lifetime == nil || *c.lifetime > 0) {
		entry := cachedCredentials{creds: creds}
		if c.lifetime != nil {
			entry.expiry = now.Add(*c.lifetime)
		}
		if c.cache == nil {
			c.cache = make(map[string]cachedCredentials)
		}
		c.cache[origin] = entry
	}

	return creds.Username, creds.Secret
}

func (c *execCredentials) RefreshToken(_ *url.URL, _ string) string {
	return ""
}

func (c *execCredentials) SetRefreshToken(_ *url.URL, _, _ string) {
}

func configureExecAuth(cfg configuration.ExecConfig) (auth.CredentialStore, error) {
	return &execCredentials{
		helper:   client.NewShellProgramFunc(cfg.Command),
		lifetime: cfg.Lifetime,
	}, nil
}
