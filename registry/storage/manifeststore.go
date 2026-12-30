package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/manifest/manifestlist"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/manifest/schema2"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// A ManifestHandler gets and puts manifests of a particular type.
type ManifestHandler interface {
	// Unmarshal unmarshals the manifest from a byte slice.
	Unmarshal(ctx context.Context, dgst digest.Digest, content []byte) (distribution.Manifest, error)

	// Put creates or updates the given manifest returning the manifest digest.
	Put(ctx context.Context, manifest distribution.Manifest, skipDependencyVerification bool) (digest.Digest, error)
}

// SkipLayerVerification allows a manifest to be Put before its
// layers are on the filesystem
func SkipLayerVerification() distribution.ManifestServiceOption {
	return skipLayerOption{}
}

type skipLayerOption struct{}

func (o skipLayerOption) Apply(m distribution.ManifestService) error {
	if ms, ok := m.(*manifestStore); ok {
		ms.skipDependencyVerification = true
		return nil
	}
	return fmt.Errorf("skip layer verification only valid for manifestStore")
}

// SkipReferrerIndexing disables native reverse records for replicated manifests.
func SkipReferrerIndexing() distribution.ManifestServiceOption { return skipReferrerIndexOption{} }

type skipReferrerIndexOption struct{}

func (skipReferrerIndexOption) Apply(m distribution.ManifestService) error {
	ms, ok := m.(*manifestStore)
	if !ok {
		return fmt.Errorf("skip referrer indexing only valid for manifestStore")
	}
	ms.manifestListHandler.references = nil
	ms.ocischemaHandler.references = nil
	return nil
}

type manifestStore struct {
	references *referenceHandler
	repository *repository
	blobStore  *linkedBlobStore
	ctx        context.Context

	skipDependencyVerification bool

	schema2Handler        ManifestHandler
	manifestListHandler   *manifestListHandler
	ocischemaHandler      *ocischemaManifestHandler
	ocischemaIndexHandler ManifestHandler
}

var _ distribution.ManifestService = &manifestStore{}

func (ms *manifestStore) Exists(ctx context.Context, dgst digest.Digest) (bool, error) {
	dcontext.GetLogger(ctx).Debug("(*manifestStore).Exists")

	_, err := ms.blobStore.Stat(ctx, dgst)
	if err != nil {
		if err == distribution.ErrBlobUnknown {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

func (ms *manifestStore) Get(ctx context.Context, dgst digest.Digest, options ...distribution.ManifestServiceOption) (distribution.Manifest, error) {
	dcontext.GetLogger(ms.ctx).Debug("(*manifestStore).Get")

	// TODO(stevvooe): Need to check descriptor from above to ensure that the
	// mediatype is as we expect for the manifest store.

	content, err := ms.blobStore.Get(ctx, dgst)
	if err != nil {
		if err == distribution.ErrBlobUnknown {
			return nil, distribution.ErrManifestUnknownRevision{
				Name:     ms.repository.Named().Name(),
				Revision: dgst,
			}
		}

		return nil, err
	}

	// versioned is a minimal representation of a manifest with version and mediatype.
	var versioned struct {
		specs.Versioned

		// MediaType is the media type of this schema.
		MediaType string `json:"mediaType,omitempty"`
	}
	if err = json.Unmarshal(content, &versioned); err != nil {
		return nil, err
	}

	switch versioned.SchemaVersion {
	case 2:
		// This can be an image manifest or a manifest list
		switch versioned.MediaType {
		case schema2.MediaTypeManifest:
			return ms.schema2Handler.Unmarshal(ctx, dgst, content)
		case v1.MediaTypeImageManifest:
			return ms.ocischemaHandler.Unmarshal(ctx, dgst, content)
		case manifestlist.MediaTypeManifestList:
			return ms.manifestListHandler.Unmarshal(ctx, dgst, content)
		case v1.MediaTypeImageIndex:
			return ms.ocischemaIndexHandler.Unmarshal(ctx, dgst, content)
		case "":
			// An OCI index has a manifests array, which may be empty.
			res, err := ms.ocischemaIndexHandler.Unmarshal(ctx, dgst, content)
			index, _ := res.(*ocischema.DeserializedImageIndex)
			if err != nil || index == nil {
				return ms.ocischemaHandler.Unmarshal(ctx, dgst, content)
			}
			if index.Manifests != nil {
				return index, nil
			}

			image, err := ms.ocischemaHandler.Unmarshal(ctx, dgst, content)
			if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && hasLegacyIndexFields(content) {
				return index, nil
			}
			return image, err
		default:
			return nil, distribution.ErrManifestVerification{fmt.Errorf("unrecognized manifest content type %s", versioned.MediaType)}
		}
	}

	return nil, fmt.Errorf("unrecognized manifest schema version %d", versioned.SchemaVersion)
}

// Older registries accepted indexes without a manifests array when the last
// config and layers values were null or absent. Only consider this after a
// successful index decode and a type error decoding the same bytes as an image.
func hasLegacyIndexFields(content []byte) bool {
	// Pointers intentionally treat null like an absent field, as the old validator did.
	var doc struct {
		Config *json.RawMessage `json:"config"`
		Layers *json.RawMessage `json:"layers"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return false
	}
	return doc.Config == nil && doc.Layers == nil
}

func (ms *manifestStore) Put(ctx context.Context, manifest distribution.Manifest, options ...distribution.ManifestServiceOption) (digest.Digest, error) {
	dcontext.GetLogger(ms.ctx).Debug("(*manifestStore).Put")

	for _, option := range options {
		if opt, ok := option.(distribution.WithManifestDigestAlgorithmOption); ok {
			if opt.Algorithm != "" {
				if !opt.Algorithm.Available() {
					return "", digest.ErrDigestUnsupported
				}
				ctx = WithPutDigestAlgorithm(ctx, opt.Algorithm)
			}
		}
	}

	switch manifest.(type) {
	case *schema2.DeserializedManifest:
		return ms.schema2Handler.Put(ctx, manifest, ms.skipDependencyVerification)
	case *ocischema.DeserializedManifest:
		return ms.ocischemaHandler.Put(ctx, manifest, ms.skipDependencyVerification)
	case *manifestlist.DeserializedManifestList:
		return ms.manifestListHandler.Put(ctx, manifest, ms.skipDependencyVerification)
	case *ocischema.DeserializedImageIndex:
		return ms.ocischemaIndexHandler.Put(ctx, manifest, ms.skipDependencyVerification)
	}

	return "", fmt.Errorf("unrecognized manifest type %T", manifest)
}

// Delete removes the revision of the specified manifest.
func (ms *manifestStore) Delete(ctx context.Context, dgst digest.Digest) error {
	dcontext.GetLogger(ms.ctx).Debug("(*manifestStore).Delete")
	return ms.blobStore.Delete(ctx, dgst)
}

func (ms *manifestStore) Enumerate(ctx context.Context, ingester func(digest.Digest) error) error {
	err := ms.blobStore.Enumerate(ctx, func(dgst digest.Digest) error {
		err := ingester(dgst)
		if err != nil {
			return err
		}
		return nil
	})
	return err
}
