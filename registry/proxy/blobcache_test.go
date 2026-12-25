package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/manifest/schema2"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	rediscache "github.com/distribution/distribution/v3/registry/storage/cache/redis"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

type wrappedCache struct {
	distribution.Namespace
	storage.ProxyCache
	calls int
}

func (w *wrappedCache) Repository(ctx context.Context, name reference.Named) (distribution.Repository, error) {
	w.calls++
	return w.Namespace.Repository(ctx, name)
}

type redirectCacheDriver struct {
	driver.StorageDriver
	walks int
}

func (d *redirectCacheDriver) Walk(ctx context.Context, path string, f driver.WalkFn, opts ...func(*driver.WalkOptions)) error {
	d.walks++
	return d.StorageDriver.Walk(ctx, path, f, opts...)
}

func (redirectCacheDriver) RedirectURL(*http.Request, string) (string, error) {
	return "https://storage.example/blob", nil
}

type blockedLRUResponse struct {
	http.ResponseWriter
	resume <-chan struct{}
}

func (w blockedLRUResponse) Write(p []byte) (int, error) {
	if w.resume == nil {
		return 0, io.ErrClosedPipe
	}
	<-w.resume
	return w.ResponseWriter.Write(p)
}

func TestProxyLRU(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		drv := &redirectCacheDriver{StorageDriver: inmemory.New()}
		descriptors := memory.NewInMemoryBlobDescriptorCacheProvider(100)
		local, err := storage.NewRegistry(
			ctx,
			drv,
			storage.EnableDelete,
			storage.EnableRedirect,
			storage.BlobDescriptorCacheProvider(descriptors),
			storage.EnableDirectAccess,
		)
		if err != nil {
			t.Fatal(err)
		}
		wrapped := &wrappedCache{Namespace: local, ProxyCache: local.(storage.ProxyCache)}
		remote, err := storage.NewRegistry(ctx, inmemory.New())
		if err != nil {
			t.Fatal(err)
		}
		originName, _ := reference.WithName("origin")
		origin, err := remote.Repository(ctx, originName)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range []string{"aaa", "bb", "cc", "ddd", "oversized"} {
			if _, err := origin.Blobs(ctx).Put(ctx, "", []byte(data)); err != nil {
				t.Fatal(err)
			}
		}
		body := `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json",` +
			`"config":{"mediaType":"foo/bar","digest":"` + digest.FromString("config").String() + `"},"layers":[]}`
		manifest := digest.FromString(body)
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := &http.Response{Request: r, StatusCode: http.StatusOK, Body: http.NoBody}
			if strings.HasSuffix(r.URL.Path, "/manifests/"+manifest.String()) {
				resp.Header = http.Header{"Content-Type": {schema2.MediaTypeManifest}}
				resp.Body = io.NopCloser(strings.NewReader(body))
			}
			return resp, nil
		})
		cfg := configuration.Proxy{RemoteURL: "https://example.com"}
		cfg.EvictionPolicy.LRU.MaxSize = 5
		start := func() *proxyingRegistry {
			t.Helper()
			ns, err := newRegistryPullThroughCache(ctx, wrapped, drv, cfg, transport)
			if err != nil {
				t.Fatal(err)
			}
			return ns.(*proxyingRegistry)
		}
		proxy := start()
		defer func() { proxy.Close() }()
		repo, err := proxy.Repository(ctx, originName)
		if err != nil {
			t.Fatal(err)
		}
		if wrapped.calls != 1 {
			t.Fatalf("middleware saw %d repository lookups, want 1", wrapped.calls)
		}
		ms, err := repo.Manifests(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Only the resolved digest remains available after the tag moves.
		if _, err := ms.Get(ctx, manifest, distribution.WithTag("latest")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, err := local.BlobStatter().Stat(ctx, manifest); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("oversized manifest survived eviction: %v", err)
		}
		revision := "/docker/registry/v2/repositories/origin/_manifests/revisions/sha256/" + manifest.Encoded() + "/link"
		if _, err := drv.Stat(ctx, revision); !errors.As(err, &driver.PathNotFoundError{}) {
			t.Fatalf("manifest revision survived eviction: %v", err)
		}
		blobs := func(name string) *proxyBlobStore {
			t.Helper()
			n, err := reference.WithName(name)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := proxy.Repository(ctx, n)
			if err != nil {
				t.Fatal(err)
			}
			b := repo.Blobs(ctx).(*proxyBlobStore)
			b.remoteStore = origin.Blobs(ctx)
			b.authChallenger = &mockChallenger{}
			return b
		}
		pull := func(b *proxyBlobStore, data string) {
			t.Helper()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			err := b.ServeBlob(ctx, w, req, digest.FromString(data))
			if err != nil || w.Body.String() != data {
				t.Fatalf("pull %q: got %q, %v", data, w.Body, err)
			}
			synctest.Wait()
		}
		a, b := blobs("repo-a"), blobs("nested/repo-b")
		// A previous TTL mirror may have removed the data but left a descriptor.
		scope, err := descriptors.RepositoryScoped("repo-a")
		if err != nil {
			t.Fatal(err)
		}
		peer, err := descriptors.RepositoryScoped("nested/repo-b")
		if err != nil {
			t.Fatal(err)
		}
		d := digest.FromString("aaa")
		desc := v1.Descriptor{Digest: d, Size: 3, MediaType: "application/octet-stream"}
		for _, s := range []distribution.BlobDescriptorService{scope, peer} {
			if err := s.SetDescriptor(ctx, d, desc); err != nil {
				t.Fatal(err)
			}
		}
		pull(a, "aaa")
		pull(b, "aaa")
		time.Sleep(time.Second) // Modification time and final access order must disagree.
		pull(a, "bb")
		// Both links to aaa fit alongside bb. Reading either one makes aaa newest.
		if got, err := a.localStore.Get(ctx, digest.FromString("aaa")); err != nil || string(got) != "aaa" {
			t.Fatalf("shared blob counted twice: %q, %v", got, err)
		}
		pull(b, "aaa")
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		proxy = start()
		a, b = blobs("repo-a"), blobs("nested/repo-b")
		if drv.walks != 1 {
			t.Fatalf("clean restart repeated the initial storage scan: %d walks", drv.walks)
		}
		if _, err := drv.Stat(ctx, lruStatePath); !errors.As(err, &driver.PathNotFoundError{}) {
			t.Fatalf("startup left a reusable snapshot: %v", err)
		}

		// A client disconnecting during a cached range must not promote bb.
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Range", "bytes=0-0")
		rw := httptest.NewRecorder()
		err = a.ServeBlob(ctx, blockedLRUResponse{ResponseWriter: rw}, req, digest.FromString("bb"))
		if err != nil || rw.Code != http.StatusPartialContent {
			t.Fatalf("range response: %d, %v", rw.Code, err)
		}
		pull(a, "cc")
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("bb")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("expected bb to be evicted after restart, got %v", err)
		}
		if _, err := a.localStore.Get(ctx, digest.FromString("aaa")); err != nil {
			t.Fatal(err)
		}

		// Get also admits blobs. Evicting aaa must revoke both repository links.
		if _, err := a.Get(ctx, digest.FromString("ddd")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		stores := []distribution.BlobStatter{a.localStore, b.localStore, local.BlobStatter(), scope, peer, descriptors}
		for _, store := range stores {
			if _, err := store.Stat(ctx, digest.FromString("aaa")); !errors.Is(err, distribution.ErrBlobUnknown) {
				t.Fatalf("stale shared descriptor in %T: %v", store, err)
			}
		}
		pull(b, "aaa")
		if _, err := a.localStore.Stat(ctx, digest.FromString("aaa")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("A's old link survived eviction: %v", err)
		}
		pull(a, "bb")
		// One reader keeps aaa pinned while a second completes its pull.
		// Moving aaa to the back must let eviction proceed to bb.
		if err := proxy.cache.acquire(ctx, d); err != nil {
			t.Fatal(err)
		}
		pull(a, "cc")
		pull(b, "aaa")
		if _, err := a.localStore.Stat(ctx, digest.FromString("bb")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("overlapping pulls stalled eviction: %v", err)
		}
		proxy.cache.finish(d, true)
		pull(a, "bb")
		pull(b, "aaa")
		// A verified blob larger than the entire budget must remain
		// readable until the client finishes, then evict only itself.
		resume := make(chan struct{})
		w := httptest.NewRecorder()
		done := make(chan error, 1)
		go func() {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			dst := blockedLRUResponse{ResponseWriter: w, resume: resume}
			done <- a.ServeBlob(ctx, dst, req, digest.FromString("oversized"))
		}()
		synctest.Wait()
		pull(a, "cc") // Force eviction while the oversized response is still blocked.
		if _, err := a.localStore.Stat(ctx, digest.FromString("bb")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Errorf("protected blob blocked eviction of bb: %v", err)
		}
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("oversized")); err != nil {
			t.Errorf("evicted during readback: %v", err)
		}
		close(resume)
		if err := <-done; err != nil || w.Body.String() != "oversized" {
			t.Fatalf("oversized response: %q, %v", w.Body, err)
		}
		synctest.Wait()
		if _, err := b.localStore.Get(ctx, digest.FromString("aaa")); err != nil {
			t.Fatalf("oversized pull flushed cache: %v", err)
		}
		_, err = local.BlobStatter().Stat(ctx, digest.FromString("oversized"))
		if !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("oversized layer left in storage: %v", err)
		}

		// An unfinished request can publish data after shutdown. The next
		// startup must rebuild the inventory, including these two writes.
		if err := proxy.cache.acquire(ctx, d); err != nil {
			t.Fatal(err)
		}
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if _, err := a.localStore.Put(ctx, "", []byte("oversized")); err != nil {
			t.Fatal(err)
		}
		// The last write left a data file without a repository link.
		orphan, err := a.localStore.Put(ctx, "", []byte("zz"))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.localStore.Delete(ctx, orphan.Digest); err != nil {
			t.Fatal(err)
		}
		proxy.cache.finish(d, false)
		proxy = start()
		synctest.Wait()
		if drv.walks != 2 {
			t.Fatalf("incomplete shutdown did not force a scan: %d walks", drv.walks)
		}
		for _, dgst := range []digest.Digest{orphan.Digest, digest.FromString("oversized")} {
			if _, err := local.BlobStatter().Stat(ctx, dgst); !errors.Is(err, distribution.ErrBlobUnknown) {
				t.Fatalf("unexpected blob %s after restart: %v", dgst, err)
			}
		}
		if _, err := b.localStore.Get(ctx, d); err != nil {
			t.Fatalf("rebuilding the index flushed healthy content: %v", err)
		}

		// Even a mirror with TTL expiration disabled can publish new links.
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		cfg.EvictionPolicy.LRU.MaxSize, cfg.TTL = 0, new(time.Duration)
		proxy = start()
		if _, err := drv.Stat(ctx, lruStatePath); !errors.As(err, &driver.PathNotFoundError{}) {
			t.Fatalf("TTL-disabled mirror kept the LRU index: %v", err)
		}
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}

		// Switching back to TTL must not replay an old deadline against
		// content that LRU evicted and then cached for two repositories.
		cfg.TTL = new(time.Hour)
		proxy = start()
		pull(blobs("repo-a"), "ddd")
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		cfg.EvictionPolicy.LRU.MaxSize, cfg.TTL = 5, nil
		proxy = start()
		if drv.walks != 3 {
			t.Fatalf("reused index after switching modes: %d walks", drv.walks)
		}
		a, b = blobs("repo-a"), blobs("nested/repo-b")
		pull(a, "aaa")
		ddd := digest.FromString("ddd")
		if _, err := local.BlobStatter().Stat(ctx, ddd); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("expected LRU to evict ddd: %v", err)
		}
		pull(a, "ddd")
		pull(b, "ddd")
		if err := proxy.Close(); err != nil {
			t.Fatal(err)
		}
		logger, logs := logtest.NewNullLogger()
		logger.SetLevel(logrus.WarnLevel)
		ctx = dcontext.WithLogger(ctx, logrus.NewEntry(logger))
		cfg.EvictionPolicy.LRU.MaxSize, cfg.TTL = 0, new(time.Hour)
		proxy = start()
		if entry := logs.LastEntry(); entry == nil || !strings.Contains(entry.Message, "no TTL deadlines") {
			t.Fatalf("expected a warning about retained cache content, got %v", entry)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if _, err := b.localStore.Get(ctx, ddd); err != nil {
			t.Fatalf("old TTL deadline removed shared content: %v", err)
		}
	})
}

