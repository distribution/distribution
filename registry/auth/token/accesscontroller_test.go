package token

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/require"
)

func TestBuildAutoRedirectURL(t *testing.T) {
	cases := []struct {
		name             string
		reqGetter        func() *http.Request
		autoRedirectPath string
		expectedURL      string
	}{{
		name: "http",
		reqGetter: func() *http.Request {
			req := httptest.NewRequest("GET", "http://example.com/", nil)
			return req
		},
		autoRedirectPath: "/auth",
		expectedURL:      "https://example.com/auth",
	}, {
		name: "x-forwarded",
		reqGetter: func() *http.Request {
			req := httptest.NewRequest("GET", "http://example.com/", nil)
			req.Header.Set("X-Forwarded-Proto", "http")
			return req
		},
		autoRedirectPath: "/auth/token",
		expectedURL:      "http://example.com/auth/token",
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.reqGetter()
			result := buildAutoRedirectURL(req, tc.autoRedirectPath)
			if result != tc.expectedURL {
				t.Errorf("expected %s, got %s", tc.expectedURL, result)
			}
		})
	}
}

func TestCheckOptions(t *testing.T) {
	realm := "https://auth.example.com/token/"
	issuer := "test-issuer.example.com"
	service := "test-service.example.com"

	options := map[string]any{
		"realm":            realm,
		"issuer":           issuer,
		"service":          service,
		"rootcertbundle":   "",
		"autoredirect":     true,
		"autoredirectpath": "/auth",
	}

	ta, err := checkOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	if ta.autoRedirect != true {
		t.Fatal("autoredirect should be true")
	}
	if ta.autoRedirectPath != "/auth" {
		t.Fatal("autoredirectpath should be /auth")
	}

	options = map[string]any{
		"realm":                        realm,
		"issuer":                       issuer,
		"service":                      service,
		"rootcertbundle":               "",
		"autoredirect":                 true,
		"autoredirectforcetlsdisabled": true,
	}

	ta, err = checkOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	if ta.autoRedirect != true {
		t.Fatal("autoredirect should be true")
	}
	if ta.autoRedirectPath != "/auth/token" {
		t.Fatal("autoredirectpath should be /auth/token")
	}
	require.Equal(t, time.Hour, ta.jwksRefreshInterval)
	for _, v := range []any{-1, "-1m", "invalid"} {
		options["jwksrefreshinterval"] = v
		_, err := checkOptions(options)
		require.Error(t, err)
	}
}

func TestRemoteJWKSLimits(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "http://"+r.Host+"/keys", http.StatusFound)
		case "/large":
			w.Header().Set("Content-Encoding", "gzip")
			body := gzip.NewWriter(w)
			defer body.Close()
			body.Write([]byte(`{"keys":[]}` + strings.Repeat(" ", maxJWKSSize)))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	client := server.Client()
	client.CheckRedirect = checkJWKSRedirect
	for path, want := range map[string]string{
		"/redirect": "refusing insecure JWKS redirect",
		"/large":    "JWKS response exceeds",
		"/error":    "503",
	} {
		ac := accessController{jwks: server.URL + path, jwksClient: client, jwksCtx: t.Context()}
		_, err := ac.loadJWKS()
		require.ErrorContains(t, err, want)
	}
}

// An in-process transport lets synctest observe when all callers are blocked.
type jwksHandler http.HandlerFunc

func (h jwksHandler) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, req)
	return w.Result(), nil
}

