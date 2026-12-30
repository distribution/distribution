package storage

import (
	"bytes"
	"context"
	"encoding/hex"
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
	content, err := encodeReferrerDescriptor(desc)
	if err != nil {
		return err
	}
	return r.driver.PutContent(ctx, key, content)
}

const (
	nativeCursor = "native."
	legacyCursor = "legacy."
	// Bound consumed candidates even if all are stale or fail the filter.
	// Verification can read one lookahead candidate, which the next page
	// retries. Drivers may list entries before the walk callback runs.
	referrerPageCandidates = 100
)

// Referrers visits native records first, then reads the legacy fallback index
// for entries that have no native record.
func (ms *manifestStore) Referrers(ctx context.Context, tags distribution.TagService, subject digest.Digest, artifactType, cursor string, limit int) ([]v1.Descriptor, string, error) {
	if limit < 1 {
		return nil, "", fmt.Errorf("referrers page size must be positive")
	}
	root, err := pathFor(subjectReferrersPathSpec{name: ms.references.name, subject: subject})
	if err != nil {
		return nil, "", err
	}
	prefix := root
	if artifactType != "" {
		prefix = path.Join(root, artifactTypeKey(artifactType))
	}

	var nativeAfter string
	var legacyAfter digest.Digest
	if key, ok := strings.CutPrefix(cursor, nativeCursor); ok {
		bucket, record, split := strings.Cut(key, "/")
		if !split || !validReferrerBucket(bucket) || strings.Contains(record, "/") {
			return nil, "", distribution.ErrInvalidReferrersCursor
		}
		if _, valid := referrerKeyDigest(record); !valid {
			return nil, "", distribution.ErrInvalidReferrersCursor
		}
		nativeAfter = path.Join(root, bucket, record)
		if !strings.HasPrefix(nativeAfter, prefix+"/") {
			return nil, "", distribution.ErrInvalidReferrersCursor
		}
	} else if after, ok := strings.CutPrefix(cursor, legacyCursor); ok {
		legacyAfter, err = digest.Parse(after)
		if err != nil {
			return nil, "", distribution.ErrInvalidReferrersCursor
		}
	} else if cursor != "" {
		return nil, "", distribution.ErrInvalidReferrersCursor
	}

	page := referrerPage{limit: min(limit, referrerPageCandidates), lastConsumed: cursor}
	if legacyAfter == "" {
		err := ms.blobStore.driver.Walk(ctx, prefix, func(file driver.FileInfo) error {
			key := file.Path()
			if page.next != "" {
				return driver.ErrFilledBuffer
			}
			if file.IsDir() || key <= nativeAfter {
				return nil
			}
			relative, underRoot := strings.CutPrefix(key, root+"/")
			bucket, record, split := strings.Cut(relative, "/")
			if !underRoot || !split || !validReferrerBucket(bucket) || strings.Contains(record, "/") {
				return nil
			}
			dgst, ok := referrerKeyDigest(record)
			if !ok {
				return nil
			}
			desc, size, err := ms.referrerDescriptor(ctx, key, subject, dgst)
			if err != nil {
				return fmt.Errorf("reading referrer %s: %w", dgst, err)
			}
			position := nativeCursor + relative
			if !page.consumeCandidate(desc, size, position) {
				return driver.ErrFilledBuffer
			}
			return nil
		}, driver.WithStartAfterFile(nativeAfter))
		if err != nil && !isMissingPath(err) {
			return nil, "", err
		}
		if page.next != "" {
			return page.descriptors, page.next, nil
		}
	}

	legacy, err := legacyReferrers(ctx, ms, tags, subject)
	if err != nil {
		return nil, "", err
	}
	// The fallback index is loaded in full. Sort its digests so the cursor
	// resumes in the same order regardless of the index order.
	digests := make([]digest.Digest, 0, len(legacy))
	for _, desc := range legacy {
		if desc.Digest > legacyAfter && desc.Digest.Validate() == nil {
			digests = append(digests, desc.Digest)
		}
	}
	slices.Sort(digests)
	for _, dgst := range slices.Compact(digests) {
		desc, size, err := ms.referrerDescriptor(ctx, "", subject, dgst)
		if err != nil {
			return nil, "", fmt.Errorf("reading legacy referrer %s: %w", dgst, err)
		}
		if desc.Digest != "" {
			if artifactType != "" && desc.ArtifactType != artifactType {
				desc = v1.Descriptor{}
			} else {
				key, err := pathFor(subjectReferrerLinkPathSpec{
					name: ms.references.name, subject: subject, referrer: dgst, mediaType: desc.ArtifactType,
				})
				if err != nil {
					return nil, "", err
				}
				if _, err := ms.blobStore.driver.Stat(ctx, key); err == nil {
					desc = v1.Descriptor{}
				} else if !isMissingPath(err) {
					return nil, "", err
				}
			}
		}
		if !page.consumeCandidate(desc, size, legacyCursor+dgst.String()) {
			break
		}
	}
	return page.descriptors, page.next, nil
}

type referrerPage struct {
	descriptors  []v1.Descriptor
	lastConsumed string
	next         string
	bytes        int
	candidates   int
	limit        int
}

// consumeCandidate advances the cursor even when a candidate has no descriptor.
func (p *referrerPage) consumeCandidate(desc v1.Descriptor, size int, position string) bool {
	if p.candidates == referrerPageCandidates ||
		(desc.Digest != "" && len(p.descriptors) > 0 && (len(p.descriptors) == p.limit || p.bytes+size > referrerPageBytes)) {
		p.next = p.lastConsumed
		return false
	}
	p.candidates++
	p.lastConsumed = position
	if desc.Digest != "" {
		p.bytes += size
		p.descriptors = append(p.descriptors, desc)
	}
	return true
}