func TestProxyCacheStatePaths(t *testing.T) {
	ctx := t.Context()
	drv := inmemory.New()
	// Existing mirrors may only have access to the registry prefix and
	// the original TTL scheduler file.
	if !strings.HasPrefix(lruStatePath, "/docker/registry/v2/") {
		t.Fatalf("LRU index outside registry prefix: %s", lruStatePath)
	}
	for _, path := range []string{lruStatePath, ttlStatePath} {
		child := path + "/keep"
		if err := drv.PutContent(ctx, child, []byte("unrelated")); err != nil {
			t.Fatal(err)
		}
		if err := discardCacheState(ctx, drv, path); err != nil {
			t.Fatal(err)
		}
		if _, err := drv.Stat(ctx, child); err != nil {
			t.Errorf("discarding cache state removed %s: %v", child, err)
		}
	}
}

func TestProxyLRUIndexFields(t *testing.T) {
	d := digest.FromString("")
	for _, tc := range []struct {
		name, fields string
		valid        bool
	}{
		{"empty blob without links", `"size":0,"links":[]`, true},
		{"missing size", `"links":[]`, false},
		{"missing links", `"size":0`, false},
		{"null size", `"size":null,"links":[]`, false},
		{"null links", `"size":0,"links":null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"blobs":[{"digest":%q,%s}]}`, d, tc.fields)
			var c blobCache
			if err := c.restore([]byte(data)); (err == nil) != tc.valid {
				t.Fatalf("restore(%s): %v", data, err)
			}
		})
	}
}

