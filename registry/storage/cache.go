package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// CacheLink identifies one repository link. The requested digest can be an
// alias for a different digest in the global blob store.
type CacheLink struct {
	Repository string
	Digest     digest.Digest
	Manifest   bool
}

func (l CacheLink) path() (string, error) {
	if l.Manifest {
		return manifestRevisionLinkPath(l.Repository, l.Digest)
	}
	return blobLinkPath(l.Repository, l.Digest)
}

// Cache provides the storage operations used by pull-through expiry.
// Only the proxy can decide when a shared blob is no longer in use.
// The zero value has no backing store and returns distribution.ErrUnsupported
// for storage operations.
type Cache struct {
	reg *registry
}

// CacheFor captures the local storage configuration before registry
// middleware wraps the namespace. Unknown implementations cannot enable deletion.
func CacheFor(ns distribution.Namespace) Cache {
	reg, _ := ns.(*registry)
	return Cache{reg: reg}
}

// DeleteEnabled reports whether this storage allows cache expiry.
func (s Cache) DeleteEnabled() bool {
	return s.reg != nil && s.reg.deleteEnabled
}

// RedirectGrace returns the retention needed for a redirect issued by this store.
func (s Cache) RedirectGrace() time.Duration {
	if s.reg == nil || !s.reg.blobServer.redirect {
		return 0
	}
	return driver.RedirectGrace(s.reg.driver)
}

// Resolve reads the exact link, bypassing the descriptor shared by layers
// and revisions. An absent link has an empty target.
func (s Cache) Resolve(ctx context.Context, link CacheLink) (digest.Digest, error) {
	if s.reg == nil {
		return "", distribution.ErrUnsupported
	}
	p, err := link.path()
	if err != nil {
		return "", err
	}
	target, err := s.reg.blobStore.readlink(ctx, p)
	if errors.As(err, new(driver.PathNotFoundError)) {
		return "", nil
	}
	return target, err
}

// Stat checks the data itself when a cache fill races an existing link.
func (s Cache) Stat(ctx context.Context, target digest.Digest) (v1.Descriptor, error) {
	if s.reg == nil {
		return v1.Descriptor{}, distribution.ErrUnsupported
	}
	return s.reg.statter.Stat(ctx, target)
}

// ListBlobs lists just the immediate digest directories below one prefix.
// Walking down to each data file can require a separate listing per blob.
func (s Cache) ListBlobs(ctx context.Context, alg digest.Algorithm, prefix byte) ([]digest.Digest, error) {
	if s.reg == nil {
		return nil, distribution.ErrUnsupported
	}
	if !alg.Available() {
		return nil, digest.ErrDigestUnsupported
	}
	root, err := pathFor(blobsPathSpec{})
	if err != nil {
		return nil, err
	}
	part := hex.EncodeToString([]byte{prefix})
	dir := path.Join(root, alg.String(), part)
	children, err := s.reg.driver.List(ctx, dir)
	if errors.As(err, new(driver.PathNotFoundError)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	blobs := make([]digest.Digest, 0, len(children))
	for _, child := range children {
		name, ok := strings.CutPrefix(child, dir+"/")
		if !ok || !strings.HasPrefix(name, part) || alg.Validate(name) != nil {
			continue
		}
		blobs = append(blobs, digest.NewDigestFromEncoded(alg, name))
	}
	return blobs, nil
}

// BlobModTime reads the physical object's timestamp, bypassing descriptors.
// Zero means the data is missing or has no usable modification time.
func (s Cache) BlobModTime(ctx context.Context, target digest.Digest) (time.Time, error) {
	if s.reg == nil {
		return time.Time{}, distribution.ErrUnsupported
	}
	p, err := s.reg.blobStore.path(target)
	if err != nil {
		return time.Time{}, err
	}
	fi, err := s.reg.driver.Stat(ctx, p)
	if errors.As(err, new(driver.PathNotFoundError)) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if fi.IsDir() {
		return time.Time{}, nil
	}
	return fi.ModTime(), nil
}

// ClearAlias evicts the global descriptor for alias.Source only if it still
// points to alias.Target. Another repository may have replaced it.
func (s Cache) ClearAlias(ctx context.Context, alias cache.Alias) error {
	if !s.DeleteEnabled() {
		return distribution.ErrUnsupported
	}
	provider := s.reg.blobDescriptorCacheProvider
	if provider == nil {
		return nil
	}
	desc, err := provider.Stat(ctx, alias.Source)
	if errors.Is(err, distribution.ErrBlobUnknown) {
		return nil
	}
	if err != nil || desc.Digest != alias.Target {
		return err
	}
	return clearDescriptor(ctx, provider, "", alias.Source)
}

// Unlink removes just one link, even if the data or cached descriptor is
// already gone. Clear cache entries first so a failure leaves a retryable link.
func (s Cache) Unlink(ctx context.Context, link CacheLink, target digest.Digest) error {
	if !s.DeleteEnabled() {
		return distribution.ErrUnsupported
	}
	p, err := link.path()
	if err != nil {
		return err
	}
	provider := s.reg.blobDescriptorCacheProvider
	if err := clearDescriptor(ctx, provider, link.Repository, link.Digest); err != nil {
		return err
	}
	if target != "" && link.Digest != target {
		// The cache providers also populate the canonical repository key.
		if err := clearDescriptor(ctx, provider, link.Repository, target); err != nil {
			return err
		}
	}
	return ignoreMissing(s.reg.driver.Delete(ctx, p))
}

// RemoveBlob clears the global descriptor and deletes the physical data.
// The caller must exclude new readers and writers until it returns.
func (s Cache) RemoveBlob(ctx context.Context, target digest.Digest) error {
	if !s.DeleteEnabled() {
		return distribution.ErrUnsupported
	}
	if err := clearDescriptor(ctx, s.reg.blobDescriptorCacheProvider, "", target); err != nil {
		return err
	}
	return ignoreMissing(NewVacuum(ctx, s.reg.driver).RemoveBlob(target.String()))
}

func ignoreMissing(err error) error {
	if errors.As(err, new(driver.PathNotFoundError)) {
		return nil
	}
	return err
}
