package proxy

import (
	"context"
	"slices"

	"github.com/opencontainers/go-digest"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/reference"
)

type proxyManifestStore struct {
	localManifests  distribution.ManifestService
	remoteManifests distribution.ManifestService
	repositoryName  reference.Named
	scheduler       *scheduler.Cache
	cache           *blobCache
	authChallenger  authChallenger
}

var _ distribution.ManifestService = &proxyManifestStore{}

func (pms proxyManifestStore) acquire(ctx context.Context, dgst digest.Digest) (*scheduler.Handle, error) {
	return pms.scheduler.Acquire(ctx, storage.CacheLink{
		Repository: pms.repositoryName.Name(), Digest: dgst, Manifest: true,
	})
}

func (pms proxyManifestStore) Exists(ctx context.Context, dgst digest.Digest) (bool, error) {
	if pms.cache != nil {
		if err := pms.cache.acquire(ctx, dgst); err != nil {
			return false, err
		}
		defer pms.cache.finish(dgst, false)
	}
	handle, err := pms.acquire(ctx, dgst)
	if err != nil {
		return false, err
	}
	defer handle.Release()
	if handle.Local() {
		exists, err := pms.localManifests.Exists(handle.LocalContext(ctx), dgst)
		if err != nil || exists {
			return exists, err
		}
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
	manifest, err := pms.getLocal(ctx, dgst, options...)
	fromRemote := err != nil
	if fromRemote {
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

	proxyMetrics.ManifestPush(uint64(len(payload)), !fromRemote)
	if fromRemote {
		proxyMetrics.ManifestPull(uint64(len(payload)))

		// A tag may move between resolution and fetch. Protect the digest
		// that Put will publish, using the requested digest algorithm.
		target := dgst
		if pms.scheduler != nil {
			if err := dgst.Validate(); err != nil {
				return nil, err
			}
			target = dgst.Algorithm().FromBytes(payload)
		}
		handle, err := pms.acquire(ctx, target)
		if err != nil {
			return nil, err
		}
		defer handle.Release()
		err = handle.Publish(ctx, func() (digest.Digest, error) {
			stored, err := pms.localManifests.Put(ctx, manifest, distribution.WithManifestDigestAlgorithm(dgst.Algorithm()))
			if pms.cache != nil {
				link := storage.BlobLink{Repository: pms.repositoryName.Name(), Manifest: true}
				pms.cache.record(ctx, dgst, link, int64(len(payload)), err)
			}
			return stored, err
		})
		if err != nil {
			return nil, err
		}
	}
	success = true
	return manifest, nil
}

func (pms proxyManifestStore) getLocal(ctx context.Context, dgst digest.Digest, options ...distribution.ManifestServiceOption) (distribution.Manifest, error) {
	handle, err := pms.acquire(ctx, dgst)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	if !handle.Local() {
		return nil, distribution.ErrManifestUnknownRevision{Name: pms.repositoryName.Name(), Revision: dgst}
	}
	return pms.localManifests.Get(handle.LocalContext(ctx), dgst, options...)
}

func (pms proxyManifestStore) Put(ctx context.Context, manifest distribution.Manifest, options ...distribution.ManifestServiceOption) (digest.Digest, error) {
	var d digest.Digest
	return d, distribution.ErrUnsupported
}

func (pms proxyManifestStore) Delete(ctx context.Context, dgst digest.Digest) error {
	return distribution.ErrUnsupported
}