type busyCacheDriver struct {
	driver.StorageDriver
	until   time.Time
	resume  chan struct{}
	blocked []string
}

func (d busyCacheDriver) Delete(ctx context.Context, path string) error {
	if time.Now().Before(d.until) {
		for _, data := range d.blocked {
			if !strings.Contains(path, digest.FromString(data).Encoded()) {
				continue
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-d.resume:
				return errors.New("busy")
			}
		}
	}
	return d.StorageDriver.Delete(ctx, path)
}

func TestProxyLRURetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		drv := busyCacheDriver{
			StorageDriver: inmemory.New(),
			until:         time.Now().Add(5 * time.Minute),
			resume:        make(chan struct{}),
			blocked:       []string{"aa"},
		}
		// Enough failures for the oldest retry to come due before the
		// worker reaches ff under sustained backoff.
		const failures = 16
		order := make([]string, 0, failures+4)
		order = append(order, "aa", "bb")
		for i := range failures {
			blob := fmt.Sprintf("%02d", i)
			drv.blocked = append(drv.blocked, blob)
			order = append(order, blob)
		}
		local, err := storage.NewRegistry(ctx, drv, storage.EnableDelete)
		if err != nil {
			t.Fatal(err)
		}
		name, _ := reference.WithName("origin")
		repo, err := local.Repository(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range append(order, "ff", "cc") {
			if _, err := repo.Blobs(ctx).Put(ctx, "", []byte(data)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
		// A truncated order file should fall back to the modification times.
		if err := drv.PutContent(ctx, lruStatePath, []byte("[")); err != nil {
			t.Fatal(err)
		}
		c, err := newBlobCache(ctx, local, drv, 2)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { c.stop(); <-c.done }()
		synctest.Wait()
		// A pull waiting on the first deletion can still be canceled.
		waitCtx, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() { result <- c.acquire(waitCtx, digest.FromString("aa")) }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire during eviction: %v", err)
		}
		close(drv.resume)
		synctest.Wait()
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("bb")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("failed deletion blocked eviction of bb: %v", err)
		}
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("aa")); err != nil {
			t.Fatal(err)
		}
		// Backoff must delay ff without starving it behind retries.
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("ff")); err != nil {
			t.Fatalf("eviction did not back off: %v", err)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("ff")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("eviction did not resume: %v", err)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("aa")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("aa survived retry: %v", err)
		}
		if _, err := repo.Blobs(ctx).Get(ctx, digest.FromString("cc")); err != nil {
			t.Fatalf("newest blob evicted: %v", err)
		}
	})
}

