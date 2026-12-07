package storage

import (
	"context"
	"fmt"
	"net/url"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
)

// ocischemaManifestHandler is a ManifestHandler that covers ocischema manifests.
type ocischemaManifestHandler struct {
	repository   distribution.Repository
	blobStore    *linkedBlobStore
	ctx          context.Context
	manifestURLs manifestURLs
	references   *referenceHandler
}

var _ ManifestHandler = &ocischemaManifestHandler{}

func (ms *ocischemaManifestHandler) Unmarshal(ctx context.Context, dgst digest.Digest, content []byte) (distribution.Manifest, error) {
	dcontext.GetLogger(ms.ctx).Debug("(*ocischemaManifestHandler).Unmarshal")

	m := &ocischema.DeserializedManifest{}
	if err := m.UnmarshalJSON(content); err != nil {
		return nil, err
	}

	return m, nil
}

func (ms *ocischemaManifestHandler) Put(ctx context.Context, manifest distribution.Manifest, skipDependencyVerification bool) (digest.Digest, error) {
	dcontext.GetLogger(ms.ctx).Debug("(*ocischemaManifestHandler).Put")

	m, ok := manifest.(*ocischema.DeserializedManifest)
	if !ok {
		return "", fmt.Errorf("non-ocischema manifest put to ocischemaManifestHandler: %T", manifest)
	}

	if err := ms.verifyManifest(ms.ctx, *m, skipDependencyVerification); err != nil {
		return "", err
	}

	mt, payload, err := manifest.Payload()
	if err != nil {
		return "", err
	}

	return putManifest(ctx, ms.blobStore, ms.references, manifest, mt, payload)
}

func putManifest(ctx context.Context, blobStore *linkedBlobStore, references *referenceHandler, manifest distribution.Manifest, mediaType string, payload []byte) (digest.Digest, error) {
	var subject digest.Digest
	var desc v1.Descriptor
	if _, ok := manifest.(distribution.Referrer); references != nil && ok {
		var err error
		subject, desc, err = describeStoredReferrer(mediaType, payload)
		if err != nil {
			return "", err
		}
	}
	if subject == "" {
		revision, err := blobStore.Put(ctx, mediaType, payload)
		if err != nil {
			dcontext.GetLogger(ctx).Errorf("error putting payload into blobstore: %v", err)
			return "", err
		}
		return revision.Digest, nil
	}

	revision, err := blobStore.storeContent(ctx, mediaType, payload)
	if err != nil {
		dcontext.GetLogger(ctx).Errorf("error putting payload into blobstore: %v", err)
		return "", err
	}

	// The reverse record is visible only after publish writes the repository revision.
	desc.Digest = revision.Digest
	if err := references.link(ctx, subject, desc); err != nil {
		return "", err
	}
	if err := blobStore.publish(ctx, revision); err != nil {
		return "", err
	}

	return revision.Digest, nil
}

// verifyManifest ensures that the manifest content is valid from the
// perspective of the registry. As a policy, the registry only tries to store
// valid content, leaving trust policies of that content up to consumers.
func (ms *ocischemaManifestHandler) verifyManifest(ctx context.Context, mnfst ocischema.DeserializedManifest, skipDependencyVerification bool) error {
	var errs distribution.ErrManifestVerification

	if mnfst.Manifest.SchemaVersion != 2 {
		return fmt.Errorf("unrecognized manifest schema version %d", mnfst.Manifest.SchemaVersion)
	}

	if skipDependencyVerification {
		return nil
	}

	manifestService, err := ms.repository.Manifests(ctx)
	if err != nil {
		return err
	}

	blobsService := ms.repository.Blobs(ctx)

	references := mnfst.References()
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(DefaultManifestVerificationConcurrencyLimit)
	results := make([][]error, len(references))

	for i, descriptor := range references {
		i, descriptor := i, descriptor
		g.Go(func() error {
			var localErrs []error
			err := descriptor.Digest.Validate()
			if err != nil {
				localErrs = append(localErrs, err, distribution.ErrManifestBlobUnknown{Digest: descriptor.Digest})
				results[i] = localErrs
				return nil
			}

			switch descriptor.MediaType {
			case v1.MediaTypeImageLayer, v1.MediaTypeImageLayerGzip, v1.MediaTypeImageLayerNonDistributable, v1.MediaTypeImageLayerNonDistributableGzip: //nolint:staticcheck // Ignore SA1019 v1.MediaTypeImageLayerNonDistributable is deprecated, it is used for backwards compatibility
				allow := ms.manifestURLs.allow
				deny := ms.manifestURLs.deny
				for _, u := range descriptor.URLs {
					var pu *url.URL
					pu, err = url.Parse(u)
					if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Fragment != "" || (allow != nil && !allow.MatchString(u)) || (deny != nil && deny.MatchString(u)) {
						err = errInvalidURL
						break
					}
				}
				if err == nil {
					// check the presence if it is normal layer or
					// there is no urls for non-distributable
					if len(descriptor.URLs) == 0 ||
						(descriptor.MediaType == v1.MediaTypeImageLayer || descriptor.MediaType == v1.MediaTypeImageLayerGzip) {

						_, err = blobsService.Stat(gCtx, descriptor.Digest)
					}
				}

			case v1.MediaTypeImageManifest:
				var exists bool
				exists, err = manifestService.Exists(gCtx, descriptor.Digest)
				if err != nil || !exists {
					err = distribution.ErrBlobUnknown // just coerce to unknown.
				}

				if err != nil {
					dcontext.GetLogger(ms.ctx).WithError(err).Debugf("failed to ensure exists of %v in manifest service", descriptor.Digest)
				}
				fallthrough // double check the blob store.
			default:
				// check the presence
				_, err = blobsService.Stat(gCtx, descriptor.Digest)
			}

			if err != nil {
				if err != distribution.ErrBlobUnknown {
					localErrs = append(localErrs, err)
				}

				// On error here, we always append unknown blob errors.
				localErrs = append(localErrs, distribution.ErrManifestBlobUnknown{Digest: descriptor.Digest})
			}

			results[i] = localErrs
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	for _, localErrs := range results {
		errs = append(errs, localErrs...)
	}

	if len(errs) != 0 {
		return errs
	}

	return nil
}
