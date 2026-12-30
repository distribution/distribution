package redis

import (
	"context"
	"flag"
	"os"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage/cache/cachecheck"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/redis/go-redis/v9"
)

var redisAddr string

func init() {
	flag.StringVar(&redisAddr, "test.registry.storage.cache.redis.addr", "", "configure the address of a test instance of redis")
}

// TestRedisLayerInfoCache exercises a live redis instance using the cache
// implementation.
func TestRedisBlobDescriptorCacheProvider(t *testing.T) {
	if redisAddr == "" {
		// fallback to an environment variable
		redisAddr = os.Getenv("TEST_REGISTRY_STORAGE_CACHE_REDIS_ADDR")
	}

	if redisAddr == "" {
		// skip if still not set
		t.Skip("please set -test.registry.storage.cache.redis.addr to test layer info cache against redis")
	}

	pool := redis.NewClient(&redis.Options{
		Addr: redisAddr,
		OnConnect: func(ctx context.Context, cn *redis.Conn) error {
			res := cn.Ping(ctx)
			return res.Err()
		},
		MaxRetries: 3,
		PoolSize:   2,
	})

	// Clear the database
	ctx := context.Background()
	err := pool.FlushDB(ctx).Err()
	if err != nil {
		t.Fatalf("unexpected error flushing redis db: %v", err)
	}

	cachecheck.CheckBlobDescriptorCache(t, NewRedisBlobDescriptorCacheProvider(pool))
}

func TestRepositoryScopedClearRevokesRepositoryMembership(t *testing.T) {
	ctx := t.Context()
	server := miniredis.RunT(t)

	pool := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer pool.Close()

	cache := &redisBlobDescriptorService{pool: pool}
	repoA := &repositoryScopedRedisBlobDescriptorService{repo: "foo/repo-a", upstream: cache}
	repoB := &repositoryScopedRedisBlobDescriptorService{repo: "foo/repo-b", upstream: cache}

	dgst := digest.FromString("stale-membership-regression")
	desc := v1.Descriptor{
		Digest:    dgst,
		Size:      1337,
		MediaType: "application/vnd.oci.image.layer.v1.tar",
	}

	if err := repoA.SetDescriptor(ctx, dgst, desc); err != nil {
		t.Fatalf("unexpected error setting descriptor for repo a: %v", err)
	}
	if err := repoB.SetDescriptor(ctx, dgst, desc); err != nil {
		t.Fatalf("unexpected error setting descriptor for repo b: %v", err)
	}

	if _, err := repoA.Stat(ctx, dgst); err != nil {
		t.Fatalf("unexpected error statting descriptor for repo a before delete: %v", err)
	}

	if err := repoA.Clear(ctx, dgst); err != nil {
		t.Fatalf("unexpected error clearing descriptor for repo a: %v", err)
	}

	if _, err := repoA.Stat(ctx, dgst); err != distribution.ErrBlobUnknown {
		t.Fatalf("expected repo a stat after clear to return ErrBlobUnknown, got: %v", err)
	}

	// Simulate a peer repository repopulating the shared descriptor after a backend miss.
	if err := repoB.SetDescriptor(ctx, dgst, desc); err != nil {
		t.Fatalf("unexpected error warming descriptor for repo b: %v", err)
	}

	if _, err := repoB.Stat(ctx, dgst); err != nil {
		t.Fatalf("unexpected error statting descriptor for repo b after warm: %v", err)
	}
	if _, err := repoA.Stat(ctx, dgst); err != distribution.ErrBlobUnknown {
		t.Fatalf("expected repo a stat after peer warm to return ErrBlobUnknown, got: %v", err)
	}

	member, err := pool.SIsMember(ctx, repoA.repositoryBlobSetKey(repoA.repo), dgst.String()).Result()
	if err != nil {
		t.Fatalf("unexpected error checking repo a membership: %v", err)
	}
	if member {
		t.Fatal("expected repo a membership to be removed during clear")
	}

	if server.Exists(repoA.blobDescriptorHashKey(dgst)) {
		t.Fatal("expected repo a descriptor hash to be removed during clear")
	}

	// Redis can evict the membership set independently of the descriptor.
	server.Del(repoB.repositoryBlobSetKey(repoB.repo))
	if err := repoB.Clear(ctx, dgst); err != distribution.ErrBlobUnknown {
		t.Fatalf("expected ErrBlobUnknown for missing membership, got %v", err)
	}
	if server.Exists(repoB.blobDescriptorHashKey(dgst)) {
		t.Fatal("repository descriptor survived clear after membership eviction")
	}
}

func TestRedisBlobDescriptorCacheProviderMiniredis(t *testing.T) {
	server := miniredis.RunT(t)
	pool := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer pool.Close()

	cachecheck.CheckBlobDescriptorCache(t, NewRedisBlobDescriptorCacheProvider(pool))
}

func TestRepositoryScopedAliasDoesNotGrantCanonicalMembership(t *testing.T) {
	ctx := t.Context()
	server := miniredis.RunT(t)

	pool := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer pool.Close()

	cache := &redisBlobDescriptorService{pool: pool}
	repo := &repositoryScopedRedisBlobDescriptorService{repo: "foo/alias", upstream: cache}

	payload := []byte("alias-membership-regression")
	canonical := digest.SHA256.FromBytes(payload)
	alias := digest.SHA512.FromBytes(payload)
	desc := v1.Descriptor{
		Digest:    canonical,
		Size:      int64(len(payload)),
		MediaType: "application/octet-stream",
	}

	if err := repo.SetDescriptor(ctx, alias, desc); err != nil {
		t.Fatalf("unexpected error setting alias descriptor: %v", err)
	}

	if _, err := repo.Stat(ctx, alias); err != nil {
		t.Fatalf("expected alias stat to succeed, got: %v", err)
	}

	if _, err := repo.Stat(ctx, canonical); err != distribution.ErrBlobUnknown {
		t.Fatalf("expected canonical stat in repo scope to return ErrBlobUnknown, got: %v", err)
	}

	member, err := pool.SIsMember(ctx, repo.repositoryBlobSetKey(repo.repo), canonical.String()).Result()
	if err != nil {
		t.Fatalf("unexpected error checking repo membership: %v", err)
	}
	if member {
		t.Fatal("caching alias must not add canonical digest to repository membership set")
	}
	if server.Exists(repo.blobDescriptorHashKey(canonical)) {
		t.Fatal("caching alias must not create repository descriptor hash for canonical digest")
	}

	// Global descriptor cache still resolves the canonical digest (matching in-memory cache).
	if got, err := cache.Stat(ctx, canonical); err != nil || got.Digest != canonical {
		t.Fatalf("expected global cache to resolve canonical descriptor, got %#v, %v", got, err)
	}
}
