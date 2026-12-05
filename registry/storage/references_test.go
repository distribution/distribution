package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/distribution/distribution/v3"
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
	manifests, err := env.repository.Manifests(ctx)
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
			got, err := NewReferenceEnumerator(drv, repo).Referrers(ctx, subject, "")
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
