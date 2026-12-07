package handlers

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/notifications"
	"github.com/distribution/distribution/v3/registry/api/errcode"
	repositorymiddleware "github.com/distribution/distribution/v3/registry/middleware/repository"
	"github.com/distribution/distribution/v3/registry/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/factory"
	"github.com/distribution/reference"
	events "github.com/docker/go-events"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestReferrersAPI(t *testing.T) {
	env := newTestEnv(t, true)
	defer env.Shutdown()

	repo, err := reference.WithName("test/referrers")
	checkErr(t, err, "creating repository name")
	subject := testManifestAPISchema2(t, env, repo, "subject-tag")
	pushScratch(t, env, repo)

	const artifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	artifactDigest, mediaType, payload := referrerArtifactPayload(t, subject.dgst, artifactType, "artifact")
	repoURL := env.server.URL + "/v2/" + repo.Name()
	putReferrersTestManifest(t, repoURL, artifactDigest.String(), mediaType, json.RawMessage(payload))

	endpoint := repoURL + "/referrers/" + subject.dgst.String()
	index := getReferrersTestIndex(t, endpoint)
	if len(index.Manifests) != 1 {
		t.Fatalf("expected 1 referrer, got %d", len(index.Manifests))
	}
	got := index.Manifests[0]
	if got.Digest != artifactDigest || got.ArtifactType != artifactType || got.MediaType != mediaType {
		t.Errorf("unexpected referrer descriptor: %+v", got)
	}

	filtered := getReferrersTestIndex(t, endpoint+"?artifactType="+url.QueryEscape(artifactType))
	if len(filtered.Manifests) != 1 || filtered.Manifests[0].Digest != artifactDigest {
		t.Errorf("matching filter returned %+v, want %s", filtered.Manifests, artifactDigest)
	}

	noMatch := getReferrersTestIndex(t, endpoint+"?artifactType=application/vnd.example.nope")
	if len(noMatch.Manifests) != 0 {
		t.Errorf("non-matching filter returned %+v, want no referrers", noMatch.Manifests)
	}

	noReferrers := getReferrersTestIndex(t, repoURL+"/referrers/"+artifactDigest.String())
	if len(noReferrers.Manifests) != 0 {
		t.Errorf("listing referrers for the artifact returned %+v, want no referrers", noReferrers.Manifests)
	}

	deleted, err := httpDelete(repoURL + "/manifests/" + artifactDigest.String())
	checkErr(t, err, "deleting referrer manifest")
	defer deleted.Body.Close()
	checkResponse(t, "deleting referrer manifest", deleted, http.StatusAccepted)
	if got := getReferrersTestIndex(t, endpoint); len(got.Manifests) != 0 {
		t.Errorf("deleted referrer still listed: %+v", got.Manifests)
	}
}

