package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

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

func TestProxySharedBlobTTLExpiration(t *testing.T) {
	payload := []byte("shared-blob-payload")
	dgst := digest.FromBytes(payload)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var upstreamGets atomic.Int32
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/v2/" && !strings.HasSuffix(r.URL.Path, "/blobs/"+dgst.String()) {
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
			}
			hdr := http.Header{
				"Docker-Distribution-Api-Version": {"registry/2.0"},
				"Content-Length":                  {strconv.Itoa(len(payload))},
				"Content-Type":                    {"application/octet-stream"},
				"Docker-Content-Digest":           {dgst.String()},
			}
			var body io.ReadCloser = http.NoBody
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+dgst.String()) {
				upstreamGets.Add(1)
				body = io.NopCloser(bytes.NewReader(payload))
			}
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: body, Request: r}, nil
		})

		localDriver, err := filesystem.FromParameters(map[string]any{"rootdirectory": t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		localRegistry, err := storage.NewRegistry(
			ctx, localDriver,
			storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)),
			storage.EnableDelete,
			storage.DisableDigestResumption,
		)
		if err != nil {
			t.Fatal(err)
		}
		// The constructor already contacts upstream, so tr must be in place first.
		defaultTransport := http.DefaultTransport
		http.DefaultTransport = tr
		t.Cleanup(func() { http.DefaultTransport = defaultTransport })
		ttl := 20 * time.Second
		proxyReg, err := NewRegistryPullThroughCache(ctx, localRegistry, localDriver, configuration.Proxy{
			RemoteURL: "https://upstream.example",
			TTL:       &ttl,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxyReg.(Closer).Close() }()

		pull := func(repoName string) {
			t.Helper()
			named, err := reference.WithName(repoName)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := proxyReg.Repository(ctx, named)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v2/"+repoName+"/blobs/"+dgst.String(), nil)
			if err := repo.Blobs(ctx).ServeBlob(ctx, w, req, dgst); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), payload) {
				t.Fatalf("ServeBlob(%q): status=%d body=%q", repoName, w.Code, w.Body.Bytes())
			}
		}

		pull("repo-a") // t=0s: TTL=20s
		time.Sleep(8 * time.Second)
		synctest.Wait()
		pull("repo-b") // t=8s: TTL=28s

		// t=24s: repo-a expired, repo-b must still serve locally without hitting upstream.
		time.Sleep(16 * time.Second)
		synctest.Wait()
		pull("repo-b")
		if got := upstreamGets.Load(); got != 2 {
			t.Fatalf("upstream GETs while repo-b valid = %d, want 2", got)
		}

		// t=30s: repo-b also expired, shared blob data removed, next pull re-fetches.
		time.Sleep(6 * time.Second)
		synctest.Wait()
		blobDataPath := path.Join("/docker/registry/v2/blobs", dgst.Algorithm().String(), dgst.Hex()[:2], dgst.Hex(), "data")
		if _, err := localDriver.Stat(ctx, blobDataPath); !errors.As(err, new(driver.PathNotFoundError)) {
			t.Fatalf("expected blob data removed after final expiry, got err=%v", err)
		}
		pull("repo-b")
		if got := upstreamGets.Load(); got != 3 {
			t.Fatalf("upstream GETs after full expiry = %d, want 3", got)
		}
	})
}
