package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	rediscache "github.com/distribution/distribution/v3/registry/storage/cache/redis"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/redis/go-redis/v9"
)

// A real upstream client with an in-process transport lets us advance both
// expiry and the periodic save deterministically under synctest.
type expiryMirror struct {
	t         *testing.T
	driver    driver.StorageDriver
	local     distribution.Namespace
	proxy     distribution.Namespace
	store     storage.Cache
	data      []byte
	mediaType string
	dgst      digest.Digest
	offline   bool
}

func newExpiryMirror(t *testing.T, d driver.StorageDriver, provider cache.BlobDescriptorCacheProvider) *expiryMirror {
	t.Helper()
	index, err := ocischema.FromDescriptors(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	mt, data, err := index.Payload()
	if err != nil {
		t.Fatal(err)
	}
	opts := []storage.RegistryOption{storage.EnableDelete, storage.EnableRedirect}
	if provider != nil {
		opts = append(opts, storage.BlobDescriptorCacheProvider(provider))
	}
	local, err := storage.NewRegistry(t.Context(), d, opts...)
	if err != nil {
		t.Fatal(err)
	}
	m := &expiryMirror{
		t: t, driver: d, local: local, store: storage.CacheFor(local),
		data: data, mediaType: mt, dgst: digest.FromBytes(data),
	}
	m.start()
	t.Cleanup(m.stop)
	return m
}

func (m *expiryMirror) start() {
	m.t.Helper()
	ttl := 10 * time.Second
	cfg := configuration.Proxy{RemoteURL: "https://upstream.example.org", TTL: &ttl}
	// Model middleware which only exposes the public namespace interface.
	wrapped := struct{ distribution.Namespace }{m.local}
	// Authentication makes the first upstream request during construction.
	upstream := func(o *options) { o.upstream.base = roundTripFunc(m.serve) }
	ns, err := NewRegistryPullThroughCache(m.t.Context(), wrapped, m.driver, cfg, WithCache(m.store), upstream)
	if err != nil {
		m.t.Fatal(err)
	}
	m.proxy = ns
	synctest.Wait()
}

func (m *expiryMirror) stop() {
	if m.proxy != nil {
		if err := m.proxy.(Closer).Close(); err != nil {
			m.t.Error(err)
		}
		m.proxy = nil
	}
}

func (m *expiryMirror) serve(r *http.Request) (*http.Response, error) {
	if m.offline {
		return nil, fmt.Errorf("unexpected upstream request: %s", r.URL)
	}
	w := httptest.NewRecorder()
	if r.URL.Path != "/v2/" {
		mt := "application/octet-stream"
		if strings.Contains(r.URL.Path, "/manifests/") {
			mt = m.mediaType
		}
		w.Header().Set("Content-Type", mt)
		w.Header().Set("Docker-Content-Digest", m.dgst.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(m.data)))
		if r.Method == http.MethodGet {
			w.Write(m.data)
		}
	}
	resp := w.Result()
	resp.Request = r
	return resp, nil
}

func (m *expiryMirror) repo(name string) distribution.Repository {
	m.t.Helper()
	ref, err := reference.WithName(name)
	if err != nil {
		m.t.Fatal(err)
	}
	repo, err := m.proxy.Repository(m.t.Context(), ref)
	if err != nil {
		m.t.Fatal(err)
	}
	return repo
}

func (m *expiryMirror) read(link storage.CacheLink, direct bool) {
	m.t.Helper()
	ctx := m.t.Context()
	repo := m.repo(link.Repository)
	var data []byte
	var err error
	if link.Manifest {
		ms, e := repo.Manifests(ctx)
		if e != nil {
			m.t.Fatal(e)
		}
		manifest, e := ms.Get(ctx, link.Digest)
		if e != nil {
			m.t.Fatal(e)
		}
		_, data, err = manifest.Payload()
	} else if direct {
		data, err = repo.Blobs(ctx).Get(ctx, link.Digest)
	} else {
		blobs := repo.Blobs(ctx)
		desc, e := blobs.Stat(ctx, link.Digest)
		if e != nil {
			m.t.Fatal(e)
		}
		w := httptest.NewRecorder()
		err = blobs.ServeBlob(ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), desc.Digest)
		if w.Code != http.StatusOK {
			m.t.Fatalf("status %d", w.Code)
		}
		data = w.Body.Bytes()
	}
	if err != nil || !bytes.Equal(m.data, data) {
		m.t.Fatalf("reading %+v: %d bytes, %v", link, len(data), err)
	}
}

func (m *expiryMirror) checkLink(link storage.CacheLink, want bool) {
	m.t.Helper()
	got, err := m.store.Resolve(m.t.Context(), link)
	if err != nil || (got != "") != want || (want && got != link.Digest) {
		m.t.Fatalf("link %+v: got %q, %v, want present=%t", link, got, err, want)
	}
}