func TestReferrersRepositoryMiddleware(t *testing.T) {
	checkErr(t, registerReferrersReadMiddleware(), "registering repository middleware")
	reads := 0
	denyTagLookup := false
	app := NewApp(t.Context(), &configuration.Configuration{
		Storage: configuration.Storage{"inmemory": nil},
		Middleware: map[string][]configuration.Middleware{
			"repository": {{Name: referrersReadMiddlewareName, Options: configuration.Parameters{"reads": &reads, "denyTagLookup": &denyTagLookup}}},
		},
	})
	defer app.Shutdown()
	sink := events.NewChannel(4)
	defer sink.Close()
	app.events.sink = sink

	name, err := reference.WithName("test/referrers-middleware")
	checkErr(t, err, "creating repository name")
	repo, err := app.registry.Repository(t.Context(), name)
	checkErr(t, err, "opening repository")
	manifests, err := repo.Manifests(t.Context())
	checkErr(t, err, "opening manifest store")
	subject := digest.FromString("subject")
	payload, err := json.Marshal(ocischema.ImageIndex{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []v1.Descriptor{},
		Subject:   &v1.Descriptor{MediaType: v1.MediaTypeImageManifest, Digest: subject},
	})
	checkErr(t, err, "building referrer index")
	manifest, _, err := distribution.UnmarshalManifest(v1.MediaTypeImageIndex, payload)
	checkErr(t, err, "parsing referrer index")
	referrer, err := manifests.Put(t.Context(), manifest)
	checkErr(t, err, "storing referrer index")

	list := httptest.NewRecorder()
	app.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/v2/"+name.Name()+"/referrers/"+subject.String(), nil))
	if list.Code != http.StatusOK || reads != 1 || len(sink.C) != 0 {
		t.Errorf("referrers response = %d, middleware reads = %d, notifications = %d, want 200, 1, 0", list.Code, reads, len(sink.C))
	}
	var index v1.Index
	checkErr(t, json.NewDecoder(list.Body).Decode(&index), "decoding referrers response")
	if len(index.Manifests) != 1 || index.Manifests[0].Digest != referrer {
		t.Errorf("referrers = %+v, want %s", index.Manifests, referrer)
	}

	pull := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v2/"+name.Name()+"/manifests/"+referrer.String(), nil)
	req.Header.Set("Accept", v1.MediaTypeImageIndex)
	app.ServeHTTP(pull, req)
	if pull.Code != http.StatusOK || reads != 2 || len(sink.C) != 1 {
		t.Fatalf("manifest response = %d, middleware reads = %d, notifications = %d, want 200, 2, 1", pull.Code, reads, len(sink.C))
	}
	if event := (<-sink.C).(notifications.Event); event.Action != notifications.EventActionPull {
		t.Errorf("manifest notification action = %q, want pull", event.Action)
	}

	put := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/v2/"+name.Name()+"/manifests/"+referrer.String(), bytes.NewReader(payload))
	req.Header.Set("Content-Type", v1.MediaTypeImageIndex)
	app.ServeHTTP(put, req)
	if put.Code != http.StatusCreated || put.Header().Get("OCI-Subject") != subject.String() {
		t.Errorf("manifest push = %d, OCI-Subject = %q, want 201 and %s", put.Code, put.Header().Get("OCI-Subject"), subject)
	}

	denyTagLookup = true
	denied := httptest.NewRecorder()
	app.ServeHTTP(denied, httptest.NewRequest(http.MethodGet, "/v2/"+name.Name()+"/referrers/"+subject.String(), nil))
	if denied.Code != http.StatusForbidden {
		t.Errorf("listing with denied fallback lookup = %d, want %d", denied.Code, http.StatusForbidden)
	}
}

const referrersReadMiddlewareName = "referrersreadtest"

var registerReferrersReadMiddleware = sync.OnceValue(func() error {
	return repositorymiddleware.Register(referrersReadMiddlewareName, func(_ context.Context, repo distribution.Repository, options map[string]any) (distribution.Repository, error) {
		return referrersReadMiddleware{Repository: repo, reads: options["reads"].(*int), denyTagLookup: options["denyTagLookup"].(*bool)}, nil
	})
})

type referrersReadMiddleware struct {
	distribution.Repository
	reads         *int
	denyTagLookup *bool
}

func (r referrersReadMiddleware) Manifests(ctx context.Context, options ...distribution.ManifestServiceOption) (distribution.ManifestService, error) {
	(*r.reads)++
	return r.Repository.Manifests(ctx, options...)
}

func (r referrersReadMiddleware) Tags(ctx context.Context) distribution.TagService {
	tags := r.Repository.Tags(ctx)
	if *r.denyTagLookup {
		return deniedReferrersTags{TagService: tags}
	}
	return tags
}

type deniedReferrersTags struct{ distribution.TagService }

func (deniedReferrersTags) Get(context.Context, string) (v1.Descriptor, error) {
	return v1.Descriptor{}, errcode.ErrorCodeDenied.WithDetail("tag lookup denied by repository middleware")
}

