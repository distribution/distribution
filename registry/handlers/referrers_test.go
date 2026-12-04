package handlers

import (
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestReferrersDescriptorMediaTypes(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()
	repo, err := reference.WithName("test/referrer-types")
	checkErr(t, err, "creating repository name")
	pushScratch(t, env, repo)

	subject := digest.FromString("subject")
	prefix := env.server.URL + "/v2/" + repo.Name()
	referrersURL := prefix + "/referrers/" + subject.String()
	const artifactType = "application/vnd.example.sbom+json"
	imageDigest, mediaType, payload := referrerArtifactPayload(t, subject, artifactType, "artifact")
	putReferrersTestManifest(t, prefix, imageDigest.String(), mediaType, json.RawMessage(payload))

	indexDigests := make(map[digest.Digest]struct{})
	for _, mediaType := range []string{"", v1.MediaTypeImageIndex} {
		index := ocischema.ImageIndex{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: mediaType,
			Manifests: []v1.Descriptor{},
			Subject:   &v1.Descriptor{MediaType: v1.MediaTypeImageManifest, Digest: subject},
		}
		indexDigests[putReferrersTestManifest(t, prefix, "index", v1.MediaTypeImageIndex, index)] = struct{}{}
	}

	listed := getReferrersTestIndex(t, referrersURL).Manifests
	if len(listed) != 3 {
		t.Fatalf("referrers = %+v, want three descriptors", listed)
	}
	for _, descriptor := range listed {
		if descriptor.Digest == imageDigest {
			if descriptor.MediaType != v1.MediaTypeImageManifest || descriptor.ArtifactType != artifactType ||
				descriptor.Size != int64(len(payload)) || descriptor.Annotations["org.opencontainers.image.ref.name"] != "artifact" {
				t.Errorf("incorrect image manifest descriptor: %+v", descriptor)
			}
			continue
		}
		if _, ok := indexDigests[descriptor.Digest]; !ok || descriptor.MediaType != v1.MediaTypeImageIndex || descriptor.ArtifactType != "" {
			t.Errorf("incorrect image index descriptor: %+v", descriptor)
		}
	}

	filtered := getReferrersTestIndex(t, referrersURL+"?artifactType="+url.QueryEscape(artifactType)).Manifests
	if len(filtered) != 1 || filtered[0].Digest != imageDigest {
		t.Errorf("artifact type filter returned %+v, want image manifest %s", filtered, imageDigest)
	}
	filtered = getReferrersTestIndex(t, referrersURL+"?artifactType="+url.QueryEscape(v1.MediaTypeImageIndex)).Manifests
	if len(filtered) != 0 {
		t.Errorf("image index media type matched artifact type filter: %+v", filtered)
	}
}

func TestReferrersSurviveSubjectGC(t *testing.T) {
	env := newFilesystemTestEnv(t, true)
	defer env.Shutdown()
	repo, err := reference.WithName("test/referrers-gc")
	checkErr(t, err, "creating repository name")
	prefix := env.server.URL + "/v2/" + repo.Name()

	index := ocischema.ImageIndex{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: []v1.Descriptor{},
	}
	subject := putReferrersTestManifest(t, prefix, "subject", v1.MediaTypeImageIndex, index)
	pushScratch(t, env, repo)
	referrer, mediaType, payload := referrerArtifactPayload(t, subject, "application/vnd.example.gc", "kept")
	putReferrersTestManifest(t, prefix, "keep", mediaType, json.RawMessage(payload))

	repository, err := env.app.registry.Repository(t.Context(), repo)
	checkErr(t, err, "getting repository")
	manifests, err := repository.Manifests(t.Context())
	checkErr(t, err, "getting manifest service")
	counts := make(map[digest.Digest]int)
	err = manifests.(distribution.ManifestEnumerator).Enumerate(t.Context(), func(dgst digest.Digest) error {
		counts[dgst]++
		return nil
	})
	checkErr(t, err, "enumerating manifest revisions")
	if len(counts) != 2 || counts[subject] != 1 || counts[referrer] != 1 {
		t.Fatalf("enumerated revisions = %v, want subject and referrer once each", counts)
	}

	removed, err := httpDelete(prefix + "/manifests/subject")
	checkErr(t, err, "untagging subject")
	defer removed.Body.Close()
	checkResponse(t, "untagging subject", removed, http.StatusAccepted)
	checkErr(t, storage.MarkAndSweep(t.Context(), env.app.driver, env.app.registry, storage.GCOpts{
		RemoveUntagged: true,
		Quiet:          true,
	}), "garbage collecting untagged manifests")

	exists, err := manifests.Exists(t.Context(), subject)
	checkErr(t, err, "checking collected subject")
	if exists {
		t.Fatal("untagged subject survived garbage collection")
	}
	assertReferrer := func() {
		t.Helper()
		listed := getReferrersTestIndex(t, prefix+"/referrers/"+subject.String()).Manifests
		if len(listed) != 1 || listed[0].Digest != referrer {
			t.Fatalf("referrers = %+v, want tagged referrer %s", listed, referrer)
		}
	}
	assertReferrer()
	putReferrersTestManifest(t, prefix, "subject", v1.MediaTypeImageIndex, index)
	assertReferrer()
}

func TestReferrersLegacyTagUpgrade(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()
	repo, err := reference.WithName("test/referrers-upgrade")
	checkErr(t, err, "creating repository name")
	pushScratch(t, env, repo)
	prefix := env.server.URL + "/v2/" + repo.Name()
	const legacyType = "application/vnd.example.legacy+json"
	const nativeType = "application/vnd.example.native+json"

	for _, subject := range []digest.Digest{
		digest.FromString("subject"),
		digest.NewDigest(digest.SHA512, sha512.New()),
	} {
		t.Run(subject.Algorithm().String(), func(t *testing.T) {
			push := func(subject digest.Digest, artifactType, annotation string) digest.Digest {
				t.Helper()
				dgst, mediaType, body := referrerArtifactPayload(t, subject, artifactType, annotation)
				return putReferrersTestManifest(t, prefix, dgst.String(), mediaType, json.RawMessage(body))
			}
			legacy := push(subject, legacyType, "legacy")
			native := push(subject, nativeType, "native")
			wrongSubject := push(digest.FromString("other subject"), legacyType, "wrong subject")
			deleted := push(subject, legacyType, "later deleted")

			// Older registries stored the manifest and the client-maintained tag without a reverse link.
			link := fmt.Sprintf("/docker/registry/v2/repositories/%s/_manifests/revisions/%s/%s/_referrers/_%s/sha256/%s/link",
				repo.Name(), subject.Algorithm(), subject.Encoded(), url.QueryEscape(legacyType), legacy.Encoded())
			checkErr(t, env.app.driver.Delete(t.Context(), link), "removing native link from legacy fixture")
			index := ocischema.ImageIndex{
				Versioned: specs.Versioned{SchemaVersion: 2},
				MediaType: v1.MediaTypeImageIndex,
				Manifests: []v1.Descriptor{
					{Digest: legacy, MediaType: v1.MediaTypeImageManifest, ArtifactType: "stale metadata"},
					{Digest: native, MediaType: v1.MediaTypeImageManifest},
					{Digest: wrongSubject, MediaType: v1.MediaTypeImageManifest},
					{Digest: deleted, MediaType: v1.MediaTypeImageManifest},
				},
			}
			tag := subject.Algorithm().String() + "-" + subject.Encoded()[:64]
			putReferrersTestManifest(t, prefix, tag, v1.MediaTypeImageIndex, index)
			resp, err := httpDelete(prefix + "/manifests/" + deleted.String())
			checkErr(t, err, "deleting fallback index entry")
			defer resp.Body.Close()
			checkResponse(t, "deleting fallback index entry", resp, http.StatusAccepted)

			endpoint := prefix + "/referrers/" + subject.String()
			listed := getReferrersTestIndex(t, endpoint).Manifests
			got := make(map[digest.Digest]string)
			for _, descriptor := range listed {
				got[descriptor.Digest] = descriptor.ArtifactType
			}
			if len(listed) != 2 || got[legacy] != legacyType || got[native] != nativeType {
				t.Fatalf("referrers = %+v, want legacy %s and native %s once each", listed, legacy, native)
			}
			filtered := getReferrersTestIndex(t, endpoint+"?artifactType="+url.QueryEscape(legacyType)).Manifests
			if len(filtered) != 1 || filtered[0].Digest != legacy {
				t.Errorf("filtered referrers = %+v, want legacy referrer %s", filtered, legacy)
			}
		})
	}
}

func TestReferrersInvalidDigest(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()
	for _, invalid := range []string{"bogus", "sha256:abcd"} {
		t.Run(invalid, func(t *testing.T) {
			resp, err := http.Get(env.server.URL + "/v2/test/referrers/referrers/" + invalid)
			checkErr(t, err, "requesting referrers for invalid digest")
			defer resp.Body.Close()
			checkResponse(t, "requesting referrers for invalid digest", resp, http.StatusBadRequest)
			checkBodyHasErrorCodes(t, "requesting referrers for invalid digest", resp, errcode.ErrorCodeDigestInvalid)
		})
	}
}

func TestReferrersPullThroughCacheFallback(t *testing.T) {
	upstream := newTestEnv(t, true)
	defer upstream.Shutdown()
	repo, err := reference.WithName("test/referrers-cache")
	checkErr(t, err, "creating repository name")
	pushScratch(t, upstream, repo)
	prefix := upstream.server.URL + "/v2/" + repo.Name()
	subject := digest.FromString("subject")
	artifact, mediaType, payload := referrerArtifactPayload(t, subject, "application/vnd.example.cache", "upstream")
	putReferrersTestManifest(t, prefix, artifact.String(), mediaType, json.RawMessage(payload))
	tag := "sha256-" + subject.Encoded()
	index := ocischema.ImageIndex{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: []v1.Descriptor{{Digest: artifact, MediaType: mediaType, Size: int64(len(payload))}},
	}
	putReferrersTestManifest(t, prefix, tag, v1.MediaTypeImageIndex, index)
	if got := getReferrersTestIndex(t, prefix+"/referrers/"+subject.String()).Manifests; len(got) != 1 || got[0].Digest != artifact {
		t.Fatalf("upstream referrers = %+v, want %s", got, artifact)
	}

	config := upstream.config
	config.Proxy.RemoteURL = upstream.server.URL
	cache := newTestEnvWithConfig(t, &config)
	defer cache.Shutdown()
	t.Cleanup(func() { checkErr(t, cache.app.Shutdown(), "shutting down cache registry") })
	prefix = cache.server.URL + "/v2/" + repo.Name()

	assertUnavailable := func() {
		t.Helper()
		resp, err := http.Get(prefix + "/referrers/" + subject.String())
		checkErr(t, err, "requesting referrers through the cache")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("cache referrers returned %d, want %d to trigger fallback", resp.StatusCode, http.StatusNotFound)
		}
	}
	assertUnavailable()

	req, err := http.NewRequest(http.MethodGet, prefix+"/manifests/"+tag, nil)
	checkErr(t, err, "building fallback tag request")
	req.Header.Set("Accept", v1.MediaTypeImageIndex)
	resp, err := http.DefaultClient.Do(req)
	checkErr(t, err, "fetching fallback tag through the cache")
	defer resp.Body.Close()
	checkResponse(t, "fetching fallback tag through the cache", resp, http.StatusOK)
	var fallback v1.Index
	checkErr(t, json.NewDecoder(resp.Body).Decode(&fallback), "decoding fallback index")
	if len(fallback.Manifests) != 1 || fallback.Manifests[0].Digest != artifact {
		t.Fatalf("cache fallback index = %+v, want %s", fallback.Manifests, artifact)
	}

	req, err = http.NewRequest(http.MethodGet, prefix+"/manifests/"+artifact.String(), nil)
	checkErr(t, err, "building referrer request")
	req.Header.Set("Accept", mediaType)
	resp, err = http.DefaultClient.Do(req)
	checkErr(t, err, "fetching referrer through the cache")
	defer resp.Body.Close()
	checkResponse(t, "fetching referrer through the cache", resp, http.StatusOK)
	assertUnavailable()
}

func getReferrersTestIndex(t *testing.T, endpoint string) v1.Index {
	t.Helper()
	resp, err := http.Get(endpoint)
	checkErr(t, err, "listing referrers")
	defer resp.Body.Close()
	checkResponse(t, "listing referrers", resp, http.StatusOK)
	var index v1.Index
	checkErr(t, json.NewDecoder(resp.Body).Decode(&index), "decoding referrers response")
	return index
}

func putReferrersTestManifest(t *testing.T, repoURL, ref, mediaType string, manifest any) digest.Digest {
	t.Helper()
	resp := putManifest(t, "pushing referrers test manifest", repoURL+"/manifests/"+ref, mediaType, manifest)
	defer resp.Body.Close()
	checkResponse(t, "pushing referrers test manifest", resp, http.StatusCreated)
	dgst, err := digest.Parse(resp.Header.Get("Docker-Content-Digest"))
	checkErr(t, err, "parsing pushed manifest digest")
	return dgst
}