func (m *expiryMirror) checkData(want bool) {
	m.t.Helper()
	_, err := m.store.Stat(m.t.Context(), m.dgst)
	if want && err != nil || !want && !errors.Is(err, distribution.ErrBlobUnknown) {
		m.t.Fatalf("data %s: %v, want present=%t", m.dgst, err, want)
	}
}

func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func expiryDescriptors(t *testing.T, server *miniredis.Miniredis, backend string) cache.BlobDescriptorCacheProvider {
	t.Helper()
	switch backend {
	case "memory":
		return memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)
	case "redis":
		// Establish the connection before synctest starts. Keep client
		// maintenance and idle timeouts independent of the fake clock.
		client := redis.NewClient(&redis.Options{Addr: server.Addr(), Protocol: 2, ConnMaxIdleTime: -1})
		t.Cleanup(func() { client.Close() })
		if err := client.Ping(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
		return rediscache.NewRedisBlobDescriptorCacheProvider(client)
	default:
		return nil
	}
}

func TestProxySharedBlobExpiry(t *testing.T) {
	server := miniredis.RunT(t)
	layerA := storage.CacheLink{Repository: "org/a"}
	layerB := storage.CacheLink{Repository: "org/a/nested"}
	revisionA := storage.CacheLink{Repository: layerA.Repository, Manifest: true}
	revisionB := storage.CacheLink{Repository: layerB.Repository, Manifest: true}
	for _, backend := range []string{"uncached", "memory", "redis"} {
		for _, tc := range []struct {
			name          string
			first, second storage.CacheLink
			direct        bool
		}{
			{"shared layer", layerA, layerB, false},
			{"direct Get", layerA, layerB, true},
			{"shared layer and revision", layerA, revisionB, false},
			{"same repository layer first", layerA, revisionA, false},
			{"same repository revision first", revisionA, layerA, false},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				server.FlushAll()
				provider := expiryDescriptors(t, server, backend)
				synctest.Test(t, func(t *testing.T) {
					m := newExpiryMirror(t, inmemory.New(), provider)
					a, b := tc.first, tc.second
					a.Digest, b.Digest = m.dgst, m.dgst
					m.read(a, false)
					advance(5 * time.Second)
					m.read(b, tc.direct)
					m.checkLink(a, true)
					m.checkLink(b, true)
					m.stop()
					m.start()
					m.offline = true
					advance(5 * time.Second)
					m.checkLink(a, false)
					m.checkLink(b, true)
					m.read(b, false)
					advance(5 * time.Second)
					m.checkLink(b, false)
					m.checkData(false)
					if provider != nil {
						if _, err := provider.Stat(t.Context(), m.dgst); !errors.Is(err, distribution.ErrBlobUnknown) {
							t.Fatalf("global descriptor survived final expiry: %v", err)
						}
					}
				})
			})
		}
	}
}

func TestProxyExpiryMissingState(t *testing.T) {
	server := miniredis.RunT(t)
	for _, backend := range []string{"uncached", "memory", "redis"} {
		for _, scenario := range []string{"read before expiry", "read after expiry", "missing data", "missing manifest data"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				server.FlushAll()
				provider := expiryDescriptors(t, server, backend)
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					d := inmemory.New()
					m := newExpiryMirror(t, d, provider)
					a := storage.CacheLink{Repository: "org/a", Digest: m.dgst}
					b := storage.CacheLink{Repository: "org/b", Digest: m.dgst, Manifest: scenario == "missing manifest data"}
					m.read(a, false)
					advance(5 * time.Second)
					// Lose the last write to the schedule, as on an abrupt stop.
					const schedule = "/scheduler-state-v2.json"
					saved, err := d.GetContent(ctx, schedule)
					if err != nil {
						t.Fatal(err)
					}
					m.read(b, false)
					m.stop()
					switch scenario {
					case "read before expiry", "read after expiry":
						if err := d.PutContent(ctx, schedule, saved); err != nil {
							t.Fatal(err)
						}
					default:
						// Reproduce old caches with live links and stale descriptors.
						if err := storage.NewVacuum(ctx, d).RemoveBlob(m.dgst.String()); err != nil {
							t.Fatal(err)
						}
					}
					m.start()
					switch scenario {
					case "read before expiry":
						m.offline = true
						m.read(b, false)
						advance(5 * time.Second)
						m.checkLink(a, false)
					case "read after expiry":
						advance(5 * time.Second)
						m.checkLink(a, false)
						m.checkLink(b, true)
						m.checkData(false)
					}
					m.read(b, false)
					m.offline = true
					m.read(b, false)
					m.checkData(true)
					if scenario == "read before expiry" {
						advance(5 * time.Second)
					} else {
						advance(10 * time.Second)
					}
					m.checkLink(b, false)
					m.checkData(false)
				})
			})
		}
	}
}