func TestReferrersConcurrentPushes(t *testing.T) {
	env := newFilesystemTestEnv(t, true)
	defer env.Shutdown()

	repo, err := reference.WithName("test/concurrent-referrers")
	if err != nil {
		t.Fatalf("creating repository name: %v", err)
	}
	subject := testManifestAPISchema2(t, env, repo, "subject")
	_, subjectPayload, err := subject.manifest.Payload()
	if err != nil {
		t.Fatalf("getting subject payload: %v", err)
	}
	subjectDigest := digest.FromBytes(subjectPayload)
	pushScratch(t, env, repo)

	type push struct {
		digest digest.Digest
		url    string
		media  string
		body   []byte
	}

	const artifactType = "application/vnd.example.concurrent"
	pushes := make([]push, 0, 16)
	expected := make(map[digest.Digest]struct{})
	for i := range 8 {
		dgst, media, body := referrerArtifactPayload(t, subjectDigest, artifactType, fmt.Sprintf("distinct-%d", i))
		ref, err := reference.WithDigest(repo, dgst)
		if err != nil {
			t.Fatalf("creating artifact reference: %v", err)
		}
		manifestURL, err := env.builder.BuildManifestURL(ref)
		if err != nil {
			t.Fatalf("building artifact URL: %v", err)
		}
		pushes = append(pushes, push{digest: dgst, url: manifestURL, media: media, body: body})
		expected[dgst] = struct{}{}
	}

	duplicateDigest, duplicateMedia, duplicateBody := referrerArtifactPayload(t, subjectDigest, artifactType, "duplicate")
	duplicateRef, err := reference.WithDigest(repo, duplicateDigest)
	if err != nil {
		t.Fatalf("creating duplicate artifact reference: %v", err)
	}
	duplicateURL, err := env.builder.BuildManifestURL(duplicateRef)
	if err != nil {
		t.Fatalf("building duplicate artifact URL: %v", err)
	}
	for range 8 {
		pushes = append(pushes, push{digest: duplicateDigest, url: duplicateURL, media: duplicateMedia, body: duplicateBody})
	}
	expected[duplicateDigest] = struct{}{}

	start := make(chan struct{})
	results := make(chan error, len(pushes))
	var wg sync.WaitGroup
	for _, work := range pushes {
		wg.Add(1)
		go func(push push) {
			defer wg.Done()
			<-start
			req, err := http.NewRequest(http.MethodPut, push.url, bytes.NewReader(push.body))
			if err == nil {
				req.Header.Set("Content-Type", push.media)
				var response *http.Response
				response, err = http.DefaultClient.Do(req)
				if err == nil {
					response.Body.Close()
					if response.StatusCode != http.StatusCreated {
						err = fmt.Errorf("manifest push status = %d", response.StatusCode)
					}
				}
			}
			results <- err
		}(work)
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Error(err)
		}
	}

	referrersURL := fmt.Sprintf("%s/v2/%s/referrers/%s", env.server.URL, repo.Name(), subjectDigest)
	response, err := http.Get(referrersURL)
	if err != nil {
		t.Fatalf("getting referrers: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("referrers status = %d, want %d", response.StatusCode, http.StatusOK)
	}

	var index v1.Index
	if err := json.NewDecoder(response.Body).Decode(&index); err != nil {
		t.Fatalf("decoding referrers response: %v", err)
	}
	if len(index.Manifests) != len(expected) {
		t.Fatalf("referrers count = %d, want %d", len(index.Manifests), len(expected))
	}
	seen := make(map[digest.Digest]int)
	for _, descriptor := range index.Manifests {
		seen[descriptor.Digest]++
	}
	for dgst := range expected {
		if seen[dgst] != 1 {
			t.Errorf("referrer %s appears %d times, want 1", dgst, seen[dgst])
		}
	}
}

func referrerArtifactPayload(t *testing.T, subject digest.Digest, artifactType, annotation string) (digest.Digest, string, []byte) {
	t.Helper()

	manifest, err := ocischema.FromStruct(ocischema.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		ArtifactType: artifactType,
		Config:       emptyJSONDescriptor,
		Subject: &v1.Descriptor{
			MediaType: v1.MediaTypeImageManifest,
			Digest:    subject,
		},
		Annotations: map[string]string{"org.opencontainers.image.ref.name": annotation},
	})
	if err != nil {
		t.Fatalf("creating referrer artifact: %v", err)
	}
	mediaType, payload, err := manifest.Payload()
	if err != nil {
		t.Fatalf("getting referrer artifact payload: %v", err)
	}

	return digest.FromBytes(payload), mediaType, payload
}

