package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/distribution/reference"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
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

// failingDriver is a storage driver whose Delete can fail.
type failingDriver struct {
	driver.StorageDriver
	failDelete atomic.Bool
	failures   atomic.Int32
}

func (d *failingDriver) Delete(ctx context.Context, path string) error {
	if d.failDelete.Load() {
		d.failures.Add(1)
		return errors.New("storage failure")
	}
	return d.StorageDriver.Delete(ctx, path)
}

// cacheEnv is the local registry of a pull through cache.
type cacheEnv struct {
	t   *testing.T
	ctx context.Context
	drv *failingDriver
	reg distribution.Namespace
}

func newCacheEnv(t *testing.T) *cacheEnv {
	t.Helper()
	ctx := context.Background()
	drv := &failingDriver{StorageDriver: inmemory.New()}
	reg, err := storage.NewRegistry(ctx, drv, storage.EnableDelete,
		storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)))
	if err != nil {
		t.Fatalf("error creating registry: %v", err)
	}
	return &cacheEnv{t: t, ctx: ctx, drv: drv, reg: reg}
}

// start starts a pull through cache on the registry and returns its scheduler.
func (e *cacheEnv) start(ttl time.Duration) *scheduler.TTLExpirationScheduler {
	e.t.Helper()
	upstream := httptest.NewServer(http.NotFoundHandler())
	e.t.Cleanup(upstream.Close)

	pr, err := NewRegistryPullThroughCache(e.ctx, e.reg, e.drv, configuration.Proxy{RemoteURL: upstream.URL, TTL: &ttl})
	if err != nil {
		e.t.Fatalf("error creating pull through cache: %v", err)
	}
	e.t.Cleanup(func() { _ = pr.(*proxyingRegistry).Close() })
	return pr.(*proxyingRegistry).scheduler
}

// link stores the same blob in the repository repo and returns its reference.
func (e *cacheEnv) link(repo string) reference.Canonical {
	e.t.Helper()
	named, err := reference.WithName(repo)
	if err != nil {
		e.t.Fatalf("unable to parse reference: %v", err)
	}
	r, err := e.reg.Repository(e.ctx, named)
	if err != nil {
		e.t.Fatalf("unexpected error getting repo: %v", err)
	}
	desc, err := r.Blobs(e.ctx).Put(e.ctx, "", []byte("shared blob"))
	if err != nil {
		e.t.Fatalf("unexpected error putting blob: %v", err)
	}
	ref, err := reference.WithDigest(named, desc.Digest)
	if err != nil {
		e.t.Fatalf("unable to create reference: %v", err)
	}
	return ref
}

// links returns the number of repository blob links in storage.
func (e *cacheEnv) links() int {
	n := 0
	root := storage.RepositoriesRootPath()
	_ = e.drv.Walk(e.ctx, root, func(info driver.FileInfo) error {
		if _, ok := blobLinkRef(root, info.Path()); ok {
			n++
		}
		return nil
	})
	return n
}

// readable reports whether the repository of ref can read the blob.
func (e *cacheEnv) readable(ref reference.Canonical) bool {
	e.t.Helper()
	r, err := e.reg.Repository(e.ctx, ref)
	if err != nil {
		e.t.Fatalf("unexpected error getting repo: %v", err)
	}
	_, err = r.Blobs(e.ctx).Stat(e.ctx, ref.Digest())
	return err == nil
}

// stored reports whether storage contains the data of the blob.
func (e *cacheEnv) stored(ref reference.Canonical) bool {
	_, err := e.reg.BlobStatter().Stat(e.ctx, ref.Digest())
	return err == nil
}

// eventually waits until cond is true.
func eventually(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
	}
}

// The data of a blob in two repositories must stay until the last link
// expires.
func TestExpiryKeepsSharedBlobData(t *testing.T) {
	env := newCacheEnv(t)
	a, b := env.link("foo/a"), env.link("foo/b")
	s := env.start(time.Hour)

	_ = s.AddBlob(b, time.Hour)
	_ = s.AddBlob(a, 10*time.Millisecond)
	eventually(t, "foo/a did not expire", func() bool { return !s.Shared(b) })
	if env.links() != 1 || !env.readable(b) {
		t.Fatalf("after the expiry of foo/a: %d links, foo/b readable: %v; want 1 link, true", env.links(), env.readable(b))
	}

	_ = s.AddBlob(b, 10*time.Millisecond)
	eventually(t, "the blob data stayed after the last link expired", func() bool { return !env.stored(b) })
}

