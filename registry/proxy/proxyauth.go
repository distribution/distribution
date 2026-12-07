package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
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
func configureAuth(transport http.RoundTripper, username, password string, remote *url.URL, trusted []string) (auth.CredentialStore, auth.CredentialStore, error) {
	resp, err := auth.NewHTTPClient(transport).Get(remote.String() + "/v2/")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	upstreamCreds := userpass{username: username, password: password}
	creds := map[string]userpass{}
	for _, c := range challenge.ResponseChallenges(resp) {
		if !strings.EqualFold(c.Scheme, "bearer") {
			continue
		}
		if realm := trustedRealm(remote, trusted, c.Parameters["realm"]); realm != nil {
			key := realm.String()
			dcontext.GetLogger(dcontext.Background()).Infof("Discovered token authentication URL: %s", key)
			creds[key] = upstreamCreds
		}
	}

	return credentials{creds: creds}, upstreamCreds, nil
}

// trustedRealmOrigins returns the canonical origins of the configured trusted
// token realms. Each entry must be an HTTPS origin without userinfo, path,
// query or fragment.
func trustedRealmOrigins(realms []string) ([]string, error) {
	origins := make([]string, 0, len(realms))
	for _, realm := range realms {
		u, err := url.Parse(realm)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted realm %q: %w", realm, err)
		}
		origin := auth.CanonicalOrigin(u)
		if u.Scheme != "https" || origin == "" || u.User != nil || u.Opaque != "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, fmt.Errorf("invalid trusted realm %q: must be an HTTPS origin", realm)
		}
		origins = append(origins, origin)
	}
	return origins, nil
}

// trustedRealm returns the parsed realm if the upstream credentials may be
// sent to it: the realm must use HTTPS and share the upstream's origin, be
// one of the canonical trusted origins, or be Docker Hub's token service.
func trustedRealm(remote *url.URL, trusted []string, realm string) *url.URL {
	realmURL, err := url.Parse(realm)
	if err != nil || realmURL.User != nil || realmURL.Scheme != "https" {
		return nil
	}
	upstream, target := auth.CanonicalOrigin(remote), auth.CanonicalOrigin(realmURL)
	if target == "" {
		return nil
	}
	// Docker Hub serves its registry and token endpoint on separate hosts.
	if upstream == target || (upstream == "https://registry-1.docker.io" && target == "https://auth.docker.io") {
		return realmURL
	}
	// Only an HTTPS upstream may delegate to an operator-configured realm.
	if upstream != "" && remote.Scheme == "https" && slices.Contains(trusted, target) {
		return realmURL
	}
	return nil
}
