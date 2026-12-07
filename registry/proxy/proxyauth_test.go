package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
)

func TestConfigureAuthStoresOnlyTrustedRealmCredentials(t *testing.T) {
	t.Parallel()

	other := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, realm := range []string{
			"HTTPS://" + r.Host + "/token?tenant=one",
			"http://" + r.Host + "/token",
			other.URL + "/token",
		} {
			w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q`, realm))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	creds, _, err := configureAuth(upstream.Client().Transport, "user", "pass", parseTestURL(t, upstream.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	trusted := parseTestURL(t, upstream.URL+"/token?tenant=one")
	if user, pass := creds.Basic(trusted); user != "user" || pass != "pass" {
		t.Fatal("missing credentials for the advertised HTTPS realm")
	}
	for _, realm := range []string{upstream.URL + "/token", "http://" + trusted.Host + "/token", other.URL + "/token"} {
		if user, pass := creds.Basic(parseTestURL(t, realm)); user != "" || pass != "" {
			t.Errorf("unexpected credentials for %s", realm)
		}
	}
}

func TestRealmAllowed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, remote, realm string
		want                bool
	}{
		{"internal underscore", "https://my_registry", "https://MY_REGISTRY:443/token", true},
		{"internal double hyphen", "https://ab--cd.internal", "https://ab--cd.internal/token", true},
		{"internationalized host", "https://bücher.example", "https://xn--bcher-kva.example/token", true},
		{"expanded IPv6", "https://[::1]", "https://[0:0:0:0:0:0:0:1]/token", true},
		{"bracketed IPv4", "https://127.0.0.1", "https://[127.0.0.1]/token", false},
		{"sibling host", "https://registry.example.com", "https://auth.example.com/token", false},
		{"distinct single labels", "https://registry", "https://auth/token", false},
		{"HTTP upstream", "http://registry.example", "https://registry.example/token", false},
		{"same origin over HTTP", "http://registry.example", "http://registry.example/token", false},
		{"malformed realm", "https://registry.example", "https://registry.example:bad/token", false},
		{"missing authority", "https://registry.example", "https:registry.example/token", false},
		{"userinfo", "https://registry.example", "https://user@registry.example/token", false},
		{"Docker Hub source", "https://other.docker.io", "https://auth.docker.io/token", false},
		{"Docker Hub HTTP realm", "https://registry-1.docker.io", "http://auth.docker.io/token", false},
		{"Docker Hub source port", "https://registry-1.docker.io:5443", "https://auth.docker.io/token", false},
		{"Docker Hub realm port", "https://registry-1.docker.io", "https://auth.docker.io:5443/token", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := trustedRealm(parseTestURL(t, tc.remote), nil, tc.realm) != nil; got != tc.want {
				t.Errorf("trust for %s from %s = %t, want %t", tc.realm, tc.remote, got, tc.want)
			}
		})
	}
}

func TestConfigureAuthStoresConfiguredTrustedRealmCredentials(t *testing.T) {
	t.Parallel()

	tokenServer := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tokenServer.Close)
	unlisted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(unlisted.Close)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, realm := range []string{tokenServer.URL + "/jwt/auth", unlisted.URL + "/token"} {
			w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q`, realm))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	trusted, err := trustedRealmOrigins([]string{tokenServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	creds, _, err := configureAuth(upstream.Client().Transport, "user", "pass", parseTestURL(t, upstream.URL), trusted)
	if err != nil {
		t.Fatal(err)
	}
	if user, pass := creds.Basic(parseTestURL(t, tokenServer.URL+"/jwt/auth")); user != "user" || pass != "pass" {
		t.Fatal("missing credentials for the configured trusted realm")
	}
	if user, pass := creds.Basic(parseTestURL(t, unlisted.URL+"/token")); user != "" || pass != "" {
		t.Fatal("unexpected credentials for an unlisted realm")
	}
}

func TestTrustedRealmOrigins(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		realm string
		want  string
	}{
		{"host", "https://gitlab.com", "https://gitlab.com"},
		{"trailing slash", "https://gitlab.com/", "https://gitlab.com"},
		{"uppercase", "HTTPS://GitLab.COM", "https://gitlab.com"},
		{"default port", "https://gitlab.com:443", "https://gitlab.com"},
		{"custom port", "https://auth.example.com:5443", "https://auth.example.com:5443"},
		{"internationalized host", "https://bücher.example", "https://xn--bcher-kva.example"},
		{"IPv6", "https://[0:0:0:0:0:0:0:1]", "https://[::1]"},
		{"HTTP", "http://gitlab.com", ""},
		{"no scheme", "gitlab.com", ""},
		{"no host", "https://", ""},
		{"opaque", "https:gitlab.com", ""},
		{"path", "https://gitlab.com/jwt/auth", ""},
		{"query", "https://gitlab.com?x=y", ""},
		{"empty query", "https://gitlab.com?", ""},
		{"fragment", "https://gitlab.com#x", ""},
		{"userinfo", "https://user@gitlab.com", ""},
		{"malformed port", "https://gitlab.com:bad", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := trustedRealmOrigins([]string{tc.realm})
			if tc.want == "" {
				if err == nil {
					t.Fatalf("trusted realm %q accepted as %v", tc.realm, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("trusted realm %q = %v, want %s", tc.realm, got, tc.want)
			}
		})
	}
}

func TestTrustedRealmConfigured(t *testing.T) {
	t.Parallel()

	trusted, err := trustedRealmOrigins([]string{"https://gitlab.com", "https://auth.example.com:5443"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, remote, realm string
		trusted             []string
		want                bool
	}{
		{"listed origin", "https://registry.gitlab.com", "https://gitlab.com/jwt/auth", trusted, true},
		{"listed origin case and default port", "https://registry.gitlab.com", "https://GITLAB.com:443/jwt/auth", trusted, true},
		{"listed origin with port", "https://registry.example.com", "https://auth.example.com:5443/token", trusted, true},
		{"same origin still trusted", "https://registry.gitlab.com", "https://registry.gitlab.com/token", trusted, true},
		{"Docker Hub still trusted", "https://registry-1.docker.io", "https://auth.docker.io/token", trusted, true},
		{"empty list is strict", "https://registry.gitlab.com", "https://gitlab.com/jwt/auth", nil, false},
		{"unlisted origin", "https://registry.gitlab.com", "https://evil.example.net/jwt/auth", trusted, false},
		{"subdomain of listed origin", "https://registry.gitlab.com", "https://sub.gitlab.com/jwt/auth", trusted, false},
		{"listed host with other port", "https://registry.gitlab.com", "https://gitlab.com:8443/jwt/auth", trusted, false},
		{"listed host without its port", "https://registry.example.com", "https://auth.example.com/token", trusted, false},
		{"HTTP realm", "https://registry.gitlab.com", "http://gitlab.com/jwt/auth", trusted, false},
		{"userinfo", "https://registry.gitlab.com", "https://user@gitlab.com/jwt/auth", trusted, false},
		{"HTTP upstream", "http://registry.gitlab.com", "https://gitlab.com/jwt/auth", trusted, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := trustedRealm(parseTestURL(t, tc.remote), tc.trusted, tc.realm) != nil; got != tc.want {
				t.Errorf("trust for %s from %s = %t, want %t", tc.realm, tc.remote, got, tc.want)
			}
		})
	}
}

func TestProxyBearerAuthorizationTrustedRealm(t *testing.T) {
	t.Parallel()

	trusted, err := trustedRealmOrigins([]string{"https://gitlab.com"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://registry.gitlab.com/v2/", nil)
	challenger := &remoteAuthChallenger{
		remoteURL:     *req.URL,
		trustedRealms: trusted,
		cm:            challenge.NewSimpleManager(),
		cs:            userpass{username: "user", password: "pass"},
	}
	resp := &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Header: make(http.Header)}
	// Offer the unlisted realm first so the transport catches a missing challenge filter.
	resp.Header.Add("WWW-Authenticate", `Bearer realm="https://evil.example.net/jwt/auth"`)
	resp.Header.Add("WWW-Authenticate", `Bearer realm="https://gitlab.com/jwt/auth"`)
	if err := challenger.cm.AddResponse(resp); err != nil {
		t.Fatal(err)
	}
	proxy := &proxyingRegistry{authChallenger: challenger}

	calls := 0
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "gitlab.com" || r.URL.Path != "/jwt/auth" {
			t.Fatalf("unexpected token request to %s", r.URL.Redacted())
		}
		if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
			t.Fatal("expected configured credentials at the trusted realm")
		}
		w := httptest.NewRecorder()
		fmt.Fprint(w, `{"token":"ok"}`)
		return w.Result(), nil
	})
	pull := req.Clone(t.Context())
	if err := proxy.upstreamAuthorizer(t.Context(), "group/project", transport).ModifyRequest(pull); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || pull.Header.Get("Authorization") != "Bearer ok" {
		t.Fatalf("got %d token requests and Authorization %q", calls, pull.Header.Get("Authorization"))
	}
}

