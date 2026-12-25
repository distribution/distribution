package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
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

func TestProxySharedBlobTTLExpiration(t *testing.T) {
	rootDir := t.TempDir()
	payload := []byte("shared-blob-payload-across-repositories")
	dgst := digest.FromBytes(payload)

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var upstreamGets atomic.Int32
		tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v2/":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Docker-Distribution-Api-Version": []string{"registry/2.0"}},
					Body:       http.NoBody,
					Request:    r,
				}, nil
			case "/v2/repo-a/blobs/" + dgst.String(), "/v2/repo-b/blobs/" + dgst.String():
				hdr := http.Header{
					"Content-Length":        []string{strconv.Itoa(len(payload))},
					"Content-Type":          []string{"application/octet-stream"},
					"Docker-Content-Digest": []string{dgst.String()},
				}
				if r.Method == http.MethodHead {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     hdr,
						Body:       http.NoBody,
						Request:    r,
					}, nil
				}
				upstreamGets.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(payload)),
					Request:    r,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("not found")),
					Request:    r,
				}, nil
			}
		})

		localDriver, err := filesystem.FromParameters(map[string]any{
			"rootdirectory": rootDir,
		})
		if err != nil {
			t.Fatalf("create filesystem driver: %v", err)
		}

		localRegistry, err := storage.NewRegistry(
			ctx,
			localDriver,
			storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)),
			storage.EnableDelete,
			storage.DisableDigestResumption,
		)
		if err != nil {
			t.Fatalf("create local registry: %v", err)
		}

		ttl := 20 * time.Second
		proxyReg, err := newRegistryPullThroughCache(
			ctx,
			localRegistry,
			localDriver,
			configuration.Proxy{
				RemoteURL: "https://upstream.example",
				TTL:       &ttl,
			},
			tr,
		)
		if err != nil {
			t.Fatalf("create proxy registry: %v", err)
		}
		defer func() {
			if err := proxyReg.(Closer).Close(); err != nil {
				t.Fatalf("close proxy registry: %v", err)
			}
		}()

		serve := func(repoName string) *httptest.ResponseRecorder {
			t.Helper()
			named, err := reference.WithName(repoName)
			if err != nil {
				t.Fatalf("parse repo name %q: %v", repoName, err)
			}
			repo, err := proxyReg.Repository(ctx, named)
			if err != nil {
				t.Fatalf("Repository(%q): %v", repoName, err)
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v2/"+repoName+"/blobs/"+dgst.String(), nil)
			if err := repo.Blobs(ctx).ServeBlob(ctx, w, req, dgst); err != nil {
				t.Fatalf("ServeBlob(%q): %v", repoName, err)
			}
			return w
		}

		// t = 0s: repo-a pulls the blob from upstream.
		if w := serve("repo-a"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), payload) {
			t.Fatalf("repo-a initial pull: status=%d body=%q", w.Code, w.Body.Bytes())
		}
		if got := upstreamGets.Load(); got != 1 {
			t.Fatalf("upstream GETs after repo-a pull = %d, want 1", got)
		}

		// t = 8s: repo-b pulls the same blob before repo-a expires.
		time.Sleep(8 * time.Second)
		synctest.Wait()
		if w := serve("repo-b"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), payload) {
			t.Fatalf("repo-b initial pull: status=%d body=%q", w.Code, w.Body.Bytes())
		}
		if got := upstreamGets.Load(); got != 2 {
			t.Fatalf("upstream GETs after repo-b pull = %d, want 2", got)
		}

		// t = 24s: repo-a expired at t=20s, while repo-b's TTL (t=28s) is still active.
		time.Sleep(16 * time.Second)
		synctest.Wait()

		// repo-b must still serve the cached blob cleanly without failing or hitting upstream.
		if w := serve("repo-b"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), payload) {
			t.Fatalf("repo-b pull after repo-a expiry: status=%d body=%q", w.Code, w.Body.Bytes())
		}
		if got := upstreamGets.Load(); got != 2 {
			t.Fatalf("upstream GETs while repo-b cache still valid = %d, want 2", got)
		}

		// t = 30s: once repo-b also expires, shared blob data must be removed cleanly.
		time.Sleep(6 * time.Second)
		synctest.Wait()

		blobDataPath := path.Join("/docker/registry/v2/blobs", dgst.Algorithm().String(), dgst.Hex()[:2], dgst.Hex(), "data")
		if _, err := localDriver.Stat(ctx, blobDataPath); !errors.As(err, new(driver.PathNotFoundError)) {
			t.Fatalf("expected shared blob data %q to be deleted after final repo expiry, got err=%v", blobDataPath, err)
		}

		// Pulling again through repo-b after full expiry re-fetches from upstream.
		if w := serve("repo-b"); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), payload) {
			t.Fatalf("repo-b pull after full expiry: status=%d body=%q", w.Code, w.Body.Bytes())
		}
		if got := upstreamGets.Load(); got != 3 {
			t.Fatalf("upstream GETs after full expiry = %d, want 3", got)
		}
	})
}
