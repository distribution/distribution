package storage

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// ReferrerResult represents a single referrer linked to a subject.
type ReferrerResult struct {
	Digest       digest.Digest
	ArtifactType string
}

// ReferenceService is a service to manage internal links from subjects back to
// their referrers.
type ReferenceService interface {
	// Link creates a link from a subject back to a referrer
	Link(ctx context.Context, artifactType string, referrer, subject digest.Digest) error

	// Referrers returns the descriptors of all manifests that reference the
	// given subject digest. If artifactType is non-empty, results are filtered
	// to only that type.
	Referrers(ctx context.Context, subject digest.Digest, artifactType string) ([]v1.Descriptor, error)
}

type referenceHandler struct {
	*blobStore
	repository distribution.Repository
	pathFn     func(name, artifactType string, referrer, subject digest.Digest) (string, error)
}

func (r *referenceHandler) Link(ctx context.Context, artifactType string, referrer, subject digest.Digest) error {
	path, err := r.pathFn(r.repository.Named().Name(), artifactType, referrer, subject)
	if err != nil {
		return err
	}

	return r.blobStore.link(ctx, path, referrer)
}

// Referrers returns descriptors for manifests available in this repository.
func (r *referenceHandler) Referrers(ctx context.Context, subject digest.Digest, artifactType string) ([]v1.Descriptor, error) {
	digests, err := r.linkedReferrers(ctx, subject, artifactType)
	if err != nil {
		return nil, err
	}

	manifests, err := r.repository.Manifests(ctx)
	if err != nil {
		return nil, err
	}

	legacy, err := r.legacyReferrers(ctx, manifests, subject)
	if err != nil {
		return nil, err
	}
	for _, descriptor := range legacy {
		if descriptor.Digest.Validate() == nil {
			digests = append(digests, descriptor.Digest)
		}
	}
	slices.Sort(digests)

	var descriptors []v1.Descriptor
	for _, dgst := range slices.Compact(digests) {
		manifest, err := manifests.Get(ctx, dgst)
		if err != nil {
			if _, missing := errors.AsType[distribution.ErrManifestUnknownRevision](err); missing {
				continue
			}
			return nil, fmt.Errorf("reading referrer %s: %w", dgst, err)
		}

		referrer, ok := manifest.(distribution.Referrer)
		if !ok || referrer.Subject() == nil || referrer.Subject().Digest != subject {
			continue
		}
		referrerType := referrer.Type()
		if artifactType != "" && referrerType != artifactType {
			continue
		}

		mediaType, payload, err := manifest.Payload()
		if err != nil {
			return nil, fmt.Errorf("reading referrer payload %s: %w", dgst, err)
		}
		descriptor := v1.Descriptor{
			Digest:       dgst,
			Size:         int64(len(payload)),
			MediaType:    mediaType,
			ArtifactType: referrerType,
		}
		switch m := manifest.(type) {
		case *ocischema.DeserializedManifest:
			descriptor.Annotations = m.Annotations
		case *ocischema.DeserializedImageIndex:
			descriptor.Annotations = m.Annotations
		}
		descriptors = append(descriptors, descriptor)
	}
	return descriptors, nil
}

// legacyReferrers reads the fallback tag clients maintained before the API was available.
func (r *referenceHandler) legacyReferrers(ctx context.Context, manifests distribution.ManifestService, subject digest.Digest) ([]v1.Descriptor, error) {
	encoded := subject.Encoded()
	tag := subject.Algorithm().String() + "-" + encoded[:min(len(encoded), 64)]
	descriptor, err := r.repository.Tags(ctx).Get(ctx, tag)
	if err != nil {
		if _, missing := errors.AsType[distribution.ErrTagUnknown](err); missing {
			return nil, nil
		}
		return nil, fmt.Errorf("looking up fallback referrers tag %s: %w", tag, err)
	}

	manifest, err := manifests.Get(ctx, descriptor.Digest)
	if err != nil {
		if _, missing := errors.AsType[distribution.ErrManifestUnknownRevision](err); missing {
			return nil, nil
		}
		return nil, fmt.Errorf("reading fallback referrers index %s: %w", tag, err)
	}
	index, ok := manifest.(*ocischema.DeserializedImageIndex)
	if !ok {
		return nil, nil
	}
	return index.Manifests, nil
}

