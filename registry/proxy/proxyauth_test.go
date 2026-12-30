package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestConfigureAuthStoresOnlyTrustedRealmCredentials(t *testing.T) {
	t.Parallel()

	const issuer = "https://issuer.example"
	const marker = "sensitive-marker"
	const endpoint = "/" + marker + "/token?tenant=one"
	const unlisted = "https://other.example/token?q=" + marker + "#" + marker
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, realm := range []string{
			"HTTPS://" + r.Host + endpoint,
			"http://" + r.Host + "/token",
			issuer + endpoint,
			unlisted,
			"https://" + marker + "@" + r.Host + endpoint,
			"https://invalid:" + marker,
			"https://*.example/token",
			"https://issuer.example:99999/token",
			"https://issuer.example:/token",
		} {
			w.Header().Add("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q`, realm))
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	challenger := remoteAuthChallenger{
		remoteURL:      *parseTestURL(t, upstream.URL),
		trustedOrigins: map[string]struct{}{issuer: {}},
		transport:      upstream.Client().Transport,
	}
	var logs bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&logs)
	ctx := dcontext.WithLogger(t.Context(), logrus.NewEntry(logger))
	creds, _, err := challenger.configureAuth(ctx, "user", "pass")
	if err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if strings.Contains(got, marker) || !strings.Contains(got, "Discovered token authentication origin: "+issuer) ||
		!strings.Contains(got, "untrusted token realm at https://other.example") || strings.Count(got, "invalid sign-in URL") != 6 {
		t.Fatalf("unexpected discovery logs: %s", got)
	}
	for _, origin := range []string{upstream.URL, issuer} {
		realm := parseTestURL(t, origin+endpoint)
		if user, pass := creds.Basic(realm); user != "user" || pass != "pass" {
			t.Errorf("missing credentials for %s", realm)
		}
	}
	for _, realm := range []string{
		upstream.URL + "/" + marker + "/token", strings.Replace(upstream.URL, "https:", "http:", 1) + "/token",
		issuer + "/other?tenant=one", issuer + "/" + marker + "/token?tenant=two", unlisted,
	} {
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
		{"same fully qualified hostname", "https://registry.example.", "https://registry.example./token", true},
		{"internal double hyphen", "https://ab--cd.internal", "https://ab--cd.internal/token", true},
		{"internationalized host", "https://bücher.example", "https://xn--bcher-kva.example/token", true},
		{"expanded IPv6", "https://[::1]", "https://[0:0:0:0:0:0:0:1]/token", true},
		{"bracketed IPv4", "https://127.0.0.1", "https://[127.0.0.1]/token", false},
		{"sibling host", "https://registry.example.com", "https://auth.example.com/token", false},
		{"configured origin", "https://registry.example", "https://ISSUER.example:443/token?tenant=one", true},
		{"configured origin sibling", "https://registry.example", "https://sub.issuer.example/token", false},
		{"configured origin wrong port", "https://registry.example", "https://issuer.example:5443/token", false},
		{"listed non-default port", "https://registry.example", "https://issuer.example:8443/token", true},
		{"configured origin empty port", "https://registry.example", "https://issuer.example:/token", false},
		{"distinct single labels", "https://registry", "https://auth/token", false},
		{"HTTP upstream", "http://registry.example", "https://registry.example/token", false},
		{"HTTP upstream with listed issuer", "http://registry.example", "https://issuer.example/token", false},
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
			challenger := remoteAuthChallenger{
				remoteURL:      *parseTestURL(t, tc.remote),
				trustedOrigins: map[string]struct{}{"https://issuer.example": {}, "https://issuer.example:8443": {}},
			}
			if _, got := challenger.trustedRealm(tc.realm); got != tc.want {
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
			challenger := &remoteAuthChallenger{remoteURL: *remote, cm: challenge.NewSimpleManager()}
			_, _, err := challenger.configureAuth(t.Context(), "", "")
			if (err != nil) != tc.wantErr {
				t.Errorf("startup discovery error = %v, want error %t", err, tc.wantErr)
			}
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
		remoteURL:      *req.URL,
		trustedOrigins: map[string]struct{}{"https://auth2.example": {}},
		cm:             challenge.NewSimpleManager(),
		cs:             userpass{username: "user", password: "pass"},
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
		{"another trusted origin", "https://auth2.example/final", 2, false},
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

func proxyTestTLS(t *testing.T, upstream *httptest.Server, clientCert bool) configuration.ProxyTLS {
	t.Helper()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(block), 0o600))
	cfg := configuration.ProxyTLS{RootCAs: []string{ca}}
	if !clientCert {
		return cfg
	}

	// Reuse the httptest key pair as the client identity.
	key, err := x509.MarshalPKCS8PrivateKey(upstream.TLS.Certificates[0].PrivateKey)
	require.NoError(t, err)
	cfg.Certificate = ca
	cfg.Key = filepath.Join(dir, "client.key")
	block = &pem.Block{Type: "PRIVATE KEY", Bytes: key}
	require.NoError(t, os.WriteFile(cfg.Key, pem.EncodeToMemory(block), 0o600))
	return cfg
}

func TestProxyTrustedRealmPull(t *testing.T) {
	const manifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[]}`
	dgst := digest.FromString(manifest)
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		listed      bool
		credentials userpass
		helper      string
		sameOrigin  bool
		clientCert  bool
		skipVerify  bool
	}{
		{name: "default", credentials: userpass{"user", "pass"}},
		{name: "configured", listed: true, credentials: userpass{"user", "pass"}},
		{name: "anonymous", listed: true},
		{name: "credential helper", listed: true, helper: testBinary},
		{name: "registry issues token over mTLS", sameOrigin: true, clientCert: true},
		{name: "separate token issuer", listed: true, clientCert: true},
		{name: "skip verification", sameOrigin: true, skipVerify: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tokenRequests atomic.Int32
			issueToken := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tokenRequests.Add(1)
				if !tc.sameOrigin && len(r.TLS.PeerCertificates) != 0 {
					t.Error("unexpected registry client certificate at token issuer")
				}
				if r.URL.Path != "/token" || r.URL.Query().Get("service") != "registry" || r.URL.Query().Get("scope") != "repository:team/image:pull" {
					t.Error("incorrect token endpoint or scope")
				}
				user, pass, ok := r.BasicAuth()
				want := tc.credentials
				if tc.helper != "" {
					want = userpass{"helper", r.Host}
				}
				if user != want.username || pass != want.password || ok != (want.username != "") {
					t.Error("incorrect issuer credentials")
				}
				fmt.Fprint(w, `{"token":"pull-token"}`)
			})
			issuer := httptest.NewUnstartedServer(issueToken)
			issuer.TLS = &tls.Config{ClientAuth: tls.RequestClientCert}
			issuer.StartTLS()
			t.Cleanup(issuer.Close)
			upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/":
					realm := issuer.URL
					if tc.sameOrigin {
						realm = "https://" + r.Host
					}
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry"`, realm))
					w.WriteHeader(http.StatusUnauthorized)
				case "/token":
					issueToken.ServeHTTP(w, r)
				case "/v2/team/image/manifests/" + dgst.String():
					if r.Header.Get("Authorization") != "Bearer pull-token" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", v1.MediaTypeImageIndex)
					fmt.Fprint(w, manifest)
				default:
					http.NotFound(w, r)
				}
			}))
			if tc.clientCert {
				upstream.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
			}
			upstream.StartTLS()
			t.Cleanup(upstream.Close)

			cfg := configuration.Proxy{
				RemoteURL: upstream.URL,
				Username:  tc.credentials.username,
				Password:  tc.credentials.password,
				TTL:       new(time.Duration),
			}
			if tc.skipVerify {
				cfg.TLS.InsecureSkipVerify = true
			} else {
				cfg.TLS = proxyTestTLS(t, upstream, tc.clientCert)
			}
			if tc.listed {
				cfg.TrustedRealms = []string{issuer.URL}
			}
			if tc.helper != "" {
				cfg.Exec = &configuration.ExecConfig{Command: tc.helper}
			}
			ctx := t.Context()
			driver := inmemory.New()
			local, err := storage.NewRegistry(ctx, driver)
			if err != nil {
				t.Fatal(err)
			}
			cache, err := NewRegistryPullThroughCache(ctx, local, driver, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { require.NoError(t, cache.(Closer).Close()) })
			// Trust the test issuer independently of the registry's TLS settings.
			cache.(*proxyingRegistry).upstream.base = issuer.Client().Transport
			name, err := reference.WithName("team/image")
			if err != nil {
				t.Fatal(err)
			}
			repo, err := cache.Repository(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			manifests, err := repo.Manifests(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, err := manifests.Get(ctx, dgst)
			if !tc.listed && !tc.sameOrigin {
				if err == nil || tokenRequests.Load() != 0 {
					t.Fatalf("unlisted issuer: pull error %v, token requests %d", err, tokenRequests.Load())
				}
				return
			}
			if err != nil || tokenRequests.Load() != 1 {
				t.Fatalf("listed issuer: pull error %v, token requests %d", err, tokenRequests.Load())
			}
			_, payload, err := got.Payload()
			if err != nil || string(payload) != manifest {
				t.Fatalf("unexpected manifest payload %q, error %v", payload, err)
			}
		})
	}
}

func TestRejectInvalidRealmBeforeProxyStartup(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted upstream before validating all trusted realms")
	}))
	t.Cleanup(upstream.Close)
	cfg := configuration.Proxy{RemoteURL: upstream.URL, TrustedRealms: []string{"https://issuer.example", "https://other.example/token"}}
	_, err := NewRegistryPullThroughCache(t.Context(), nil, nil, cfg)
	if err == nil || !strings.Contains(err.Error(), "proxy.trustedrealms[1]") {
		t.Fatalf("expected realm configuration error, got %v", err)
	}
}
