package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/storage/cache"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func emit(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
}

// GCOpts contains options for garbage collector
type GCOpts struct {
	DryRun         bool
	RemoveUntagged bool
	Quiet          bool

	// BlobDescriptorCache is invalidated on sweep only. Marking must use
	// the links in storage even if the cache is stale.
	BlobDescriptorCache cache.BlobDescriptorCacheProvider
}

// Clear the cache before removing a link or blob so a cache error leaves the
// corresponding storage entry available for a subsequent GC run.
func (opts GCOpts) clearDescriptor(ctx context.Context, repo string, dgst digest.Digest) error {
	if opts.BlobDescriptorCache == nil {
		return nil
	}

	var descriptors distribution.BlobDescriptorService = opts.BlobDescriptorCache
	if repo != "" {
		var err error
		descriptors, err = opts.BlobDescriptorCache.RepositoryScoped(repo)
		if err != nil {
			return err
		}
	}
	if err := descriptors.Clear(ctx, dgst); err != nil && !errors.Is(err, distribution.ErrBlobUnknown) {
		if repo == "" {
			return fmt.Errorf("failed to clear global descriptor for %s: %w", dgst, err)
		}
		return fmt.Errorf("failed to clear cached descriptor for %s in %q: %w", dgst, repo, err)
	}
	return nil
}

// ManifestDel contains manifest structure which will be deleted
type ManifestDel struct {
	Name   string
	Digest digest.Digest
	Tags   []string
}

