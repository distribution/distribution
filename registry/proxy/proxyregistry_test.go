package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/stretchr/testify/require"
)

func TestProxyExpiryRequiresLocalStorage(t *testing.T) {
	ctx := t.Context()
	d := inmemory.New()
	local, err := storage.NewRegistry(ctx, d, storage.EnableDelete)
	require.NoError(t, err)
	wrapped := struct{ distribution.Namespace }{local}
	cfg := configuration.Proxy{RemoteURL: "https://upstream.example.org"}
	_, err = NewRegistryPullThroughCache(ctx, wrapped, d, cfg, nil)
	require.ErrorContains(t, err, "proxy.WithCache")
}

func TestProxyingRegistryCloseWithoutScheduler(t *testing.T) {
	pr := &proxyingRegistry{
		scheduler: nil,
	}

	// verify that `Close()` does not panic when the scheduler is nil
	err := pr.Close()
	if err != nil {
		t.Fatalf("Close() returned unexpected error: %v", err)
	}
}

func TestNewProxyTransport(t *testing.T) {
	remote := parseTestURL(t, "https://example.com")
	tr, err := newProxyTransport(configuration.ProxyTLS{}, remote, nil)
	require.NoError(t, err)
	require.Nil(t, tr.registryTLS)

	cfg := configuration.ProxyTLS{InsecureSkipVerify: true}
	for _, raw := range []string{"http://example.com", "https://"} {
		_, err = newProxyTransport(cfg, parseTestURL(t, raw), nil)
		require.ErrorContains(t, err, "HTTPS")
	}

	tr, err = newProxyTransport(cfg, remote, nil)
	require.NoError(t, err)
	base := http.DefaultTransport.(*http.Transport)
	require.NotSame(t, base, tr.registryTLS)
	require.NotNil(t, tr.registryTLS.Proxy)
	require.Equal(t, base.TLSHandshakeTimeout, tr.registryTLS.TLSHandshakeTimeout)
	require.Equal(t, base.IdleConnTimeout, tr.registryTLS.IdleConnTimeout)

	missing := filepath.Join(t.TempDir(), "missing.pem")
	for _, cfg := range []configuration.ProxyTLS{
		{Certificate: missing},
		{Key: missing},
	} {
		_, err := newProxyTransport(cfg, remote, nil)
		require.ErrorContains(t, err, "provided together")
	}
	for _, cfg := range []configuration.ProxyTLS{
		{Certificate: missing, Key: missing},
		{RootCAs: []string{missing}},
	} {
		_, err := newProxyTransport(cfg, remote, nil)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
}

func TestProxyTLSRedirect(t *testing.T) {
	remote := parseTestURL(t, "https://registry.example")
	trusted := map[string]struct{}{"https://registry.example:8443": {}}
	tr, err := newProxyTransport(configuration.ProxyTLS{InsecureSkipVerify: true}, remote, trusted)
	require.NoError(t, err)
	defer tr.CloseIdleConnections()

	for _, target := range []string{"https://registry.example:443", "https://registry.example:8443", "https://cdn.example"} {
		req := httptest.NewRequest(http.MethodGet, target+"/blob", nil)
		route, err := tr.transportFor(req)
		require.NoError(t, err)
		cfg := route.(*http.Transport).TLSClientConfig
		require.Equal(t, target == "https://registry.example:443", cfg != nil && cfg.InsecureSkipVerify, target)
	}
}
