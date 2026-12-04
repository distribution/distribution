package handlers

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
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
