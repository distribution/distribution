package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
)

// TestProxyBlobTTLExpiryReclaimsCachedBlob verifies that blob TTL expiry in a
// pull-through cache removes the repository link and vacuums the blob content
// even when user-facing deletion is not enabled. Regression test for
// https://github.com/distribution/distribution/issues/4957.
func TestProxyBlobTTLExpiryReclaimsCachedBlob(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	ctx := context.Background()
	driver := inmemory.New()

	// storage.EnableDelete is deliberately not passed: pull-through caches
	// normally run without user-facing deletes, and TTL eviction is internal
	// cache management that must not depend on that toggle.
	local, err := storage.NewRegistry(ctx, driver)
	if err != nil {
		t.Fatalf("error creating registry: %v", err)
	}

	ttl := time.Millisecond
	namespace, err := NewRegistryPullThroughCache(ctx, local, driver, configuration.Proxy{
		RemoteURL: origin.URL,
		TTL:       &ttl,
	})
	if err != nil {
		t.Fatalf("error creating pull through cache: %v", err)
	}
	defer namespace.(Closer).Close()

	name, err := reference.WithName("test/repo")
	if err != nil {
		t.Fatalf("unable to parse reference: %v", err)
	}

	repo, err := namespace.Repository(ctx, name)
	if err != nil {
		t.Fatalf("unexpected error getting repo: %v", err)
	}

	pbs, ok := repo.Blobs(ctx).(*proxyBlobStore)
	if !ok {
		t.Fatalf("expected *proxyBlobStore, got %T", repo.Blobs(ctx))
	}

	// Seed the local cache directly, as if the blob had been pulled through.
	content := []byte("cached blob content")
	desc, err := pbs.localStore.Put(ctx, "application/octet-stream", content)
	if err != nil {
		t.Fatalf("error putting blob into local store: %v", err)
	}

	blobRef, err := reference.WithDigest(name, desc.Digest)
	if err != nil {
		t.Fatalf("unable to create blob reference: %v", err)
	}
	if err := pbs.scheduler.AddBlob(blobRef, ttl); err != nil {
		t.Fatalf("error scheduling blob expiry: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		_, linkErr := pbs.localStore.Stat(ctx, desc.Digest)
		_, blobErr := local.BlobStatter().Stat(ctx, desc.Digest)
		if errors.Is(linkErr, distribution.ErrBlobUnknown) && errors.Is(blobErr, distribution.ErrBlobUnknown) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("blob TTL expiry did not reclaim cached blob: link err=%v, blob err=%v", linkErr, blobErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