func TestProxyLRULegacyAlias(t *testing.T) {
	ctx := t.Context()
	drv := inmemory.New()
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	descriptors := rediscache.NewRedisBlobDescriptorCacheProvider(client)
	local, err := storage.NewRegistry(ctx, drv, storage.EnableDelete, storage.EnableDirectAccess,
		storage.BlobDescriptorCacheProvider(descriptors), storage.BlobDescriptorCacheProvider(nil))
	if err != nil {
		t.Fatal(err)
	}
	name, _ := reference.WithName("test")
	repo, err := local.Repository(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	blobs := repo.Blobs(ctx)
	data := []byte("shared layer")
	desc, err := blobs.Put(ctx, "application/octet-stream", data)
	if err != nil {
		t.Fatal(err)
	}
	// Older mirrors stored both links against one SHA-256 data file.
	alias := digest.SHA512.FromBytes(data)
	dirs := []string{
		"/docker/registry/v2/repositories/test/_layers/sha512/" + alias.Encoded(),
		"/docker/registry/v2/repositories/test/_manifests/revisions/sha384/" + digest.SHA384.FromBytes(data).Encoded(),
	}
	for _, dir := range dirs {
		if err := drv.PutContent(ctx, dir+"/link", []byte(desc.Digest)); err != nil {
			t.Fatal(err)
		}
	}
	scope, err := descriptors.RepositoryScoped(name.Name())
	if err != nil {
		t.Fatal(err)
	}
	if err := scope.SetDescriptor(ctx, alias, desc); err != nil {
		t.Fatal(err)
	}

	// A newer mirror can also have a native copy in another repository.
	other, _ := reference.WithName("other")
	native, err := local.Repository(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := native.Blobs(ctx).Put(storage.WithPutDigestAlgorithm(ctx, digest.SHA512), "", data); err != nil {
		t.Fatal(err)
	}

	c, err := newBlobCache(ctx, local, drv, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { c.stop(); <-c.done }()
	for _, dir := range dirs {
		if _, err := drv.Stat(ctx, dir); !errors.As(err, &driver.PathNotFoundError{}) {
			t.Fatalf("legacy link directory %s survived: %v", dir, err)
		}
	}
	// Redis records both digests for the repository. The global SHA-256
	// descriptor still describes live data.
	if _, err := scope.Stat(ctx, desc.Digest); !errors.Is(err, distribution.ErrBlobUnknown) {
		t.Fatalf("canonical repository membership survived: %v", err)
	}
	if _, err := descriptors.Stat(ctx, desc.Digest); err != nil {
		t.Fatalf("lost shared SHA-256 descriptor: %v", err)
	}
	for _, store := range []distribution.BlobStatter{blobs, scope, descriptors} {
		if _, err := store.Stat(ctx, alias); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("legacy alias survived in %T: %v", store, err)
		}
	}
	if got, err := blobs.Get(ctx, desc.Digest); err != nil || string(got) != string(data) {
		t.Fatalf("lost original blob: %q, %v", got, err)
	}
	if got, err := native.Blobs(ctx).Get(ctx, alias); err != nil || string(got) != string(data) {
		t.Fatalf("lost native SHA-512 blob: %q, %v", got, err)
	}
}

type failedCacheWrite struct{ driver.StorageDriver }

func (d failedCacheWrite) PutContent(ctx context.Context, path string, data []byte) error {
	if strings.Contains(path, digest.FromString("xx").Encoded()) {
		return errors.New("data write failed")
	}
	if strings.Contains(path, "/_layers/") && strings.Contains(path, digest.FromString("yy").Encoded()) {
		return errors.New("link write failed")
	}
	if err := d.StorageDriver.PutContent(ctx, path, data); err != nil {
		return err
	}
	if strings.Contains(path, "/_layers/sha512/") {
		return errors.New("link published but acknowledgement failed")
	}
	return nil
}

func (d failedCacheWrite) Stat(ctx context.Context, path string) (driver.FileInfo, error) {
	if strings.Contains(path, digest.FromString("xx").Encoded()) {
		return nil, errors.New("storage unavailable")
	}
	return d.StorageDriver.Stat(ctx, path)
}

func TestProxyLRUFailedWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		drv := failedCacheWrite{StorageDriver: inmemory.New()}
		local, err := storage.NewRegistry(ctx, drv, storage.EnableDelete)
		if err != nil {
			t.Fatal(err)
		}
		c, err := newBlobCache(ctx, local, drv, 4)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { c.stop(); <-c.done }()
		name, _ := reference.WithName("test")
		repo, err := local.Repository(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		blobs := repo.Blobs(ctx)
		remote, err := storage.NewRegistry(ctx, inmemory.New())
		if err != nil {
			t.Fatal(err)
		}
		origin, err := remote.Repository(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		b := proxyBlobStore{
			localStore:     blobs,
			remoteStore:    origin.Blobs(ctx),
			authChallenger: &mockChallenger{},
			repositoryName: name,
			cache:          c,
		}
		pull := func(data string, wantErr bool) {
			t.Helper()
			alg := digest.Canonical
			if data == "aa" {
				alg = digest.SHA512
			}
			desc, err := b.remoteStore.Put(storage.WithPutDigestAlgorithm(ctx, alg), "", []byte(data))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.Get(ctx, desc.Digest); (err != nil) != wantErr {
				t.Fatalf("pull %q: %v", data, err)
			}
			synctest.Wait()
		}
		pull("aa", true)
		pull("bb", false)
		pull("xx", true)
		if _, err := blobs.Get(ctx, digest.FromString("bb")); err != nil {
			t.Fatalf("unconfirmed write displaced cached content: %v", err)
		}
		pull("yy", true)
		if _, err := local.BlobStatter().Stat(ctx, digest.FromString("yy")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("failed link left unreferenced data: %v", err)
		}
		pull("aa", false)
		pull("cc", false)
		if _, err := blobs.Stat(ctx, digest.SHA512.FromString("aa")); err != nil {
			t.Fatalf("hit after a failed write did not promote the blob: %v", err)
		}
		if _, err := blobs.Stat(ctx, digest.FromString("bb")); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("expected bb to be evicted: %v", err)
		}
	})
}