func validReferrerBucket(name string) bool {
	if len(name) != 64 || name != strings.ToLower(name) {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

func (ms *manifestStore) revisionPublished(ctx context.Context, dgst digest.Digest) (bool, error) {
	// The repository revision publishes the reverse record. On a cache miss
	// the manifest operation checks that revision. With a descriptor cache
	// we also check storage, since a removed revision can still be cached.
	if ms.repository.descriptorCache == nil && ms.repository.registry.blobDescriptorServiceFactory == nil {
		return true, nil
	}
	revision, err := manifestRevisionLinkPath(ms.repository.Named().Name(), dgst)
	if err != nil {
		return false, err
	}
	_, err = ms.blobStore.driver.Stat(ctx, revision)
	if isMissingPath(err) {
		return false, nil
	}
	return err == nil, err
}

func (ms *manifestStore) referrerDescriptor(ctx context.Context, key string, subject, dgst digest.Digest) (v1.Descriptor, int, error) {
	published, err := ms.revisionPublished(ctx, dgst)
	if err != nil || !published {
		return v1.Descriptor{}, 0, err
	}
	if key != "" {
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
	content, err := encodeReferrerDescriptor(desc)
	return desc, len(content), err
}

func encodeReferrerDescriptor(desc v1.Descriptor) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(desc)
	return buf.Bytes(), err
}

// describeStoredReferrer uses the bytes that determine the manifest digest.
// OCI decoders tolerate legacy field shapes. ValidateReferrerMetadata applies
// stricter rules to HTTP uploads before they reach storage.
func describeStoredReferrer(mediaType string, payload []byte) (digest.Digest, v1.Descriptor, error) {
	var raw struct {
		Subject      json.RawMessage   `json:"subject"`
		ArtifactType json.RawMessage   `json:"artifactType"`
		Annotations  map[string]string `json:"annotations"`
		Config       struct {
			MediaType string `json:"mediaType"`
		} `json:"config"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return "", v1.Descriptor{}, err
	}
	var subject *v1.Descriptor
	if err := json.Unmarshal(raw.Subject, &subject); err != nil || subject == nil {
		return "", v1.Descriptor{}, nil
	}
	if err := subject.Digest.Validate(); err != nil {
		return "", v1.Descriptor{}, err
	}
	var artifactType string
	_ = json.Unmarshal(raw.ArtifactType, &artifactType)
	if artifactType == "" && mediaType == v1.MediaTypeImageManifest {
		artifactType = raw.Config.MediaType
	}
	return subject.Digest, v1.Descriptor{
		MediaType: mediaType, Size: int64(len(payload)), ArtifactType: artifactType, Annotations: raw.Annotations,
	}, nil
}

func describeReferrer(referrer distribution.Referrer, dgst digest.Digest, mediaType string, size int) v1.Descriptor {
	return v1.Descriptor{
		Digest: dgst, Size: int64(size), MediaType: mediaType,
		ArtifactType: referrer.Type(), Annotations: referrer.ReferrerAnnotations(),
	}
}

func legacyReferrers(ctx context.Context, manifests *manifestStore, tags distribution.TagService, subject digest.Digest) ([]v1.Descriptor, error) {
	encoded := subject.Encoded()
	tag := subject.Algorithm().String() + "-" + encoded[:min(len(encoded), 64)]
	descriptor, err := tags.Get(ctx, tag)
	if err != nil {
		if _, missing := errors.AsType[distribution.ErrTagUnknown](err); missing {
			return nil, nil
		}
		return nil, fmt.Errorf("looking up fallback referrers tag %s: %w", tag, err)
	}
	published, err := manifests.revisionPublished(ctx, descriptor.Digest)
	if err != nil || !published {
		return nil, err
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
	if missing, ok := errors.AsType[driver.PathNotFoundError](err); ok && missing.Path == root {
		return nil
	}
	return err
}

func collectNativeReferrerEdges(ctx context.Context, d driver.StorageDriver, name string, manifests distribution.ManifestService, revisions map[digest.Digest]struct{}) (map[digest.Digest][]digest.Digest, error) {
	edges := make(map[digest.Digest][]digest.Digest)
	targets := make(map[digest.Digest]digest.Digest)
	err := walkReferrerRecords(ctx, d, name, func(_ string, subject, referrer digest.Digest) error {
		if _, exists := revisions[referrer]; !exists {
			if revisions != nil {
				return nil
			}
			exists, err := manifests.Exists(ctx, referrer)
			if err != nil || !exists {
				return err
			}
		}
		target, found := targets[subject]
		if !found {
			linkPath, err := manifestRevisionLinkPath(name, subject)
			if err != nil {
				return err
			}
			content, err := d.GetContent(ctx, linkPath)
			if isMissingPath(err) {
				targets[subject] = ""
				return nil
			}
			if err != nil {
				return err
			}
			target, err = digest.Parse(string(content))
			if err != nil {
				return fmt.Errorf("invalid digest in manifest revision link %s: %w", linkPath, err)
			}
			targets[subject] = target
		}
		if target == "" {
			return nil
		}
		if _, exists := revisions[target]; !exists {
			if revisions != nil {
				return nil
			}
			exists, err := manifests.Exists(ctx, target)
			if err != nil || !exists {
				return err
			}
		}
		edges[target] = append(edges[target], referrer)
		return nil
	})
	return edges, err
}
