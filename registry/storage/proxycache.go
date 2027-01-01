package storage

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
)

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
	Repository string `json:"repository"`
	Manifest   bool   `json:"manifest,omitempty"`
}

// ValidateLRU checks the storage settings required for size-based eviction.
func (s Cache) ValidateLRU() error {
	if !s.DeleteEnabled() {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires storage.delete.enabled")
	}
	reg := s.reg
	needsDirectAccess := reg.blobServer.redirect || reg.blobDescriptorCacheProvider != nil
	if needsDirectAccess && !reg.directAccess {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires storage.EnableDirectAccess when redirects or descriptor caching are configured")
	}
	return nil
}

// PrepareLRU removes legacy cross-algorithm links and inventories the mirror
// before it accepts requests.
func (s Cache) PrepareLRU(ctx context.Context) (map[digest.Digest]*CachedBlob, error) {
	if err := s.ValidateLRU(); err != nil {
		return nil, err
	}
	reg := s.reg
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
	provider := reg.blobDescriptorCacheProvider
	for _, a := range aliases {
		if err := clearDescriptor(ctx, provider, a.repo, a.digest); err != nil {
			return nil, err
		}
		if err := clearDescriptor(ctx, provider, a.repo, a.target); err != nil {
			return nil, err
		}
		if err := s.ClearAlias(ctx, cache.Alias{Source: a.digest, Target: a.target}); err != nil {
			return nil, err
		}
		if err := ignoreMissing(reg.driver.Delete(ctx, path.Dir(a.path))); err != nil {
			return nil, err
		}
	}
	return blobs, nil
}

// EvictBlob clears each cached descriptor before unlinking it. A retry may
// find that some links, or the data itself, have already been removed.
func (s Cache) EvictBlob(ctx context.Context, target digest.Digest, links []BlobLink) error {
	if !s.DeleteEnabled() {
		return distribution.ErrUnsupported
	}
	for _, link := range links {
		l := CacheLink{Repository: link.Repository, Manifest: link.Manifest, Digest: target}
		p, err := l.path()
		if err != nil {
			return err
		}
		if err := clearDescriptor(ctx, s.reg.blobDescriptorCacheProvider, link.Repository, target); err != nil {
			return err
		}
		// Remove the digest directory too, so future scans don't have
		// to visit empty directories for every previously cached link.
		if err := ignoreMissing(s.reg.driver.Delete(ctx, path.Dir(p))); err != nil {
			return err
		}
	}
	return s.RemoveBlob(ctx, target)
}
