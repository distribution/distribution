package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/manifest/schema2"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

type tagsTestEnv struct {
	ts  distribution.TagService
	bs  distribution.BlobStore
	ms  distribution.ManifestService
	gbs distribution.BlobStatter
	ctx context.Context
}

func testTagStore(t *testing.T) *tagsTestEnv {
	return testTagStoreWithDriver(t, inmemory.New())
}

func testTagStoreWithDriver(t testing.TB, d storagedriver.StorageDriver) *tagsTestEnv {
	t.Helper()
	ctx := context.Background()
	reg, err := NewRegistry(ctx, d, EnableDelete)
	if err != nil {
		t.Fatal(err)
	}

	repoRef, _ := reference.WithName("a/b")
	repo, err := reg.Repository(ctx, repoRef)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := repo.Manifests(ctx)
	if err != nil {
		t.Fatal(err)
	}

	return &tagsTestEnv{
		ctx: ctx,
		ts:  repo.Tags(ctx),
		bs:  repo.Blobs(ctx),
		gbs: reg.BlobStatter(),
		ms:  ms,
	}
}

func TestTagStoreTag(t *testing.T) {
	env := testTagStore(t)
	tags := env.ts
	ctx := env.ctx

	d := v1.Descriptor{}
	err := tags.Tag(ctx, "latest", d)
	if err == nil {
		t.Errorf("unexpected error putting malformed descriptor : %s", err)
	}

	d.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	err = tags.Tag(ctx, "latest", d)
	if err != nil {
		t.Error(err)
	}

	d1, err := tags.Get(ctx, "latest")
	if err != nil {
		t.Error(err)
	}

	if d1.Digest != d.Digest {
		t.Error("put and get digest differ")
	}

	// Overwrite existing
	d.Digest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	err = tags.Tag(ctx, "latest", d)
	if err != nil {
		t.Error(err)
	}

	d1, err = tags.Get(ctx, "latest")
	if err != nil {
		t.Error(err)
	}

	if d1.Digest != d.Digest {
		t.Error("put and get digest differ")
	}
}

func TestTagStoreUnTag(t *testing.T) {
	env := testTagStore(t)
	tags := env.ts
	ctx := env.ctx
	desc := v1.Descriptor{Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}

	err := tags.Untag(ctx, "latest")
	if err == nil {
		t.Error("expected error removing unknown tag")
	}

	err = tags.Tag(ctx, "latest", desc)
	if err != nil {
		t.Error(err)
	}

	err = tags.Untag(ctx, "latest")
	if err != nil {
		t.Error(err)
	}

	errExpect := distribution.ErrTagUnknown{Tag: "latest"}.Error()
	_, err = tags.Get(ctx, "latest")
	if err == nil || err.Error() != errExpect {
		t.Error("Expected error getting untagged tag")
	}
}

