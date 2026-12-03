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

	creds, _, err := configureAuth(upstream.Client().Transport, "user", "pass", parseTestURL(t, upstream.URL))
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
			if got := trustedRealm(parseTestURL(t, tc.remote), tc.realm) != nil; got != tc.want {
				t.Errorf("trust for %s from %s = %t, want %t", tc.realm, tc.remote, got, tc.want)
			}
		})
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
			_, _, err := configureAuth(http.DefaultTransport, "", "", remote)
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
