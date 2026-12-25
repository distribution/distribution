package storage

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
)

// ProxyCache provides storage operations for a size-limited pull-through cache.
// The namespace returned by NewRegistry implements this interface.
type ProxyCache interface {
	// ValidateCache checks the storage settings required for size-based eviction.
	ValidateCache() error

	// PrepareCache removes legacy cross-algorithm links and returns the
	// mirror's inventory by digest before the mirror accepts requests.
	PrepareCache(ctx context.Context) (map[digest.Digest]*CachedBlob, error)

	// EvictBlob removes the given links and their shared data.
	EvictBlob(ctx context.Context, target digest.Digest, links []BlobLink) error
}

// CachedBlob describes a digest found in the mirror. Links can outlive
// their data, so HasData distinguishes a missing blob from an empty one.
type CachedBlob struct {
	Size    int64
	ModTime time.Time
	Links   []BlobLink
	HasData bool
}

// BlobLink identifies a repository's reference to a cached digest.
type BlobLink struct {
	Repository string
	Manifest   bool
}

func (reg *registry) ValidateCache() error {
	if !reg.deleteEnabled {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires storage.delete.enabled")
	}
	needsDirectAccess := reg.blobServer.redirect || reg.blobDescriptorCacheProvider != nil
	if needsDirectAccess && !reg.directAccess {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires storage.EnableDirectAccess when redirects or descriptor caching are configured")
	}
	return nil
}

func (reg *registry) PrepareCache(ctx context.Context) (map[digest.Digest]*CachedBlob, error) {
	if err := reg.ValidateCache(); err != nil {
		return nil, err
	}
	type alias struct {
		path, repo     string
		digest, target digest.Digest
	}
	var aliases []alias
	root := path.Join(storagePathRoot, storagePathVersion)
	blobs := make(map[digest.Digest]*CachedBlob)

	// Links and data can appear in either order. Allocate temporary records
	// in blocks so growing the map moves only pointers, without a separate
	// allocation for every digest.
	var batch []CachedBlob
	lookup := func(d digest.Digest) *CachedBlob {
		if blob := blobs[d]; blob != nil {
			return blob
		}
		if len(batch) == 0 {
			batch = make([]CachedBlob, 128)
		}
		blob := &batch[0]
		batch = batch[1:]
		blobs[d] = blob
		return blob
	}

	err := reg.driver.Walk(ctx, root, func(info driver.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := info.Path()
		if info.IsDir() {
			if path.Base(p) == "_uploads" || strings.HasSuffix(p, "/_manifests/tags") {
				return driver.ErrSkipDir
			}
			return nil
		}
		if strings.HasPrefix(p, root+"/blobs/") && strings.HasSuffix(p, "/data") {
			if len(path.Base(path.Dir(p))) < 2 {
				return fmt.Errorf("invalid cache path %q", p)
			}
			d, err := digestFromPath(p)
			if err != nil {
				return err
			}
			blob := lookup(d)
			blob.Size = info.Size()
			blob.ModTime = info.ModTime()
			blob.HasData = true
			return nil
		}
		rel, ok := strings.CutPrefix(p, root+"/repositories/")
		if !ok || !strings.HasSuffix(rel, "/link") {
			return nil
		}
		name, tail, manifest := strings.Cut(rel, "/_manifests/revisions/")
		if !manifest {
			name, tail, ok = strings.Cut(rel, "/_layers/")
			if !ok {
				return nil
			}
		}
		alg, encoded, ok := strings.Cut(strings.TrimSuffix(tail, "/link"), "/")
		if !ok {
			return fmt.Errorf("invalid cache link %q", p)
		}
		d, err := digest.Parse(alg + ":" + encoded)
		if err != nil {
			return err
		}
		// Older mirrors could link other digests to SHA-256 data.
		if d.Algorithm() != digest.Canonical {
			target, err := reg.blobStore.readlink(ctx, p)
			if err != nil {
				return err
			}
			if target.Algorithm() == digest.Canonical {
				aliases = append(aliases, alias{path: p, repo: name, digest: d, target: target})
				return nil
			}
			if target != d {
				return fmt.Errorf("unexpected digest %s in cache link %q", target, p)
			}
		}
		blob := lookup(d)
		blob.Links = append(blob.Links, BlobLink{Repository: strings.Clone(name), Manifest: manifest})
		return nil
	})
	var missing driver.PathNotFoundError
	if errors.As(err, &missing) && missing.Path == root {
		return blobs, nil
	}
	if err != nil {
		return nil, err
	}

	// Finish the walk before changing storage. Redis may have recorded
	// repository membership for both digests when it cached the alias.
	cache := GCOpts{BlobDescriptorCache: reg.blobDescriptorCacheProvider}
	for _, a := range aliases {
		if err := cache.clearDescriptor(ctx, a.repo, a.digest); err != nil {
			return nil, err
		}
		if err := cache.clearDescriptor(ctx, a.repo, a.target); err != nil {
			return nil, err
		}
		if err := cache.clearDescriptor(ctx, "", a.digest); err != nil {
			return nil, err
		}
		if err := reg.driver.Delete(ctx, path.Dir(a.path)); err != nil && !errors.As(err, &missing) {
			return nil, err
		}
	}
	return blobs, nil
}

// EvictBlob clears each cached descriptor before unlinking it. A retry may
// find that some links, or the data itself, have already been removed.
func (reg *registry) EvictBlob(ctx context.Context, target digest.Digest, links []BlobLink) error {
	if !reg.deleteEnabled {
		return errors.New("storage deletion disabled")
	}
	cache := GCOpts{BlobDescriptorCache: reg.blobDescriptorCacheProvider}
	v := NewVacuum(ctx, reg.driver)
	for _, link := range links {
		linkPath := blobLinkPath
		if link.Manifest {
			linkPath = manifestRevisionLinkPath
		}
		p, err := linkPath(link.Repository, target)
		if err != nil {
			return err
		}
		if err := cache.clearDescriptor(ctx, link.Repository, target); err != nil {
			return err
		}
		// Remove the digest directory too, so future scans don't have
		// to visit empty directories for every previously cached link.
		err = reg.driver.Delete(ctx, path.Dir(p))
		if err != nil && !errors.As(err, &driver.PathNotFoundError{}) {
			return err
		}
	}
	if err := cache.clearDescriptor(ctx, "", target); err != nil {
		return err
	}
	err := v.RemoveBlob(target.String())
	if errors.As(err, &driver.PathNotFoundError{}) {
		return nil
	}
	return err
}