func TestProxyExpiryStaleAlias(t *testing.T) {
	server := miniredis.RunT(t)
	for _, backend := range []string{"memory", "redis"} {
		for _, legacy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy=%t", backend, legacy), func(t *testing.T) {
				server.FlushAll()
				provider := expiryDescriptors(t, server, backend)
				synctest.Test(t, func(t *testing.T) {
					ctx := t.Context()
					d := inmemory.New()
					m := newExpiryMirror(t, d, provider)
					canonical := m.dgst
					native := digest.SHA512.FromBytes(m.data)
					link := storage.CacheLink{Repository: "org/a", Digest: native}
					stale := canonical
					if legacy {
						stale = native
						m.read(storage.CacheLink{Repository: "org/b", Digest: canonical}, false)
						p := "/docker/registry/v2/repositories/org/a/_layers/sha512/" + native.Encoded() + "/link"
						if err := d.PutContent(ctx, p, []byte(canonical)); err != nil {
							t.Fatal(err)
						}
						// Without expiry the handler still needs the alias to
						// serve the blob through this repository's only link.
						blobs := m.repo(link.Repository).Blobs(ctx).(*proxyBlobStore)
						blobs.scheduler = nil
						if desc, err := blobs.Stat(ctx, native); err != nil || desc.Digest != native {
							t.Fatalf("alias with expiry disabled: %s, %v", desc.Digest, err)
						}
					} else {
						m.dgst = native
						m.read(link, false)
					}
					m.stop()
					// Another repository can have a different target for
					// the same SHA-512 digest in the descriptor cache.
					scoped, err := provider.RepositoryScoped(link.Repository)
					if err != nil {
						t.Fatal(err)
					}
					desc := v1.Descriptor{Digest: stale, Size: int64(len(m.data)), MediaType: "application/octet-stream"}
					if err := scoped.SetDescriptor(ctx, native, desc); err != nil {
						t.Fatal(err)
					}
					m.start()
					m.offline = true
					m.read(link, false)
					m.read(link, true)
					advance(10 * time.Second)
					m.checkLink(link, false)
					m.checkData(false)
				})
			})
		}
	}
}

func TestProxyManifestExistsWithStaleAlias(t *testing.T) {
	server := miniredis.RunT(t)
	provider := expiryDescriptors(t, server, "redis")
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		m := newExpiryMirror(t, inmemory.New(), provider)
		canonical := m.dgst
		m.dgst = digest.SHA512.FromBytes(m.data)
		link := storage.CacheLink{Repository: "org/a", Digest: m.dgst, Manifest: true}
		m.read(link, false)
		m.offline = true

		// Only another repository's global alias mapping remains in Redis.
		server.FlushAll()
		desc := v1.Descriptor{Digest: canonical, Size: int64(len(m.data)), MediaType: m.mediaType}
		if err := provider.SetDescriptor(ctx, link.Digest, desc); err != nil {
			t.Fatal(err)
		}
		ms, err := m.repo(link.Repository).Manifests(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := ms.Exists(ctx, link.Digest); err != nil || !ok {
			t.Fatalf("native manifest exists: %t, %v", ok, err)
		}
		scoped, err := provider.RepositoryScoped(link.Repository)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scoped.Stat(ctx, canonical); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("Exists added an unrelated digest to the repository: %v", err)
		}
	})
}

func TestProxyExpiryFilesystem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := filesystem.New(filesystem.DriverParameters{RootDirectory: t.TempDir(), MaxThreads: 10})
		m := newExpiryMirror(t, d, memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize))
		m.dgst = digest.SHA512.FromBytes(m.data)
		link := storage.CacheLink{Repository: "org/layer-only", Digest: m.dgst}
		m.read(link, true)
		m.stop()
		m.start()
		m.offline = true
		w := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		blobs := m.repo(link.Repository).Blobs(t.Context())
		if err := blobs.ServeBlob(t.Context(), w, httptest.NewRequest(http.MethodGet, "/", nil), link.Digest); err != nil {
			t.Fatal(err)
		}
		if !w.used || !bytes.Equal(w.Body.Bytes(), m.data) {
			t.Fatalf("filesystem hit: ReadFrom=%t, bytes=%d", w.used, w.Body.Len())
		}

		// The verified link and descriptor can outlive the file.
		if err := storage.NewVacuum(t.Context(), d).RemoveBlob(link.Digest.String()); err != nil {
			t.Fatal(err)
		}
		m.offline = false
		before := proxyMetrics.blobMetrics
		m.read(link, false)
		if after := proxyMetrics.blobMetrics; after.Hits != before.Hits || after.Misses != before.Misses+1 {
			t.Fatalf("expected one cache miss: before=%+v after=%+v", before, after)
		}
		m.offline = true
		m.read(link, false)
		advance(10 * time.Second)
		m.checkLink(link, false)
		m.checkData(false)
	})
}