// MarkAndSweep performs a mark and sweep of registry data
func MarkAndSweep(ctx context.Context, storageDriver driver.StorageDriver, registry distribution.Namespace, opts GCOpts) error {
	repositoryEnumerator, ok := registry.(distribution.RepositoryEnumerator)
	if !ok {
		return fmt.Errorf("unable to convert Namespace to RepositoryEnumerator")
	}

	// mark
	markSet := make(map[digest.Digest]struct{})
	deleteLayerSet := make(map[layerLinkPathSpec]struct{})
	manifestArr := make([]ManifestDel, 0)
	err := repositoryEnumerator.Enumerate(ctx, func(repoName string) error {
		if !opts.Quiet {
			emit(repoName)
		}

		var err error
		named, err := reference.WithName(repoName)
		if err != nil {
			return fmt.Errorf("failed to parse repo name %s: %v", repoName, err)
		}
		repository, err := registry.Repository(ctx, named)
		if err != nil {
			return fmt.Errorf("failed to construct repository: %v", err)
		}

		manifestService, err := repository.Manifests(ctx)
		if err != nil {
			return fmt.Errorf("failed to construct manifest service: %v", err)
		}

		manifestEnumerator, ok := manifestService.(distribution.ManifestEnumerator)
		if !ok {
			return fmt.Errorf("unable to convert ManifestService into ManifestEnumerator")
		}

		// Enumerate before traversing references so a complete inventory can rule
		// out canonical non-manifest references without backend lookups.
		var manifests []digest.Digest
		err = manifestEnumerator.Enumerate(ctx, func(dgst digest.Digest) error {
			manifests = append(manifests, dgst)
			return nil
		})
		var manifestSet map[digest.Digest]struct{}
		if err != nil {
			if _, ok := err.(driver.PathNotFoundError); !ok {
				return err
			}
			// A partial enumeration cannot rule out a referenced manifest.
		} else {
			manifestSet = make(map[digest.Digest]struct{}, len(manifests))
			for _, dgst := range manifests {
				manifestSet[dgst] = struct{}{}
			}
		}

		traversedManifests := make(map[digest.Digest]struct{})
		markManifest := func(dgst digest.Digest) error {
			if opts.RemoveUntagged {
				// fetch all tags where this manifest is the latest one
				tags, err := repository.Tags(ctx).Lookup(ctx, v1.Descriptor{Digest: dgst})
				if err != nil {
					return fmt.Errorf("failed to retrieve tags for digest %v: %v", dgst, err)
				}
				if len(tags) == 0 {
					// fetch all tags from repository
					// all of these tags could contain manifest in history
					// which means that we need check (and delete) those references when deleting manifest
					allTags, err := repository.Tags(ctx).All(ctx)
					if err != nil {
						if _, ok := err.(distribution.ErrRepositoryUnknown); ok {
							if !opts.Quiet {
								emit("manifest tags path of repository %s does not exist", repoName)
							}
							return nil
						}
						return fmt.Errorf("failed to retrieve tags %v", err)
					}
					manifestArr = append(manifestArr, ManifestDel{Name: repoName, Digest: dgst, Tags: allTags})
					return nil
				}
			}
			// Mark the manifest's blob
			if !opts.Quiet {
				emit("%s: marking manifest %s ", repoName, dgst)
			}
			markSet[dgst] = struct{}{}

			return markManifestReferences(dgst, manifestService, manifestSet, traversedManifests, ctx, func(d digest.Digest) {
				if _, marked := markSet[d]; !marked {
					markSet[d] = struct{}{}
					if !opts.Quiet {
						emit("%s: marking blob %s", repoName, d)
					}
				}
			})
		}
		for _, dgst := range manifests {
			if err = markManifest(dgst); err != nil {
				break
			}
		}

		if err != nil {
			// In certain situations such as unfinished uploads, deleting all
			// tags in S3 or removing the _manifests folder manually, this
			// error may be of type PathNotFound.
			//
			// In these cases we can continue marking other manifests safely.
			if _, ok := err.(driver.PathNotFoundError); !ok {
				return err
			}
		}
		blobService := repository.Blobs(ctx)
		layerEnumerator, ok := blobService.(distribution.ManifestEnumerator)
		if !ok {
			return errors.New("unable to convert BlobService into ManifestEnumerator")
		}

		// Multiple digest aliases can enumerate the same canonical link.
		err = layerEnumerator.Enumerate(ctx, func(dgst digest.Digest) error {
			if _, ok := markSet[dgst]; !ok {
				deleteLayerSet[layerLinkPathSpec{name: repoName, digest: dgst}] = struct{}{}
			}
			return nil
		})
		// A repository containing only indexes may never have had a layer directory.
		if missing, ok := err.(driver.PathNotFoundError); ok {
			root, pathErr := pathFor(layersPathSpec{name: repoName})
			if pathErr == nil && missing.Path == root {
				return nil
			}
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to mark: %v", err)
	}

	manifestArr = unmarkReferencedManifest(manifestArr, markSet, opts.Quiet)

	// sweep
	vacuum := NewVacuum(ctx, storageDriver)
	if !opts.DryRun {
		for _, obj := range manifestArr {
			if err := opts.clearDescriptor(ctx, obj.Name, obj.Digest); err != nil {
				return err
			}
			err = vacuum.RemoveManifest(obj.Name, obj.Digest, obj.Tags)
			if err != nil {
				return fmt.Errorf("failed to delete manifest %s: %v", obj.Digest, err)
			}
		}
	}
	blobService := registry.Blobs()
	deleteSet := make(map[digest.Digest]struct{})
	err = blobService.Enumerate(ctx, func(dgst digest.Digest) error {
		// check if digest is in markSet. If not, delete it!
		if _, ok := markSet[dgst]; !ok {
			deleteSet[dgst] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("error enumerating blobs: %v", err)
	}
	if !opts.Quiet {
		emit("\n%d blobs marked, %d blobs and %d manifests eligible for deletion", len(markSet), len(deleteSet), len(manifestArr))
	}
	// Revoke repository membership before deleting the underlying data.
	// A link to a missing blob is skipped by layer enumeration on retry.
	for link := range deleteLayerSet {
		if !opts.Quiet {
			emit("%s: layer link eligible for deletion: %s", link.name, link.digest)
		}
		if opts.DryRun {
			continue
		}
		if err := opts.clearDescriptor(ctx, link.name, link.digest); err != nil {
			return err
		}
		if err := vacuum.RemoveLayer(link.name, link.digest); err != nil {
			return fmt.Errorf("failed to delete layer link %s of repo %s: %v", link.digest, link.name, err)
		}
	}
	for dgst := range deleteSet {
		if !opts.Quiet {
			emit("blob eligible for deletion: %s", dgst)
		}
		if opts.DryRun {
			continue
		}
		if err := opts.clearDescriptor(ctx, "", dgst); err != nil {
			return err
		}
		err = vacuum.RemoveBlob(string(dgst))
		if err != nil {
			return fmt.Errorf("failed to delete blob %s: %v", dgst, err)
		}
	}

	return err
}

// unmarkReferencedManifest filters out manifest present in markSet
func unmarkReferencedManifest(manifestArr []ManifestDel, markSet map[digest.Digest]struct{}, quietOutput bool) []ManifestDel {
	filtered := make([]ManifestDel, 0)
	for _, obj := range manifestArr {
		if _, ok := markSet[obj.Digest]; !ok {
			if !quietOutput {
				emit("manifest eligible for deletion: %s", obj)
			}

			filtered = append(filtered, obj)
		}
	}
	return filtered
}

// markManifestReferences marks the manifest references
func markManifestReferences(dgst digest.Digest, manifestService distribution.ManifestService, manifestSet map[digest.Digest]struct{}, traversedManifests map[digest.Digest]struct{}, ctx context.Context, ingester func(digest.Digest)) error {
	if _, traversed := traversedManifests[dgst]; traversed {
		return nil
	}
	traversedManifests[dgst] = struct{}{}

	manifest, err := manifestService.Get(ctx, dgst)
	if err != nil {
		return fmt.Errorf("failed to retrieve manifest for digest %v: %v", dgst, err)
	}

	descriptors := manifest.References()
	for _, descriptor := range descriptors {
		ingester(descriptor.Digest)

		// Do not re-traverse manifests already expanded in this repository.
		if _, traversed := traversedManifests[descriptor.Digest]; traversed {
			continue
		}

		_, isManifest := manifestSet[descriptor.Digest]
		if !isManifest && (manifestSet == nil || !strings.HasPrefix(string(descriptor.Digest), string(digest.Canonical)+":")) {
			// Enumeration yields canonical digests, but references can use aliases.
			// Also fall back if enumeration was interrupted.
			isManifest, _ = manifestService.Exists(ctx, descriptor.Digest)
		}
		if isManifest {
			err := markManifestReferences(descriptor.Digest, manifestService, manifestSet, traversedManifests, ctx, ingester)
			if err != nil {
				return err
			}
		}
	}
	return nil
}
