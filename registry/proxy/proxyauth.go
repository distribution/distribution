package proxy

import (
	"context"
	"net/url"
	"strings"

	"github.com/distribution/distribution/v3/internal/client/auth"
	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
	"github.com/distribution/distribution/v3/internal/dcontext"
)

type userpass struct {
	username string
	password string
}

func (u userpass) Basic(_ *url.URL) (string, string) {
	return u.username, u.password
}

func (u userpass) RefreshToken(_ *url.URL, service string) string {
	return ""
}

func (u userpass) SetRefreshToken(_ *url.URL, service, token string) {
}

type credentials struct {
	creds map[string]userpass
}

func (c credentials) Basic(u *url.URL) (string, string) {
	return c.creds[u.String()].Basic(u)
}

func (c credentials) RefreshToken(u *url.URL, service string) string {
	return ""
}

func (c credentials) SetRefreshToken(u *url.URL, service, token string) {
}

// configureAuth stores credentials for challenge responses
func (r *remoteAuthChallenger) configureAuth(ctx context.Context, username, password string) (auth.CredentialStore, auth.CredentialStore, error) {
	resp, err := auth.NewHTTPClient(r.transport).Get(r.remoteURL.String() + "/v2/")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	upstreamCreds := userpass{username: username, password: password}
	creds := map[string]userpass{}
	for _, c := range challenge.ResponseChallenges(resp) {
		if realm := r.discoveryRealm(ctx, c); realm != nil {
			creds[realm.String()] = upstreamCreds
		}
	}

	return credentials{creds: creds}, upstreamCreds, nil
}

func (r *remoteAuthChallenger) discoveryRealm(ctx context.Context, c challenge.Challenge) *url.URL {
	if !strings.EqualFold(c.Scheme, "bearer") {
		return nil
	}
	realm, trusted := r.trustedRealm(c.Parameters["realm"])
	logger := dcontext.GetLogger(ctx)
	if trusted {
		logger.Infof("Discovered token authentication origin: %s", challenge.CanonicalOrigin(realm))
		return realm
	}
	if origin := challenge.HTTPSOrigin(realm); origin != "" {
		logger.Warnf("Ignoring Bearer challenge: untrusted token realm at %s", origin)
	} else {
		logger.Warn("Ignoring Bearer challenge: invalid sign-in URL")
	}
	return nil
}

func (r *remoteAuthChallenger) trustedRealm(raw string) (*url.URL, bool) {
	realm, err := url.Parse(raw)
	if err != nil || realm.User != nil || realm.Scheme != "https" {
		return nil, false
	}
	upstream, target := challenge.CanonicalOrigin(&r.remoteURL), challenge.CanonicalOrigin(realm)
	if target == "" {
		return nil, false
	}
	if r.remoteURL.Scheme != "https" || upstream == "" {
		return realm, false
	}
	// Docker Hub serves its registry and token endpoint on separate hosts.
	if upstream == target || (upstream == "https://registry-1.docker.io" && target == "https://auth.docker.io") {
		return realm, true
	}
	_, listed := r.trustedOrigins[target]
	return realm, listed && challenge.HTTPSOrigin(realm) != ""
}