func TestDiscoveryRedirects(t *testing.T) {
	t.Parallel()

	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("discovery contacted a different authority")
	}))
	t.Cleanup(other.Close)

	for _, tc := range []struct {
		name, location string
		wantErr        bool
	}{
		{"same origin", "/final", false},
		{"different port", other.URL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			mux.Handle("/v2/", http.RedirectHandler(tc.location, http.StatusFound))
			mux.HandleFunc("/final", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			upstream := httptest.NewServer(mux)
			t.Cleanup(upstream.Close)

			remote := parseTestURL(t, upstream.URL)
			_, _, err := configureAuth(http.DefaultTransport, "", "", remote, nil)
			if (err != nil) != tc.wantErr {
				t.Errorf("startup discovery error = %v, want error %t", err, tc.wantErr)
			}
			challenger := &remoteAuthChallenger{remoteURL: *remote, cm: challenge.NewSimpleManager()}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := challenger.tryEstablishChallenges(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled discovery returned %v, want context.Canceled", err)
			}
			if err := challenger.tryEstablishChallenges(t.Context()); (err != nil) != tc.wantErr {
				t.Errorf("runtime discovery error = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}

func TestProxyBearerAuthorization(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "https://registry-1.docker.io/v2/", nil)
	challenger := &remoteAuthChallenger{
		remoteURL: *req.URL,
		cm:        challenge.NewSimpleManager(),
		cs:        userpass{username: "user", password: "pass"},
	}
	resp := &http.Response{Request: req, StatusCode: http.StatusUnauthorized, Header: make(http.Header)}
	// Offer the untrusted realm first so the transport catches a missing challenge filter.
	resp.Header.Add("WWW-Authenticate", `Bearer realm="https://other.docker.io/token"`)
	resp.Header.Add("WWW-Authenticate", `Bearer realm="https://auth.docker.io/token"`)
	if err := challenger.cm.AddResponse(resp); err != nil {
		t.Fatal(err)
	}
	proxy := &proxyingRegistry{authChallenger: challenger}

	for _, tc := range []struct {
		name, location string
		wantRequests   int
		wantToken      bool
	}{
		{"same token authority", "/final", 3, true},
		{"HTTP downgrade", "http://auth.docker.io/final", 2, false},
		{"different port", "https://auth.docker.io:5443/final", 2, false},
		{"subdomain", "https://other.auth.docker.io/final", 2, false},
		{"userinfo", "https://user@auth.docker.io/final", 2, false},
		{"redirect limit", "/hop", 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls > tc.wantRequests || r.URL.Scheme != "https" || r.URL.Host != "auth.docker.io" || r.URL.User != nil {
					t.Fatalf("unexpected token request to %s", r.URL.Redacted())
				}
				if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
					t.Fatalf("expected configured credentials on %s", r.URL.Path)
				}
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/token":
					http.Redirect(w, r, "/hop", http.StatusTemporaryRedirect)
				case "/hop":
					http.Redirect(w, r, tc.location, http.StatusTemporaryRedirect)
				case "/final":
					fmt.Fprint(w, `{"token":"ok"}`)
				default:
					t.Fatalf("unexpected token path %s", r.URL.Path)
				}
				return w.Result(), nil
			})
			pull := req.Clone(t.Context())
			err := proxy.upstreamAuthorizer(t.Context(), "library/test", transport).ModifyRequest(pull)
			if (err == nil) != tc.wantToken || calls != tc.wantRequests {
				t.Fatalf("got %d requests and error %v, want %d requests and success %t", calls, err, tc.wantRequests, tc.wantToken)
			}
			if tc.wantToken && pull.Header.Get("Authorization") != "Bearer ok" {
				t.Fatal("missing token after same-origin redirect")
			}
		})
	}
}

func parseTestURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