// Links that expire at the same time must remove the blob data one time,
// after the last link.
func TestConcurrentExpiryRemovesBlobData(t *testing.T) {
	env := newCacheEnv(t)
	s := env.start(time.Hour)

	refs := make([]reference.Canonical, 0, 10)
	for i := range cap(refs) {
		refs = append(refs, env.link(fmt.Sprintf("foo/repo-%d", i)))
	}
	for _, ref := range refs {
		_ = s.AddBlob(ref, 20*time.Millisecond)
	}

	eventually(t, "the blob data stayed after all links expired", func() bool { return !env.stored(refs[0]) })
	if n := env.links(); n != 0 {
		t.Fatalf("the blob data is removed, but %d links to it stay", n)
	}
}

// A link that a pull creates while the digest expires must keep the blob
// data.
func TestExpiryWaitsForNewLink(t *testing.T) {
	env := newCacheEnv(t)
	s := env.start(time.Hour)
	a := env.link("foo/a")

	// As a pull does, hold the digest lock to create and schedule a link.
	unlock := s.LockDigest(a.Digest())
	_ = s.AddBlob(a, time.Millisecond)
	b := env.link("foo/b")
	time.Sleep(50 * time.Millisecond)
	if env.links() != 2 {
		t.Fatal("foo/a expired while a pull held the digest lock")
	}
	_ = s.AddBlob(b, time.Hour)
	unlock()

	eventually(t, "foo/a did not expire", func() bool { return !s.Shared(b) })
	if env.links() != 1 || !env.readable(b) {
		t.Fatal("the expiry of foo/a removed the blob that foo/b linked")
	}
}

// A link that the expiry cannot delete must stay a reference to the blob
// data.
func TestFailedExpiryKeepsBlobData(t *testing.T) {
	env := newCacheEnv(t)
	a, b := env.link("foo/a"), env.link("foo/b")
	s := env.start(time.Hour)
	_ = s.AddBlob(b, time.Hour)

	env.drv.failDelete.Store(true)
	_ = s.AddBlob(a, time.Millisecond)
	eventually(t, "foo/a did not expire", func() bool { return env.drv.failures.Load() > 0 })
	env.drv.failDelete.Store(false)

	_ = s.AddBlob(b, time.Millisecond)
	eventually(t, "foo/b did not expire", func() bool { return !s.Shared(a) })
	if env.links() != 1 || !env.readable(a) {
		t.Fatal("the expiry of foo/b removed the blob data that foo/a uses")
	}
}

// An entry that has no link must not keep the blob data after it expires.
func TestExpiryWithoutLinkRemovesBlobData(t *testing.T) {
	env := newCacheEnv(t)
	s := env.start(time.Hour)
	a := env.link("foo/a")
	other, _ := reference.WithName("foo/other")
	noLink, _ := reference.WithDigest(other, a.Digest())

	_ = s.AddBlob(noLink, 50*time.Millisecond)
	_ = s.AddBlob(a, time.Millisecond)
	eventually(t, "the blob data stayed after the last entry expired", func() bool { return !env.stored(a) })
}

// Links that the scheduler state does not contain must expire too.
func TestReconcileSchedulesStoredLinks(t *testing.T) {
	env := newCacheEnv(t)
	a := env.link("foo/a")
	env.link("foo/b")

	env.start(20 * time.Millisecond)
	eventually(t, "the links in storage did not expire", func() bool { return !env.stored(a) && env.links() == 0 })
}

func TestBlobLinkRef(t *testing.T) {
	root := storage.RepositoriesRootPath()
	hex := strings.Repeat("a", 64)

	for path, want := range map[string]string{
		root + "/foo/bar/_layers/sha256/" + hex + "/link":              "foo/bar@sha256:" + hex,
		root + "/foo/bar/_layers/sha256/" + hex + "/data":              "",
		root + "/foo/bar/_layers/sha256/" + hex + "/extra/link":        "",
		root + "/foo/bar/_layers/sha256/abc/link":                      "",
		root + "/foo/bar/_layers/sha256":                               "",
		root + "/foo/bar/_manifests/revisions/sha256/" + hex + "/link": "",
		root + "/_layers/sha256/" + hex + "/link":                      "",
	} {
		got := ""
		if ref, ok := blobLinkRef(root, path); ok {
			got = ref.String()
		}
		if got != want {
			t.Errorf("blobLinkRef(%q) = %q, want %q", path, got, want)
		}
	}
}
