package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

const referrerPageBytes = 4 * 1024 * 1024

type referenceHandler struct {
	*blobStore
	name string
}

func artifactTypeKey(artifactType string) string {
	return digest.FromString(artifactType).Encoded()
}

func (r *referenceHandler) link(ctx context.Context, subject digest.Digest, desc v1.Descriptor) error {
	key, err := pathFor(subjectReferrerLinkPathSpec{
		name: r.name, mediaType: desc.ArtifactType, referrer: desc.Digest, subject: subject,
	})
	if err != nil {
		return err
	}
	content, err := json.Marshal(desc)
	if err != nil {
		return err
	}
	return r.putContent(ctx, key, content)
}

// Referrers lists a bounded page, ordered by digest. Legacy candidates are
// verified against their manifests since fallback index metadata can be stale.
func (ms *manifestStore) Referrers(ctx context.Context, tags distribution.TagService, subject digest.Digest, artifactType string, after digest.Digest, limit int) ([]v1.Descriptor, digest.Digest, error) {
	if limit < 1 {
		return nil, "", fmt.Errorf("referrers page size must be positive")
	}
	links, err := ms.references.links(ctx, subject, artifactType)
	if err != nil {
		return nil, "", err
	}

	legacy, err := legacyReferrers(ctx, ms, tags, subject)
	if err != nil {
		return nil, "", err
	}
	for _, desc := range legacy {
		if _, indexed := links[desc.Digest]; !indexed && desc.Digest.Validate() == nil {
			links[desc.Digest] = ""
		}
	}

	digests := make([]digest.Digest, 0, len(links))
	for dgst := range links {
		if dgst > after {
			digests = append(digests, dgst)
		}
	}
	slices.Sort(digests)

	result := make([]v1.Descriptor, 0, min(limit, len(digests)))
	var bytes int
	for _, dgst := range digests {
		desc, size, err := ms.referrerDescriptor(ctx, links[dgst], subject, dgst)
		if err != nil {
			return nil, "", fmt.Errorf("reading referrer %s: %w", dgst, err)
		}
		if desc.Digest == "" || (artifactType != "" && desc.ArtifactType != artifactType) {
			continue
		}
		if len(result) > 0 && (len(result) == limit || bytes+size > referrerPageBytes) {
			return result, result[len(result)-1].Digest, nil
		}
		bytes += size
		result = append(result, desc)
	}
	return result, "", nil
}

func (ms *manifestStore) referrerDescriptor(ctx context.Context, key string, subject, dgst digest.Digest) (v1.Descriptor, int, error) {
	if key != "" {
		// GC may remove a revision while a descriptor remains cached.
		if ms.repository.descriptorCache != nil || ms.repository.registry.blobDescriptorServiceFactory != nil {
			revision, err := manifestRevisionLinkPath(ms.repository.Named().Name(), dgst)
			if err != nil {
				return v1.Descriptor{}, 0, err
			}
			if _, err := ms.blobStore.driver.Stat(ctx, revision); err != nil {
				if isMissingPath(err) {
					return v1.Descriptor{}, 0, nil
				}
				return v1.Descriptor{}, 0, err
			}
		}
		exists, err := ms.Exists(ctx, dgst)
		if err != nil || !exists {
			return v1.Descriptor{}, 0, err
		}
		content, err := ms.blobStore.driver.GetContent(ctx, key)
		if err != nil {
			if isMissingPath(err) {
				return v1.Descriptor{}, 0, nil
			}
			return v1.Descriptor{}, 0, err
		}
		var desc v1.Descriptor
		if err := json.Unmarshal(content, &desc); err != nil {
			return v1.Descriptor{}, 0, err
		}
		if desc.Digest != dgst || artifactTypeKey(desc.ArtifactType) != path.Base(path.Dir(key)) {
			return v1.Descriptor{}, 0, fmt.Errorf("inconsistent reverse record")
		}
		return desc, len(content), nil
	}

	manifest, err := ms.Get(ctx, dgst)
	if err != nil {
		if _, missing := errors.AsType[distribution.ErrManifestUnknownRevision](err); missing {
			return v1.Descriptor{}, 0, nil
		}
		return v1.Descriptor{}, 0, err
	}
	referrer, ok := manifest.(distribution.Referrer)
	if !ok || referrer.Subject() == nil || referrer.Subject().Digest != subject {
		return v1.Descriptor{}, 0, nil
	}
	mediaType, payload, err := manifest.Payload()
	if err != nil {
		return v1.Descriptor{}, 0, err
	}
	desc := describeReferrer(referrer, dgst, mediaType, len(payload))
	content, err := json.Marshal(desc)
	return desc, len(content), err
}

func describeReferrer(referrer distribution.Referrer, dgst digest.Digest, mediaType string, size int) v1.Descriptor {
	return v1.Descriptor{
		Digest: dgst, Size: int64(size), MediaType: mediaType,
		ArtifactType: referrer.Type(), Annotations: referrer.ReferrerAnnotations(),
	}
}

func legacyReferrers(ctx context.Context, manifests distribution.ManifestService, tags distribution.TagService, subject digest.Digest) ([]v1.Descriptor, error) {
	encoded := subject.Encoded()
	tag := subject.Algorithm().String() + "-" + encoded[:min(len(encoded), 64)]
	descriptor, err := tags.Get(ctx, tag)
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

func (r *referenceHandler) links(ctx context.Context, subject digest.Digest, artifactType string) (map[digest.Digest]string, error) {
	root, err := pathFor(subjectReferrersPathSpec{name: r.name, subject: subject})
	if err != nil {
		return nil, err
	}
	buckets := []string{path.Join(root, artifactTypeKey(artifactType))}
	if artifactType == "" {
		buckets, err = listReferrers(ctx, r.driver, root)
		if err != nil {
			return nil, err
		}
	}
	links := make(map[digest.Digest]string)
	for _, bucket := range buckets {
		keys, err := listReferrers(ctx, r.driver, bucket)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if dgst, ok := referrerKeyDigest(key); ok {
				links[dgst] = key
			}
		}
	}
	return links, nil
}

func listReferrers(ctx context.Context, d driver.StorageDriver, prefix string) ([]string, error) {
	keys, err := d.List(ctx, prefix)
	if isMissingPath(err) {
		return nil, nil
	}
	return keys, err
}

func referrerKeyDigest(key string) (digest.Digest, bool) {
	algorithm, hex, found := strings.Cut(path.Base(key), "_")
	dgst := digest.NewDigestFromEncoded(digest.Algorithm(algorithm), hex)
	return dgst, found && dgst.Validate() == nil
}

func isMissingPath(err error) bool {
	_, ok := errors.AsType[driver.PathNotFoundError](err)
	return ok
}

// walkReferrerRecords enumerates native records during offline maintenance.
func walkReferrerRecords(ctx context.Context, d driver.StorageDriver, name string, visit func(string, digest.Digest, digest.Digest) error) error {
	root, err := pathFor(referrersRootPathSpec{name: name})
	if err != nil {
		return err
	}
	err = d.Walk(ctx, root, func(file driver.FileInfo) error {
		if file.IsDir() {
			return nil
		}
		key := file.Path()
		fields := strings.Split(strings.TrimPrefix(key, root+"/"), "/")
		if len(fields) != 4 {
			return nil
		}
		subject := digest.NewDigestFromEncoded(digest.Algorithm(fields[0]), fields[1])
		referrer, ok := referrerKeyDigest(key)
		if !ok || subject.Validate() != nil {
			return nil
		}
		return visit(key, subject, referrer)
	})
	if isMissingPath(err) {
		return nil
	}
	return err
}
