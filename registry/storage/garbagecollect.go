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

// clearDescriptor invalidates the cache before removal so a cache error
// leaves the corresponding storage entry available for retry.
func clearDescriptor(ctx context.Context, provider cache.BlobDescriptorCacheProvider, repo string, dgst digest.Digest) error {
	if provider == nil {
		return nil
	}

	var descriptors distribution.BlobDescriptorService = provider
	if repo != "" {
		var err error
		descriptors, err = provider.RepositoryScoped(repo)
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
	retainedDigests := make(map[digest.Digest]struct{})
	deleteLayerSet := make(map[layerLinkPathSpec]struct{})
	manifestArr := make([]ManifestDel, 0)
	var repos []string
	// Revisions are retained by global blob digest. Keep the native edges
	// of every repository that has a retained subject revision.
	markReferrersBySubject := make(map[digest.Digest][]func() error)
	var newlyRetainedDigests []digest.Digest
	err := repositoryEnumerator.Enumerate(ctx, func(repoName string) error {
		repos = append(repos, repoName)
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

		var seenInRepo map[digest.Digest]struct{}
		if opts.RemoveUntagged {
			seenInRepo = make(map[digest.Digest]struct{})
		}

		// With native referrer retention, a manifest's dependencies still
		// need to be visited in each repository that retains its revision.
		markAndReportSeen := func(dgst digest.Digest) bool {
			delete(deleteLayerSet, layerLinkPathSpec{name: repoName, digest: dgst})
			_, marked := retainedDigests[dgst]
			if !marked {
				retainedDigests[dgst] = struct{}{}
				if opts.RemoveUntagged {
					newlyRetainedDigests = append(newlyRetainedDigests, dgst)
				}
				if !opts.Quiet {
					emit("%s: marking blob %s", repoName, dgst)
				}
			}
			if seenInRepo != nil {
				_, seen := seenInRepo[dgst]
				seenInRepo[dgst] = struct{}{}
				return seen
			}
			return marked
		}

		markReachable := func(dgst digest.Digest) error {
			if markAndReportSeen(dgst) && opts.RemoveUntagged {
				return nil
			}
			return markManifestReferences(dgst, manifestService, manifestSet, ctx, markAndReportSeen)
		}
		if opts.RemoveUntagged {
			edges, err := collectNativeReferrerEdges(ctx, storageDriver, repoName, manifestService, manifestSet)
			if err != nil {
				return err
			}
			for subject, referrers := range edges {
				markReferrersBySubject[subject] = append(markReferrersBySubject[subject], func() error {
					for _, referrer := range referrers {
						if err := markReachable(referrer); err != nil {
							return err
						}
					}
					return nil
				})
			}
		}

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
					if _, missing := errors.AsType[distribution.ErrRepositoryUnknown](err); err != nil && !missing {
						return fmt.Errorf("failed to retrieve tags %w", err)
					}
					manifestArr = append(manifestArr, ManifestDel{Name: repoName, Digest: dgst, Tags: allTags})
					return nil
				}
			}
			return markReachable(dgst)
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
			if _, ok := retainedDigests[dgst]; !ok {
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

	// A retained digest can activate reverse edges in several repositories.
	// Follow entries appended while marking referrers and their dependencies.
	for i := 0; i < len(newlyRetainedDigests); i++ {
		for _, markReferrers := range markReferrersBySubject[newlyRetainedDigests[i]] {
			if err := markReferrers(); err != nil {
				return fmt.Errorf("failed to mark referrers of %s: %w", newlyRetainedDigests[i], err)
			}
		}
	}

	manifestArr = unmarkReferencedManifest(manifestArr, retainedDigests, opts.Quiet)

	// sweep
	vacuum := NewVacuum(ctx, storageDriver)
	if !opts.DryRun {
		for _, obj := range manifestArr {
			if err := clearDescriptor(ctx, opts.BlobDescriptorCache, obj.Name, obj.Digest); err != nil {
				return err
			}
			err = vacuum.RemoveManifest(obj.Name, obj.Digest, obj.Tags)
			if err != nil {
				return fmt.Errorf("failed to delete manifest %s: %v", obj.Digest, err)
			}
		}
	}
	if !opts.DryRun {
		for _, name := range repos {
			err := walkReferrerRecords(ctx, storageDriver, name, func(key string, _, referrer digest.Digest) error {
				revision, err := manifestRevisionLinkPath(name, referrer)
				if err != nil {
					return err
				}
				_, err = storageDriver.Stat(ctx, revision)
				if !isMissingPath(err) {
					return err
				}
				if err := storageDriver.Delete(ctx, key); !isMissingPath(err) {
					return err
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("pruning referrers in %s: %w", name, err)
			}
		}
	}
	blobService := registry.Blobs()
	deleteSet := make(map[digest.Digest]struct{})
	err = blobService.Enumerate(ctx, func(dgst digest.Digest) error {
		// Only blobs outside the retained set are eligible for deletion.
		if _, ok := retainedDigests[dgst]; !ok {
			deleteSet[dgst] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("error enumerating blobs: %v", err)
	}
	if !opts.Quiet {
		emit("\n%d blobs marked, %d blobs and %d manifests eligible for deletion", len(retainedDigests), len(deleteSet), len(manifestArr))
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
		if err := clearDescriptor(ctx, opts.BlobDescriptorCache, link.name, link.digest); err != nil {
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
		if err := clearDescriptor(ctx, opts.BlobDescriptorCache, "", dgst); err != nil {
			return err
		}
		err = vacuum.RemoveBlob(string(dgst))
		if err != nil {
			return fmt.Errorf("failed to delete blob %s: %v", dgst, err)
		}
	}

	return err
}

// unmarkReferencedManifest filters out revisions whose digests are retained.
func unmarkReferencedManifest(manifestArr []ManifestDel, retainedDigests map[digest.Digest]struct{}, quietOutput bool) []ManifestDel {
	filtered := make([]ManifestDel, 0)
	for _, obj := range manifestArr {
		if _, ok := retainedDigests[obj.Digest]; !ok {
			if !quietOutput {
				emit("manifest eligible for deletion: %s", obj)
			}

			filtered = append(filtered, obj)
		}
	}
	return filtered
}

// markManifestReferences marks the manifest references
func markManifestReferences(dgst digest.Digest, manifestService distribution.ManifestService, manifestSet map[digest.Digest]struct{}, ctx context.Context, ingester func(digest.Digest) bool) error {
	manifest, err := manifestService.Get(ctx, dgst)
	if err != nil {
		return fmt.Errorf("failed to retrieve manifest for digest %v: %v", dgst, err)
	}

	descriptors := manifest.References()
	for _, descriptor := range descriptors {

		// do not visit references if already marked
		if ingester(descriptor.Digest) {
			continue
		}

		_, isManifest := manifestSet[descriptor.Digest]
		if !isManifest && (manifestSet == nil || !strings.HasPrefix(string(descriptor.Digest), string(digest.Canonical)+":")) {
			// Enumeration yields canonical digests, but references can use aliases.
			// Also fall back if enumeration was interrupted.
			// Malformed references cannot identify a manifest.
			if descriptor.Digest.Validate() != nil {
				continue
			}
			isManifest, err = manifestService.Exists(ctx, descriptor.Digest)
			if err != nil {
				return fmt.Errorf("failed to check existence of manifest %v: %v", descriptor.Digest, err)
			}
		}
		if isManifest {
			err := markManifestReferences(descriptor.Digest, manifestService, manifestSet, ctx, ingester)
			if err != nil {
				return err
			}
		}
	}
	return nil
}