func TestTagStoreUnTag_DeleteDisabled(t *testing.T) {
	ctx := context.Background()
	d := inmemory.New()
	reg, err := NewRegistry(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	repoRef, _ := reference.WithName("a/b")
	repo, err := reg.Repository(ctx, repoRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Tags(ctx).Untag(ctx, "latest"); err != distribution.ErrUnsupported {
		t.Errorf("expected distribution.ErrUnsupported, got %v", err)
	}
}

func TestTagStoreAll(t *testing.T) {
	testTagStoreAll(t, inmemory.New())
}

func TestTagStoreFilesystem(t *testing.T) {
	for name, test := range map[string]func(*testing.T, storagedriver.StorageDriver){
		"All":    testTagStoreAll,
		"Lookup": testTagLookup,
	} {
		t.Run(name, func(t *testing.T) {
			d, err := filesystem.FromParameters(map[string]any{"rootdirectory": t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			test(t, d)
		})
	}
}

func testTagStoreAll(t *testing.T, d storagedriver.StorageDriver) {
	env := testTagStoreWithDriver(t, d)
	tagStore := env.ts
	ctx := env.ctx

	alpha := "abcdefghijklmnopqrstuvwxyz"
	for i := 0; i < len(alpha); i++ {
		tag := alpha[i]
		desc := v1.Descriptor{Digest: "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}
		err := tagStore.Tag(ctx, string(tag), desc)
		if err != nil {
			t.Error(err)
		}
	}

	all, err := tagStore.All(ctx)
	if err != nil {
		t.Error(err)
	}
	if len(all) != len(alpha) {
		t.Errorf("Unexpected count returned from enumerate")
	}

	for i, c := range all {
		if c != string(alpha[i]) {
			t.Errorf("unexpected tag in enumerate %s", c)
		}
	}

	removed := "a"
	err = tagStore.Untag(ctx, removed)
	if err != nil {
		t.Error(err)
	}

	all, err = tagStore.All(ctx)
	if err != nil {
		t.Error(err)
	}
	for _, tag := range all {
		if tag == removed {
			t.Errorf("unexpected tag in enumerate %s", removed)
		}
	}
}

type emptyNamesDriver struct {
	storagedriver.StorageDriver
}

func (d *emptyNamesDriver) List(context.Context, string) ([]string, error) {
	return nil, nil
}

func (d *emptyNamesDriver) ListNames(context.Context, string, storagedriver.StorageDriver) ([]string, error) {
	return nil, nil
}

func TestTagStoreAllEmptyNames(t *testing.T) {
	env := testTagStoreWithDriver(t, &emptyNamesDriver{StorageDriver: inmemory.New()})

	tags, err := env.ts.All(env.ctx)
	if err != nil || tags == nil || len(tags) != 0 {
		t.Fatalf("All() = %#v, %v, want nonnil empty tags and nil", tags, err)
	}
	tags, err = env.ts.List(env.ctx, -1, "")
	if err != io.EOF || tags == nil || len(tags) != 0 {
		t.Fatalf("List(-1, \"\") = %#v, %v, want nonnil empty tags and io.EOF", tags, err)
	}
}

// statCountingDriver walks through Stat the way the filesystem driver does.
type statCountingDriver struct {
	storagedriver.StorageDriver
	stats     int
	walkHints []string
}

func (d *statCountingDriver) Stat(ctx context.Context, path string) (storagedriver.FileInfo, error) {
	d.stats++
	return d.StorageDriver.Stat(ctx, path)
}

func (d *statCountingDriver) Walk(ctx context.Context, path string, f storagedriver.WalkFn, options ...func(*storagedriver.WalkOptions)) error {
	var opts storagedriver.WalkOptions
	for _, o := range options {
		o(&opts)
	}
	d.walkHints = append(d.walkHints, opts.StartAfterHint)
	return storagedriver.WalkFallback(ctx, d, path, f, options...)
}

// emptyWalkDriver walks a missing path as empty, the way the S3 driver does.
type emptyWalkDriver struct {
	storagedriver.StorageDriver
}

func (d *emptyWalkDriver) Walk(ctx context.Context, path string, f storagedriver.WalkFn, options ...func(*storagedriver.WalkOptions)) error {
	err := d.StorageDriver.Walk(ctx, path, f, options...)
	if errors.As(err, new(storagedriver.PathNotFoundError)) {
		return nil
	}
	return err
}

// folderMarkerDriver lists the directory itself among its children, the way
// S3 (with a trailing slash) and GCS (without one) list a folder marker object.
type folderMarkerDriver struct {
	storagedriver.StorageDriver
	suffix string
}

func (d *folderMarkerDriver) List(ctx context.Context, path string) ([]string, error) {
	entries, err := d.StorageDriver.List(ctx, path)
	if err != nil {
		return nil, err
	}
	return append(entries, path+d.suffix), nil
}

func TestTagStoreAllSkipsFolderMarker(t *testing.T) {
	ctx := context.Background()
	for _, suffix := range []string{"/", ""} {
		t.Run("suffix "+suffix, func(t *testing.T) {
			reg, err := NewRegistry(ctx, &folderMarkerDriver{StorageDriver: inmemory.New(), suffix: suffix})
			if err != nil {
				t.Fatal(err)
			}
			repoRef, _ := reference.WithName("a/b")
			repo, err := reg.Repository(ctx, repoRef)
			if err != nil {
				t.Fatal(err)
			}
			tagStore := repo.Tags(ctx)

			desc := v1.Descriptor{Digest: "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}
			for _, tag := range []string{"stable", "tags"} {
				if err := tagStore.Tag(ctx, tag, desc); err != nil {
					t.Fatal(err)
				}
			}

			want := []string{"stable", "tags"}
			tags, err := tagStore.All(ctx)
			if err != nil || !reflect.DeepEqual(tags, want) {
				t.Fatalf("All() = %v, %v, want %v", tags, err, want)
			}
			tags, err = tagStore.List(ctx, -1, "")
			if err != io.EOF || !reflect.DeepEqual(tags, want) {
				t.Fatalf("List(-1, \"\") = %v, %v, want %v and io.EOF", tags, err, want)
			}
		})
	}
}

func TestTagStoreListRepositoryWithoutTags(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		driver  storagedriver.StorageDriver
		wantErr error
	}{
		{"walk fails on a missing path", inmemory.New(), distribution.ErrRepositoryUnknown{Name: "a/b"}},
		{"walk lists a missing path as empty", &emptyWalkDriver{StorageDriver: inmemory.New()}, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := NewRegistry(ctx, tc.driver)
			if err != nil {
				t.Fatal(err)
			}
			repoRef, _ := reference.WithName("a/b")
			repo, err := reg.Repository(ctx, repoRef)
			if err != nil {
				t.Fatal(err)
			}
			for _, limit := range []int{-1, 1} {
				tags, err := repo.Tags(ctx).List(ctx, limit, "")
				if err != tc.wantErr || len(tags) != 0 {
					t.Fatalf("List(%d, \"\") = %v, %v, want no tags and %v", limit, tags, err, tc.wantErr)
				}
			}
		})
	}
}

func TestTagStoreListUnpaginatedDoesNotStatTags(t *testing.T) {
	ctx := context.Background()
	d := &statCountingDriver{StorageDriver: inmemory.New()}
	reg, err := NewRegistry(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	repoRef, _ := reference.WithName("a/b")
	repo, err := reg.Repository(ctx, repoRef)
	if err != nil {
		t.Fatal(err)
	}
	tagStore := repo.Tags(ctx)

	desc := v1.Descriptor{Digest: "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}
	for _, tag := range []string{"c", "a", "d", "b"} {
		if err := tagStore.Tag(ctx, tag, desc); err != nil {
			t.Fatal(err)
		}
	}

	d.stats = 0
	tags, err := tagStore.List(ctx, -1, "")
	if err != io.EOF {
		t.Fatalf("List(-1, \"\") error = %v, want io.EOF", err)
	}
	if want := []string{"a", "b", "c", "d"}; !reflect.DeepEqual(tags, want) {
		t.Fatalf("List(-1, \"\") = %v, want %v", tags, want)
	}
	if d.stats != 0 || len(d.walkHints) != 0 {
		t.Fatalf("List(-1, \"\") called Stat %d times and Walk %d times, want 0 and 0", d.stats, len(d.walkHints))
	}

	tags, err = tagStore.List(ctx, -1, "b")
	if err != io.EOF {
		t.Fatalf("List(-1, \"b\") error = %v, want io.EOF", err)
	}
	if want := []string{"c", "d"}; !reflect.DeepEqual(tags, want) {
		t.Fatalf("List(-1, \"b\") = %v, want %v", tags, want)
	}
	if len(d.walkHints) != 1 || !strings.HasSuffix(d.walkHints[0], "/_manifests/tags/b") {
		t.Fatalf("List(-1, \"b\") walk hints = %q, want one ending in /_manifests/tags/b", d.walkHints)
	}

	tags, err = tagStore.List(ctx, -1, "d")
	if err != io.EOF || len(tags) != 0 {
		t.Fatalf("List(-1, \"d\") = %v, %v, want no tags and io.EOF", tags, err)
	}

	tags, err = tagStore.List(ctx, 2, "")
	if err != nil {
		t.Fatalf("List(2, \"\") error = %v, want nil", err)
	}
	if want := []string{"a", "b"}; !reflect.DeepEqual(tags, want) {
		t.Fatalf("List(2, \"\") = %v, want %v", tags, want)
	}
}

func BenchmarkTagStoreAll(b *testing.B) {
	for _, count := range []int{0, 1, 26} {
		b.Run(fmt.Sprintf("Tags%d", count), func(b *testing.B) {
			ctx := context.Background()
			d, err := filesystem.FromParameters(map[string]any{"rootdirectory": b.TempDir()})
			if err != nil {
				b.Fatal(err)
			}
			tags := testTagStoreWithDriver(b, d).ts
			const alpha = "abcdefghijklmnopqrstuvwxyz"
			desc := v1.Descriptor{Digest: "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}
			for i := range max(count, 1) {
				tag := string(alpha[i])
				if err := tags.Tag(ctx, tag, desc); err != nil {
					b.Fatal(err)
				}
			}
			if count == 0 {
				if err := tags.Untag(ctx, "a"); err != nil {
					b.Fatal(err)
				}
			}

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				all, err := tags.All(ctx)
				if err != nil {
					b.Fatal(err)
				}
				if len(all) != count {
					b.Fatalf("got %d tags, want %d", len(all), count)
				}
			}
		})
	}
}

func TestTagLookup(t *testing.T) {
	testTagLookup(t, inmemory.New())
}

func testTagLookup(t *testing.T, d storagedriver.StorageDriver) {
	env := testTagStoreWithDriver(t, d)
	tagStore := env.ts
	ctx := env.ctx

	descA := v1.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	desc0 := v1.Descriptor{Digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}

	tags, err := tagStore.Lookup(ctx, descA)
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 0 {
		t.Fatal("Lookup returned > 0 tags from empty store")
	}

	err = tagStore.Tag(ctx, "a", descA)
	if err != nil {
		t.Fatal(err)
	}

	err = tagStore.Tag(ctx, "b", descA)
	if err != nil {
		t.Fatal(err)
	}

	err = tagStore.Tag(ctx, "0", desc0)
	if err != nil {
		t.Fatal(err)
	}

	err = tagStore.Tag(ctx, "1", desc0)
	if err != nil {
		t.Fatal(err)
	}

	tags, err = tagStore.Lookup(ctx, descA)
	if err != nil {
		t.Fatal(err)
	}

	if len(tags) != 2 {
		t.Errorf("Lookup of descA returned %d tags, expected 2", len(tags))
	}

	tags, err = tagStore.Lookup(ctx, desc0)
	if err != nil {
		t.Fatal(err)
	}

	if len(tags) != 2 {
		t.Errorf("Lookup of descB returned %d tags, expected 2", len(tags))
	}
}

func TestTagLookupCancellation(t *testing.T) {
	env := testTagStore(t)
	desc := v1.Descriptor{Digest: digest.FromString("manifest")}
	if err := env.ts.Tag(env.ctx, "latest", desc); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(env.ctx)
	cancel()

	tags, err := env.ts.Lookup(ctx, desc)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Lookup with canceled context = %v, %v; want context.Canceled", tags, err)
	}
}

func TestTagIndexes(t *testing.T) {
	env := testTagStore(t)
	tagStore := env.ts
	ctx := env.ctx

	md, ok := tagStore.(distribution.TagManifestsProvider)
	if !ok {
		t.Fatal("tagStore does not implement TagManifestDigests interface")
	}

	conf, err := env.bs.Put(ctx, "application/octet-stream", []byte{0})
	if err != nil {
		t.Fatal(err)
	}

	t1Dgsts := make(map[digest.Digest]struct{})
	t2Dgsts := make(map[digest.Digest]struct{})
	for i := range 5 {
		layer, err := env.bs.Put(ctx, "application/octet-stream", []byte{byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		m := schema2.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: schema2.MediaTypeManifest,
			Config: v1.Descriptor{
				Digest:    conf.Digest,
				Size:      1,
				MediaType: schema2.MediaTypeImageConfig,
			},
			Layers: []v1.Descriptor{
				{
					Digest:    layer.Digest,
					Size:      1,
					MediaType: schema2.MediaTypeLayer,
				},
			},
		}
		dm, err := schema2.FromStruct(m)
		if err != nil {
			t.Fatal(err)
		}
		dgst, err := env.ms.Put(ctx, dm)
		if err != nil {
			t.Fatal(err)
		}
		desc, err := env.gbs.Stat(ctx, dgst)
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			// tag first 3 manifests as "t1"
			err = tagStore.Tag(ctx, "t1", desc)
			if err != nil {
				t.Fatal(err)
			}
			t1Dgsts[dgst] = struct{}{}
		} else {
			// the last two under "t2"
			err = tagStore.Tag(ctx, "t2", desc)
			if err != nil {
				t.Fatal(err)
			}
			t2Dgsts[dgst] = struct{}{}
		}
	}

	gotT1Dgsts, err := md.ManifestDigests(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(t1Dgsts, digestMap(gotT1Dgsts)) {
		t.Fatalf("Expected digests: %v but got digests: %v", t1Dgsts, digestMap(gotT1Dgsts))
	}

	gotT2Dgsts, err := md.ManifestDigests(ctx, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(t2Dgsts, digestMap(gotT2Dgsts)) {
		t.Fatalf("Expected digests: %v but got digests: %v", t2Dgsts, digestMap(gotT2Dgsts))
	}
}

func digestMap(dgsts []digest.Digest) map[digest.Digest]struct{} {
	set := make(map[digest.Digest]struct{})
	for _, dgst := range dgsts {
		set[dgst] = struct{}{}
	}
	return set
}