func TestFailedReferrerLinkLeavesManifestUnreachable(t *testing.T) {
	for name, makeManifest := range map[string]func(*testing.T, *v1.Descriptor) distribution.Manifest{
		"image_manifest": func(t *testing.T, subject *v1.Descriptor) distribution.Manifest {
			manifest, err := ocischema.FromStruct(ocischema.Manifest{
				Versioned:    specs.Versioned{SchemaVersion: 2},
				ArtifactType: "application/vnd.example.link-failure",
				Config:       emptyJSONDescriptor,
				Subject:      subject,
			})
			if err != nil {
				t.Fatalf("creating OCI image manifest: %v", err)
			}
			return manifest
		},
		"image_index": func(t *testing.T, subject *v1.Descriptor) distribution.Manifest {
			payload, err := json.Marshal(ocischema.ImageIndex{
				Versioned:    specs.Versioned{SchemaVersion: 2},
				MediaType:    v1.MediaTypeImageIndex,
				ArtifactType: "application/vnd.example.link-failure",
				Subject:      subject,
			})
			if err != nil {
				t.Fatalf("marshaling OCI image index: %v", err)
			}
			index := &ocischema.DeserializedImageIndex{}
			if err := index.UnmarshalJSON(payload); err != nil {
				t.Fatalf("creating OCI image index: %v", err)
			}
			return index
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newReferrerLinkFailureTestEnv(t)
			defer env.Shutdown()

			repo, err := reference.WithName("test/referrer-link-failure")
			if err != nil {
				t.Fatalf("creating repository name: %v", err)
			}
			subjectArgs := testManifestAPISchema2(t, env, repo, "subject")
			_, subjectPayload, err := subjectArgs.manifest.Payload()
			if err != nil {
				t.Fatalf("getting subject payload: %v", err)
			}
			pushScratch(t, env, repo)

			subject := &v1.Descriptor{
				MediaType: subjectArgs.mediaType,
				Digest:    subjectArgs.dgst,
				Size:      int64(len(subjectPayload)),
			}
			manifest := makeManifest(t, subject)
			mediaType, payload, err := manifest.Payload()
			if err != nil {
				t.Fatalf("getting manifest payload: %v", err)
			}
			manifestDigest := digest.FromBytes(payload)
			ref, err := reference.WithDigest(repo, manifestDigest)
			if err != nil {
				t.Fatalf("creating manifest reference: %v", err)
			}
			manifestURL, err := env.builder.BuildManifestURL(ref)
			if err != nil {
				t.Fatalf("building manifest URL: %v", err)
			}

			req, err := http.NewRequest(http.MethodPut, manifestURL, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("creating manifest PUT request: %v", err)
			}
			req.Header.Set("Content-Type", mediaType)
			response, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("putting manifest: %v", err)
			}
			defer response.Body.Close()
			checkResponse(t, "publishing with a failed reverse write", response, http.StatusInternalServerError)
			checkBodyHasErrorCodes(t, "publishing with a failed reverse write", response, errcode.ErrorCodeUnknown)

			req, err = http.NewRequest(http.MethodGet, manifestURL, nil)
			if err != nil {
				t.Fatalf("creating manifest GET request: %v", err)
			}
			req.Header.Set("Accept", mediaType)
			response, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("getting manifest by digest: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusNotFound {
				t.Fatalf("manifest GET status = %d, want %d", response.StatusCode, http.StatusNotFound)
			}

			referrersURL := fmt.Sprintf("%s/v2/%s/referrers/%s", env.server.URL, repo.Name(), subject.Digest)
			index := getReferrersTestIndex(t, referrersURL)
			if len(index.Manifests) != 0 {
				t.Errorf("referrers count = %d, want 0", len(index.Manifests))
			}
		})
	}
}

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
			// Seed a manifest with a fallback tag but no native reverse record.
			repository, err := env.app.registry.Repository(t.Context(), repo)
			checkErr(t, err, "opening legacy repository")
			manifests, err := repository.Manifests(t.Context(), storage.SkipReferrerIndexing())
			checkErr(t, err, "opening legacy manifest store")
			legacy, mediaType, body := referrerArtifactPayload(t, subject, legacyType, "legacy")
			manifest, _, err := distribution.UnmarshalManifest(mediaType, body)
			checkErr(t, err, "decoding legacy manifest")
			_, err = manifests.Put(t.Context(), manifest)
			checkErr(t, err, "seeding legacy manifest")
			native := push(subject, nativeType, "native")
			wrongSubject := push(digest.FromString("other subject"), legacyType, "wrong subject")
			deleted := push(subject, legacyType, "later deleted")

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
	if got := resp.Header.Get("Content-Type"); got != v1.MediaTypeImageIndex {
		t.Errorf("referrers Content-Type = %q, want %q", got, v1.MediaTypeImageIndex)
	}
	if resp.Request.URL.Query().Get("artifactType") != "" {
		if got := resp.Header.Get("OCI-Filters-Applied"); got != "artifactType" {
			t.Errorf("OCI-Filters-Applied = %q, want artifactType", got)
		}
	}
	var index v1.Index
	checkErr(t, json.NewDecoder(resp.Body).Decode(&index), "decoding referrers response")
	if index.SchemaVersion != 2 || index.MediaType != v1.MediaTypeImageIndex {
		t.Errorf("referrers index has schemaVersion %d and mediaType %q", index.SchemaVersion, index.MediaType)
	}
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

const referrerLinkFailureDriverName = "referrerlinkfailure"

var registerReferrerLinkFailureDriver sync.Once

type referrerLinkFailureDriverFactory struct{}

func (f *referrerLinkFailureDriverFactory) Create(ctx context.Context, parameters map[string]any) (storagedriver.StorageDriver, error) {
	driver, err := factory.Create(ctx, "inmemory", nil)
	if err != nil {
		return nil, err
	}

	return &referrerLinkFailureDriver{StorageDriver: driver}, nil
}

