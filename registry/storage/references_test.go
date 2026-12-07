package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/ocischema"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestReferrersManifestReadErrors(t *testing.T) {
	ctx := t.Context()
	name, err := reference.WithName("test/referrer-errors")
	if err != nil {
		t.Fatal(err)
	}
	env := newManifestStoreTestEnv(t, name, "")
	manifests, err := env.repository.Manifests(ctx, SkipReferrerIndexing())
	if err != nil {
		t.Fatal(err)
	}
	subject := digest.FromString("subject")
	payload := []byte(`{"schemaVersion":2,"manifests":[],"subject":{"mediaType":"` + v1.MediaTypeImageManifest + `","digest":"` + subject.String() + `"}}`)
	manifest, _, err := distribution.UnmarshalManifest(v1.MediaTypeImageIndex, payload)
	if err != nil {
		t.Fatal(err)
	}
	referrer, err := manifests.Put(ctx, manifest)
	if err != nil {
		t.Fatal(err)
	}
	index, err := ocischema.FromDescriptors([]v1.Descriptor{{Digest: referrer, MediaType: v1.MediaTypeImageIndex}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := manifests.Put(ctx, index)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.repository.Tags(ctx).Tag(ctx, "sha256-"+subject.Encoded(), v1.Descriptor{Digest: fallback}); err != nil {
		t.Fatal(err)
	}
	blobPath, err := pathFor(blobDataPathSpec{digest: referrer})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected storage failure")

	for _, failure := range []string{"stat", "read", "decode"} {
		t.Run(failure, func(t *testing.T) {
			drv := referrerReadErrorDriver{StorageDriver: env.driver, blobPath: blobPath, failure: failure, err: injected}
			registry, err := NewRegistry(ctx, drv)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := registry.Repository(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			service, err := repo.Manifests(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, _, err := service.(distribution.ReferrerLister).Referrers(ctx, repo.Tags(ctx), subject, "", "", 100)
			if err == nil || len(got) != 0 {
				t.Fatalf("listing referrers = %v, %v, want error and no descriptors", got, err)
			}
			if failure != "decode" && !errors.Is(err, injected) {
				t.Errorf("got %v, want injected storage error", err)
			}
		})
	}
}

type referrerReadErrorDriver struct {
	driver.StorageDriver
	blobPath string
	failure  string
	err      error
}

func (d referrerReadErrorDriver) Stat(ctx context.Context, path string) (driver.FileInfo, error) {
	if path == d.blobPath && d.failure == "stat" {
		return nil, d.err
	}
	return d.StorageDriver.Stat(ctx, path)
}

func (d referrerReadErrorDriver) Reader(ctx context.Context, path string, offset int64) (io.ReadCloser, error) {
	if path == d.blobPath {
		switch d.failure {
		case "read":
			return nil, d.err
		case "decode":
			return io.NopCloser(strings.NewReader("malformed manifest")), nil
		}
	}
	return d.StorageDriver.Reader(ctx, path, offset)
}

func TestReferrerGarbageCollection(t *testing.T) {
	ctx := t.Context()
	name, err := reference.WithName("test/referrers-gc")
	if err != nil {
		t.Fatal(err)
	}
	env := newManifestStoreTestEnv(t, name, "", EnableDelete)
	manifests, err := env.repository.Manifests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tags := env.repository.Tags(ctx)
	subjectIndex, err := ocischema.FromDescriptors(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	subject, err := manifests.Put(ctx, subjectIndex)
	if err != nil {
		t.Fatal(err)
	}
	if err := tags.Tag(ctx, "subject", v1.Descriptor{Digest: subject}); err != nil {
		t.Fatal(err)
	}
	pushReferrer := func(subject digest.Digest) digest.Digest {
		t.Helper()
		payload := fmt.Appendf(nil, `{"schemaVersion":2,"manifests":[],"subject":{"mediaType":%q,"digest":%q}}`, v1.MediaTypeImageIndex, subject)
		manifest, _, err := distribution.UnmarshalManifest(v1.MediaTypeImageIndex, payload)
		if err != nil {
			t.Fatal(err)
		}
		referrer, err := manifests.Put(ctx, manifest)
		if err != nil {
			t.Fatal(err)
		}
		return referrer
	}
	attached := pushReferrer(subject)
	orphan := pushReferrer(digest.FromString("missing subject"))
	collect := func() {
		t.Helper()
		if err := MarkAndSweep(ctx, env.driver, env.registry, GCOpts{RemoveUntagged: true, Quiet: true}); err != nil {
			t.Fatal(err)
		}
	}
	collect()
	for dgst, want := range map[digest.Digest]bool{attached: true, orphan: false} {
		exists, err := manifests.Exists(ctx, dgst)
		if err != nil || exists != want {
			t.Fatalf("Exists(%s) = %v, %v, want %v", dgst, exists, err, want)
		}
	}
	if err := manifests.Delete(ctx, attached); err != nil {
		t.Fatal(err)
	}
	collect()
	if err := walkReferrerRecords(ctx, env.driver, name.Name(), func(key string, _, _ digest.Digest) error {
		t.Errorf("obsolete referrer record survived GC: %s", key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