func TestRemoteJWKS(t *testing.T) {
	keys, err := makeRootKeys(2)
	require.NoError(t, err)
	old := jose.JSONWebKey{Key: keys[0], KeyID: "old"}
	next := jose.JSONWebKey{Key: keys[1], KeyID: "next"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{old.Public()}})
	}))
	defer server.Close()

	synctest.Test(t, func(t *testing.T) {
		controller, err := newAccessController(map[string]any{
			"realm": "auth", "issuer": "issuer", "service": "registry",
			"jwks": server.URL, "jwksrefreshinterval": 0,
		})
		require.NoError(t, err)
		ac := controller.(*accessController)
		defer ac.Close()

		release := make(chan struct{})
		var calls int
		ac.jwksClient.Transport = jwksHandler(func(w http.ResponseWriter, r *http.Request) {
			calls++
			select {
			case <-release:
				json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{next.Public()}})
			case <-r.Context().Done():
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		})

		request := func(key *jose.JSONWebKey) *http.Request {
			signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
			require.NoError(t, err)
			raw, err := jwt.Signed(signer).Claims(ClaimSet{
				Issuer: "issuer", Audience: []string{"registry"}, Expiration: time.Now().Add(time.Minute).Unix(),
			}).Serialize()
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+raw)
			return req
		}
		req, known := request(&next), request(&old)
		results := make(chan error, 2)
		authorize := func(r *http.Request) {
			_, err := ac.Authorized(r)
			results <- err
		}

		ctx, cancel := context.WithCancel(t.Context())
		go authorize(req.WithContext(ctx))
		synctest.Wait()
		require.Equal(t, 1, calls)
		cancel()
		require.Error(t, <-results)

		// Both followers must wait for the same fetch. Known keys remain usable.
		go authorize(req)
		go authorize(req)
		synctest.Wait()
		require.Empty(t, results)
		_, err = ac.Authorized(known)
		require.NoError(t, err)
		close(release)
		require.NoError(t, <-results)
		require.NoError(t, <-results)
		_, err = ac.Authorized(known)
		require.Error(t, err)
		require.Equal(t, 1, calls)

		// A canceled caller cannot consume the next refresh opportunity.
		time.Sleep(30 * time.Second)
		_, err = ac.Authorized(known.WithContext(ctx))
		require.Error(t, err)
		synctest.Wait()
		require.Equal(t, 1, calls)

		release = make(chan struct{})
		go authorize(known)
		synctest.Wait()
		require.Equal(t, 2, calls)
		require.NoError(t, ac.Close())
		require.Error(t, <-results)
	})
}

func TestJWKSRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys, err := makeRootKeys(3)
		require.NoError(t, err)
		path := writeTempJWKS(t, keys[1:2])
		controller, err := newAccessController(map[string]any{
			"realm": "auth", "issuer": "issuer", "service": "registry",
			"rootcertbundle": writeTempRootCerts(t, keys[:1]),
			"jwks":           path, "jwksrefreshinterval": "1m",
		})
		require.NoError(t, err)
		ac := controller.(*accessController)
		defer ac.Close()
		initial := ac.keys()
		require.Len(t, initial, 2)

		// A failed refresh keeps the old keys and starts the cooldown.
		key := jose.JSONWebKey{Key: keys[2], KeyID: "rotated"}
		token, err := makeTestToken(&key, "issuer", "registry", nil, time.Now(), time.Now().Add(time.Hour))
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+token.Raw)
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
		_, err = ac.Authorized(req)
		require.Error(t, err)
		require.Equal(t, initial, ac.keys())

		// The new key becomes usable before the first scheduled refresh.
		data, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key.Public()}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		time.Sleep(29 * time.Second)
		_, err = ac.Authorized(req)
		require.Error(t, err)
		time.Sleep(time.Second)
		_, err = ac.Authorized(req)
		require.NoError(t, err)

		// Only an explicit empty array revokes the JWKS keys.
		for _, invalid := range []string{"null", `{"keys":null}`} {
			require.NoError(t, os.WriteFile(path, []byte(invalid), 0o600))
			time.Sleep(time.Minute)
			synctest.Wait()
			require.Contains(t, ac.keys(), key.KeyID)
		}
		require.NoError(t, os.WriteFile(path, []byte(`{"keys":[]}`), 0o600))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Len(t, ac.keys(), 1)
		require.Contains(t, ac.keys(), GetJWKThumbprint(keys[0].Public()))

		// After shutdown, neither a tick nor an unknown key can reload the file.
		require.NoError(t, ac.Close())
		require.NoError(t, os.WriteFile(path, data, 0o600))
		time.Sleep(time.Minute)
		_, err = ac.Authorized(req)
		require.Error(t, err)
	})
}