type referrerLinkFailureDriver struct {
	storagedriver.StorageDriver
}

func (driver *referrerLinkFailureDriver) PutContent(ctx context.Context, path string, content []byte) error {
	if strings.Contains(path, "_referrers") {
		return errors.New("injected referrer link failure")
	}

	return driver.StorageDriver.PutContent(ctx, path, content)
}

func newReferrerLinkFailureTestEnv(t *testing.T) *testEnv {
	registerReferrerLinkFailureDriver.Do(func() {
		factory.Register(referrerLinkFailureDriverName, &referrerLinkFailureDriverFactory{})
	})

	config := configuration.Configuration{
		Storage: configuration.Storage{
			referrerLinkFailureDriverName: configuration.Parameters{},
			"delete":                      configuration.Parameters{"enabled": true},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Headers = headerConfig

	return newTestEnvWithConfig(t, &config)
}

func TestReferrersFilesystemKeysAndPagination(t *testing.T) {
	env := newFilesystemTestEnv(t, true)
	t.Cleanup(env.Shutdown)
	repo, err := reference.WithName("test/referrer-pages")
	checkErr(t, err, "creating repository name")
	pushScratch(t, env, repo)

	subject := digest.FromString("subject")
	repoURL := env.server.URL + "/v2/" + repo.Name()
	endpoint := repoURL + "/referrers/" + subject.String()
	types := []string{"application/vnd.Example", "application/vnd.example", "application/vnd.example." + strings.Repeat("!", 90)}
	expected := make(map[digest.Digest]bool, len(types))
	for _, artifactType := range types {
		dgst, mediaType, payload := referrerArtifactPayload(t, subject, artifactType, "artifact")
		putReferrersTestManifest(t, repoURL, dgst.String(), mediaType, json.RawMessage(payload))
		expected[dgst] = true
	}
	for _, artifactType := range types {
		page := getReferrersTestIndex(t, endpoint+"?artifactType="+url.QueryEscape(artifactType))
		if len(page.Manifests) != 1 || page.Manifests[0].ArtifactType != artifactType {
			t.Fatalf("filter %q returned %+v", artifactType, page.Manifests)
		}
	}

	next := endpoint + "?n=1"
	for range types {
		resp, err := http.Get(next)
		checkErr(t, err, "fetching referrers page")
		checkResponse(t, "fetching referrers page", resp, http.StatusOK)
		var page v1.Index
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		checkErr(t, err, "decoding referrers page")
		if len(page.Manifests) != 1 || !expected[page.Manifests[0].Digest] {
			t.Fatalf("unexpected page contents: %+v", page.Manifests)
		}
		delete(expected, page.Manifests[0].Digest)
		link := resp.Header.Get("Link")
		if len(expected) == 0 {
			if link != "" {
				t.Fatalf("last page returned Link %q", link)
			}
			break
		}
		ref, ok := strings.CutSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
		if !ok || !strings.HasPrefix(ref, "/v2/") {
			t.Fatalf("invalid continuation link %q", link)
		}
		next = env.server.URL + ref
	}
}

func TestInvalidSubjectDigestOnUpload(t *testing.T) {
	env := newTestEnv(t, false)
	t.Cleanup(env.Shutdown)
	repo, err := reference.WithName("test/invalid-subject")
	checkErr(t, err, "creating repository name")
	pushScratch(t, env, repo)
	subject := &v1.Descriptor{MediaType: v1.MediaTypeImageManifest, Digest: "sha256:abcd"}
	for mediaType, manifest := range map[string]any{
		v1.MediaTypeImageManifest: ocischema.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2}, Config: emptyJSONDescriptor,
			ArtifactType: "application/vnd.example.artifact", Subject: subject,
		},
		v1.MediaTypeImageIndex: ocischema.ImageIndex{
			Versioned: specs.Versioned{SchemaVersion: 2}, Manifests: []v1.Descriptor{}, Subject: subject,
		},
	} {
		t.Run(mediaType, func(t *testing.T) {
			reply := putManifest(t, "uploading invalid subject", env.server.URL+"/v2/"+repo.Name()+"/manifests/invalid", mediaType, manifest)
			defer reply.Body.Close()
			checkResponse(t, "uploading invalid subject", reply, http.StatusBadRequest)
			checkBodyHasErrorCodes(t, "uploading invalid subject", reply, errcode.ErrorCodeManifestInvalid)
		})
	}
}