type failedManifestRead struct{ distribution.ManifestService }

func (failedManifestRead) Get(context.Context, digest.Digest, ...distribution.ManifestServiceOption) (distribution.Manifest, error) {
	return nil, errors.New("transient read failure")
}

func TestProxyExpiryMovedTag(t *testing.T) {
	for _, algorithm := range []digest.Algorithm{digest.SHA256, digest.SHA512} {
		t.Run(algorithm.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newExpiryMirror(t, inmemory.New(), nil)
				m.dgst = algorithm.FromBytes(m.data)
				first := storage.CacheLink{Repository: "org/a", Digest: m.dgst, Manifest: true}
				m.read(first, false)
				advance(5 * time.Second)

				// The local read fails and the tag changes before the upstream GET.
				ms, err := m.repo(first.Repository).Manifests(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				pms := ms.(*proxyManifestStore)
				pms.localManifests = failedManifestRead{pms.localManifests}
				m.data = append(m.data, '\n')
				m.dgst = algorithm.FromBytes(m.data)
				if _, err := ms.Get(t.Context(), first.Digest, distribution.WithTag("latest")); err != nil {
					t.Fatal(err)
				}
				link := storage.CacheLink{Repository: "org/a", Digest: m.dgst, Manifest: true}
				m.checkLink(link, true)
				advance(5 * time.Second)
				m.checkLink(first, false)
				m.checkLink(link, true)
				// A second fetch of the same revision must keep its deadline.
				if _, err := ms.Get(t.Context(), first.Digest, distribution.WithTag("latest")); err != nil {
					t.Fatal(err)
				}
				advance(5 * time.Second)
				m.checkLink(link, false)
			})
		})
	}
}

type slowResponse struct {
	*httptest.ResponseRecorder
	beforeHeader func()
}

func (w slowResponse) WriteHeader(status int) {
	w.beforeHeader()
	w.ResponseRecorder.WriteHeader(status)
}

func TestProxyExpiryDuringTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newExpiryMirror(t, inmemory.New(), nil)
		link := storage.CacheLink{Repository: "org/a", Digest: m.dgst}
		m.read(link, false)
		m.offline = true
		w := slowResponse{httptest.NewRecorder(), func() {
			// The lazy reader has not opened the data file yet.
			advance(10 * time.Second)
			m.checkLink(link, true)
		}}
		blobs := m.repo(link.Repository).Blobs(t.Context())
		err := blobs.ServeBlob(t.Context(), w, httptest.NewRequest(http.MethodGet, "/", nil), m.dgst)
		if err != nil || w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), m.data) {
			t.Fatalf("in-flight response: status %d, %d bytes, %v", w.Code, w.Body.Len(), err)
		}
		advance(5 * time.Second)
		m.checkLink(link, false)
		m.checkData(false)
	})
}

type redirectDriver struct{ driver.StorageDriver }

func (d redirectDriver) RedirectURL(_ *http.Request, path string) (string, error) {
	return "https://storage.example.org" + path, nil
}

func TestProxyExpiryRedirect(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := redirectDriver{StorageDriver: inmemory.New()}
				m := newExpiryMirror(t, d, nil)
				link := storage.CacheLink{Repository: "org/a", Digest: m.dgst}
				m.read(link, false)
				advance(5 * time.Second)
				w := httptest.NewRecorder()
				err := m.repo("org/a").Blobs(t.Context()).ServeBlob(t.Context(), w, httptest.NewRequest("GET", "/", nil), m.dgst)
				if err != nil || w.Code != http.StatusTemporaryRedirect {
					t.Fatalf("redirect: %d, %v", w.Code, err)
				}
				location := w.Result().Header.Get("Location")
				path := strings.TrimPrefix(location, "https://storage.example.org")
				if restart {
					m.stop()
					m.local, err = storage.NewRegistry(t.Context(), d, storage.EnableDelete)
					if err != nil {
						t.Fatal(err)
					}
					m.store = storage.CacheFor(m.local)
					m.start()
				}
				advance(5 * time.Second)
				m.checkLink(link, false)
				if restart {
					// A second restart with redirects still disabled must preserve
					// the old URL's remaining lifetime.
					m.stop()
					m.start()
				}
				advance(19 * time.Minute)
				data, err := d.GetContent(t.Context(), path)
				if err != nil || !bytes.Equal(data, m.data) {
					t.Fatalf("redirect target: %v", err)
				}
				advance(time.Minute)
				if _, err := d.Stat(t.Context(), path); !errors.As(err, new(driver.PathNotFoundError)) {
					t.Fatalf("expected removal, got %v", err)
				}
			})
		})
	}
}