// linkedReferrers enumerates reverse links for the subject in storage.
//
//	<repo>/_manifests/revisions/<subject-alg>/<subject-hex>/_referrers/_<artifactType>/<ref-alg>/<ref-hex>/link
func (r *referenceHandler) linkedReferrers(ctx context.Context, subject digest.Digest, artifactType string) ([]digest.Digest, error) {
	name := r.repository.Named().Name()

	// Build the base path: <repo>/_manifests/revisions/<subject>/_referrers/
	manifestPath, err := pathFor(manifestRevisionPathSpec{name: name, revision: subject})
	if err != nil {
		return nil, err
	}
	referrersRoot := path.Join(manifestPath, referrersDirectory)

	// List artifact type directories under _referrers/
	typeDirs, err := r.blobStore.driver.List(ctx, referrersRoot)
	if err != nil {
		// If the directory doesn't exist, there are no referrers.
		if isMissingPath(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing referrers: %w", err)
	}

	var digests []digest.Digest

	for _, typeDir := range typeDirs {
		dirName := path.Base(typeDir)
		if !strings.HasPrefix(dirName, "_") {
			continue
		}

		// Decode the artifact type: strip leading "_" and URL-unescape
		decodedType, err := url.QueryUnescape(dirName[1:])
		if err != nil {
			continue
		}

		// Filter by artifactType if requested
		if artifactType != "" && decodedType != artifactType {
			continue
		}

		// Walk the algorithm directories under this type dir to find link files.
		err = r.enumerateReferrerLinks(ctx, typeDir, &digests)
		if err != nil {
			return nil, err
		}
	}

	return digests, nil
}

// enumerateReferrerLinks reads <typeDir>/<algorithm>/<hex>/link entries.
func (r *referenceHandler) enumerateReferrerLinks(ctx context.Context, typeDir string, digests *[]digest.Digest) error {
	// List algorithm directories (e.g., "sha256")
	algDirs, err := r.blobStore.driver.List(ctx, typeDir)
	if err != nil {
		if isMissingPath(err) {
			return nil
		}
		return err
	}

	for _, algDir := range algDirs {
		alg := path.Base(algDir)

		// List hex digest directories
		hexDirs, err := r.blobStore.driver.List(ctx, algDir)
		if err != nil {
			if isMissingPath(err) {
				continue
			}
			return err
		}

		for _, hexDir := range hexDirs {
			hex := path.Base(hexDir)
			linkPath := path.Join(hexDir, "link")

			referrerDigest, err := r.blobStore.readlink(ctx, linkPath)
			if err != nil {
				if isMissingPath(err) {
					continue
				}
				return err
			}

			// Verify consistency
			expected := digest.NewDigestFromEncoded(digest.Algorithm(alg), hex)
			if referrerDigest != expected {
				continue
			}

			*digests = append(*digests, referrerDigest)
		}
	}

	return nil
}

func isMissingPath(err error) bool {
	_, ok := errors.AsType[driver.PathNotFoundError](err)
	return ok
}

// NewReferenceEnumerator creates a ReferenceService that can enumerate
// referrers for a given repository using the storage driver directly.
func NewReferenceEnumerator(d driver.StorageDriver, repo distribution.Repository) ReferenceService {
	return &referenceHandler{
		blobStore:  &blobStore{driver: d},
		repository: repo,
		pathFn:     subjectReferrerLinkPath,
	}
}

// subjectReferrerLinkPath provides the path to the subject's referrer link
func subjectReferrerLinkPath(name, mediaType string, referrer, subject digest.Digest) (string, error) {
	return pathFor(subjectReferrerLinkPathSpec{name: name, mediaType: mediaType, referrer: referrer, subject: subject})
}
