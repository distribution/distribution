package storage

import (
	"encoding/hex"
	"errors"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	rediscache "github.com/distribution/distribution/v3/registry/storage/cache/redis"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/redis/go-redis/v9"
)

func TestCacheZeroValue(t *testing.T) {
	var store Cache
	ctx := t.Context()
	link := CacheLink{Repository: "one", Digest: digest.FromString("layer")}
	if _, err := store.Resolve(ctx, link); !errors.Is(err, distribution.ErrUnsupported) {
		t.Errorf("Resolve: %v", err)
	}
	if _, err := store.Stat(ctx, link.Digest); !errors.Is(err, distribution.ErrUnsupported) {
		t.Errorf("Stat: %v", err)
	}
	if _, err := store.ListBlobs(ctx, digest.SHA256, 0); !errors.Is(err, distribution.ErrUnsupported) {
		t.Errorf("ListBlobs: %v", err)
	}
	if _, err := store.BlobModTime(ctx, link.Digest); !errors.Is(err, distribution.ErrUnsupported) {
		t.Errorf("BlobModTime: %v", err)
	}
}

func TestCacheRegistryOptions(t *testing.T) {
	ctx := t.Context()
	// Hide the in-memory driver's override to exercise the default URL lifetime.
	d := struct{ driver.StorageDriver }{inmemory.New()}
	ns, err := NewRegistry(ctx, d, EnableRedirect)
	if err != nil {
		t.Fatal(err)
	}
	store := CacheFor(ns)
	link := CacheLink{Repository: "one", Digest: digest.FromString("layer")}
	if err := store.Unlink(ctx, link, link.Digest); !errors.Is(err, distribution.ErrUnsupported) {
		t.Fatalf("unlink with deletion disabled: %v", err)
	}
	if got := store.RedirectGrace(); got != driver.DefaultRedirectURLLifetime {
		t.Fatalf("redirects enabled: got %v, want %v", got, driver.DefaultRedirectURLLifetime)
	}
	if got := CacheFor(createRegistry(t, d)).RedirectGrace(); got != 0 {
		t.Fatalf("redirects disabled: got %v, want 0", got)
	}
}

func TestCacheListBlobs(t *testing.T) {
	ctx := t.Context()
	d := inmemory.New()
	store := CacheFor(createRegistry(t, d))
	for _, alg := range []digest.Algorithm{"", "unknown"} {
		if _, err := store.ListBlobs(ctx, alg, 0); !errors.Is(err, digest.ErrDigestUnsupported) {
			t.Errorf("ListBlobs(%q): %v", alg, err)
		}
	}
	for _, alg := range []digest.Algorithm{digest.SHA256, digest.SHA384, digest.SHA512} {
		dgst := alg.FromString("cached bytes")
		p, err := pathFor(blobDataPathSpec{digest: dgst})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := hex.DecodeString(dgst.Encoded())
		if err != nil {
			t.Fatal(err)
		}
		prefix := encoded[0]
		if blobs, err := store.ListBlobs(ctx, alg, prefix); err != nil || len(blobs) > 0 {
			t.Fatalf("empty prefix: %v, %v", blobs, err)
		}
		if modified, err := store.BlobModTime(ctx, dgst); err != nil || !modified.IsZero() {
			t.Fatalf("absent data: %v, %v", modified, err)
		}
		dir := path.Dir(path.Dir(p))
		for _, name := range []string{p, path.Join(dir, "invalid", "data"), path.Join(dir, alg.FromString("other").Encoded(), "data")} {
			if err := d.PutContent(ctx, name, []byte("cached bytes")); err != nil {
				t.Fatal(err)
			}
		}
		blobs, err := store.ListBlobs(ctx, alg, prefix)
		if err != nil || !slices.Equal(blobs, []digest.Digest{dgst}) {
			t.Fatalf("%s prefix: %v, %v", alg, blobs, err)
		}
		if modified, err := store.BlobModTime(ctx, dgst); err != nil || modified.IsZero() || modified.After(time.Now()) {
			t.Fatalf("modification time: %v, %v", modified, err)
		}
	}
}

