package proxy

import (
	"context"
	"slices"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/reference"
)

type proxyManifestStore struct {
	ctx             context.Context
	localManifests  distribution.ManifestService
	remoteManifests distribution.ManifestService
	repositoryName  reference.Named
	scheduler       *scheduler.TTLExpirationScheduler
	cache           *blobCache
	ttl             *time.Duration
	authChallenger  authChallenger
}

var _ distribution.ManifestService = &proxyManifestStore{}

func (pms proxyManifestStore) existsLocally(ctx context.Context, dgst digest.Digest) (bool, error) {
	if pms.cache != nil {
		if err := pms.cache.acquire(ctx, dgst); err != nil {
			return false, err
		}
		defer pms.cache.finish(dgst, false)
	}
	return pms.localManifests.Exists(ctx, dgst)
}

func (pms proxyManifestStore) Exists(ctx context.Context, dgst digest.Digest) (bool, error) {
	exists, err := pms.existsLocally(ctx, dgst)
	if err != nil {
		return false, err
	}
	if exists {
		return true, nil
	}
	if err := pms.authChallenger.tryEstablishChallenges(ctx); err != nil {
		return false, err
	}
	return pms.remoteManifests.Exists(ctx, dgst)
}

func (pms proxyManifestStore) Get(ctx context.Context, dgst digest.Digest, options ...distribution.ManifestServiceOption) (distribution.Manifest, error) {
	var success bool
	if pms.cache != nil {
		if err := pms.cache.acquire(ctx, dgst); err != nil {
			return nil, err
		}
		defer func() { pms.cache.finish(dgst, success) }()
	}
	// At this point `dgst` was either specified explicitly, or returned by the
	// tagstore with the most recent association.
	manifest, err := pms.localManifests.Get(ctx, dgst, options...)
	hit := err == nil
	if !hit {
		if err := pms.authChallenger.tryEstablishChallenges(ctx); err != nil {
			return nil, err
		}

		// The tag may have moved since resolution. Fetch the digest we
		// protected so the client verifies the bytes before publication.
		if pms.cache != nil && len(options) > 0 {
			options = slices.DeleteFunc(slices.Clone(options), func(o distribution.ManifestServiceOption) bool {
				_, tag := o.(distribution.WithTagOption)
				return tag
			})
		}
		manifest, err = pms.remoteManifests.Get(ctx, dgst, options...)
		if err != nil {
			return nil, err
		}
	}

	_, payload, err := manifest.Payload()
	if err != nil {
		return nil, err
	}

	proxyMetrics.ManifestPush(uint64(len(payload)), hit)
	if hit {
		success = true
		return manifest, nil
	}

	proxyMetrics.ManifestPull(uint64(len(payload)))

	// Store under the digest algorithm it was requested by, so a manifest
	// fetched by (for example) sha512 isn't cached under sha256 instead.
	_, err = pms.localManifests.Put(ctx, manifest, distribution.WithManifestDigestAlgorithm(dgst.Algorithm()))
	if pms.cache != nil {
		link := storage.BlobLink{Repository: pms.repositoryName.Name(), Manifest: true}
		pms.cache.record(ctx, dgst, link, int64(len(payload)), err)
	}
	if err != nil {
		return nil, err
	}
	if pms.scheduler != nil && pms.ttl != nil {
		repoBlob, err := reference.WithDigest(pms.repositoryName, dgst)
		if err != nil {
			return nil, err
		}
		if err := pms.scheduler.AddManifest(repoBlob, *pms.ttl); err != nil {
			dcontext.GetLogger(ctx).Errorf("Error adding manifest: %s", err)
			return nil, err
		}
	}
	success = true
	return manifest, nil
}

func (pms proxyManifestStore) Put(ctx context.Context, manifest distribution.Manifest, options ...distribution.ManifestServiceOption) (digest.Digest, error) {
	var d digest.Digest
	return d, distribution.ErrUnsupported
}

func (pms proxyManifestStore) Delete(ctx context.Context, dgst digest.Digest) error {
	return distribution.ErrUnsupported
}