func TestCacheUnlinkRedis(t *testing.T) {
	ctx := t.Context()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	provider := rediscache.NewRedisBlobDescriptorCacheProvider(client)
	d := inmemory.New()
	ns := createRegistry(t, d, BlobDescriptorCacheProvider(provider))
	store := CacheFor(ns)
	data := []byte("shared")
	dgst := digest.FromBytes(data)
	for _, repo := range []string{"one", "two"} {
		if _, err := makeRepository(t, ns, repo).Blobs(ctx).Put(ctx, "", data); err != nil {
			t.Fatal(err)
		}
	}
	one := CacheLink{Repository: "one", Digest: dgst}
	if err := store.Unlink(ctx, one, dgst); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one", "two"} {
		cache, err := provider.RepositoryScoped(name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cache.Stat(ctx, dgst)
		if name == "one" && !errors.Is(err, distribution.ErrBlobUnknown) || name == "two" && err != nil {
			t.Fatalf("%s descriptor after unlink: %v", name, err)
		}
	}

	alias := cache.Alias{Source: digest.SHA512.FromBytes(data), Target: dgst}
	desc := v1.Descriptor{Digest: alias.Target, Size: int64(len(data)), MediaType: "application/octet-stream"}
	// A legacy manifest alias populates both repository descriptor keys.
	revision := CacheLink{Repository: "one", Digest: alias.Source, Manifest: true}
	revisionPath, err := manifestRevisionLinkPath(revision.Repository, revision.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.PutContent(ctx, revisionPath, []byte(alias.Target)); err != nil {
		t.Fatal(err)
	}
	scoped, err := provider.RepositoryScoped(revision.Repository)
	if err != nil {
		t.Fatal(err)
	}
	if err := scoped.SetDescriptor(ctx, alias.Source, desc); err != nil {
		t.Fatal(err)
	}
	if err := store.Unlink(ctx, revision, alias.Target); err != nil {
		t.Fatal(err)
	}
	for _, key := range []digest.Digest{alias.Source, alias.Target} {
		if _, err := scoped.Stat(ctx, key); !errors.Is(err, distribution.ErrBlobUnknown) {
			t.Fatalf("descriptor %s survived unlink: %v", key, err)
		}
	}
	if _, err := d.Stat(ctx, revisionPath); !errors.As(err, new(driver.PathNotFoundError)) {
		t.Fatalf("revision after unlink: %v", err)
	}
	if err := store.Unlink(ctx, revision, ""); err != nil {
		t.Fatalf("retrying missing revision: %v", err)
	}
	if _, err := provider.Stat(ctx, alias.Source); err != nil {
		t.Fatalf("unlink removed the global alias: %v", err)
	}

	if err := store.ClearAlias(ctx, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Stat(ctx, alias.Source); !errors.Is(err, distribution.ErrBlobUnknown) {
		t.Fatalf("alias survived cleanup: %v", err)
	}

	desc.Digest = alias.Source
	if err := provider.SetDescriptor(ctx, alias.Source, desc); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearAlias(ctx, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Stat(ctx, alias.Source); err != nil {
		t.Fatalf("lost a reassigned mapping: %v", err)
	}

	// Neither missing data nor an evicted descriptor prevents unlinking.
	server.FlushAll()
	p, err := pathFor(blobDataPathSpec{digest: dgst})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, p); err != nil {
		t.Fatal(err)
	}
	two := CacheLink{Repository: "two", Digest: dgst}
	for range 2 {
		if err := store.Unlink(ctx, two, dgst); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveBlob(ctx, dgst); err != nil {
			t.Fatal(err)
		}
	}
	if target, err := store.Resolve(ctx, two); err != nil || target != "" {
		t.Fatalf("dangling link: %q, %v", target, err)
	}
}
