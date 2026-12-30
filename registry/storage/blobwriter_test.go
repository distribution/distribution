package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"testing"

	"github.com/distribution/distribution/v3"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

func newTestBlobs(t *testing.T, driver storagedriver.StorageDriver) distribution.BlobStore {
	t.Helper()
	registry, err := NewRegistry(t.Context(), driver)
	if err != nil {
		t.Fatal(err)
	}
	name, _ := reference.WithName("foo/bar")
	repository, err := registry.Repository(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return repository.Blobs(t.Context())
}

// startTestUpload leaves an upload holding content, as a PATCH request does.
func startTestUpload(t *testing.T, blobs distribution.BlobStore, content []byte) string {
	t.Helper()
	upload, err := blobs.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := upload.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := upload.Close(); err != nil {
		t.Fatal(err)
	}
	return upload.ID()
}

func resumeTestUpload(t *testing.T, blobs distribution.BlobStore, id string) distribution.BlobWriter {
	t.Helper()
	upload, err := blobs.Resume(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return upload
}

// A writer another replica still has open on the upload when it is committed
// must not be able to change the published blob.
func TestCommittedBlobUnaffectedByOpenUploadWriter(t *testing.T) {
	root := t.TempDir()
	replica := func() distribution.BlobStore {
		driver, err := filesystem.FromParameters(map[string]any{"rootdirectory": root})
		if err != nil {
			t.Fatal(err)
		}
		return newTestBlobs(t, driver)
	}
	blobs, otherReplica := replica(), replica()

	content := []byte("genuine content")
	id := startTestUpload(t, blobs, content)
	late := resumeTestUpload(t, otherReplica, id)

	dgst := digest.FromBytes(content)
	if _, err := resumeTestUpload(t, blobs, id).Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(errors.Join(err, late.Close()))
	}
	if _, err := late.Write([]byte("late bytes")); err != nil {
		t.Fatal(errors.Join(err, late.Close()))
	}
	// Flush the late write before checking the published blob.
	if err := late.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := blobs.Get(t.Context(), dgst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("published blob changed after commit: %q", got)
	}
}

// tamperDriver replaces the upload data once Commit has validated it and is
// looking for an existing blob, and records if anything is put at the blob path.
type tamperDriver struct {
	storagedriver.StorageDriver
	upload, blob string
	forged       []byte
	published    bool
}

func (d *tamperDriver) Stat(ctx context.Context, p string) (storagedriver.FileInfo, error) {
	if p == d.blob {
		if err := d.PutContent(ctx, d.upload, d.forged); err != nil {
			return nil, err
		}
	}
	return d.StorageDriver.Stat(ctx, p)
}

func (d *tamperDriver) Writer(ctx context.Context, p string, append bool) (storagedriver.FileWriter, error) {
	d.published = d.published || p == d.blob
	return d.StorageDriver.Writer(ctx, p, append)
}

func (d *tamperDriver) Move(ctx context.Context, src, dst string) error {
	d.published = d.published || dst == d.blob
	return d.StorageDriver.Move(ctx, src, dst)
}

// An upload changed after its digest was checked must never reach the blob
// path, not even briefly: a push of the same digest to another repository
// would link to it.
func TestCommitRejectsUploadChangedAfterValidation(t *testing.T) {
	content := []byte("genuine content")
	dgst := digest.FromBytes(content)
	blobPath, err := pathFor(blobDataPathSpec{digest: dgst})
	if err != nil {
		t.Fatal(err)
	}
	driver := &tamperDriver{StorageDriver: inmemory.New(), blob: blobPath, forged: []byte("forged! content")}
	blobs := newTestBlobs(t, driver)

	upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
	driver.upload = upload.(*blobWriter).path
	_, err = upload.Commit(t.Context(), v1.Descriptor{Digest: dgst})
	if invalid := (distribution.ErrBlobInvalidDigest{}); !errors.As(err, &invalid) {
		t.Errorf("Commit: got %v, want an invalid digest error", err)
	}
	if driver.published {
		t.Error("unverified content was put at the blob path")
	}
	if _, err := blobs.Stat(t.Context(), dgst); err != distribution.ErrBlobUnknown {
		t.Errorf("Stat: got %v, want %v", err, distribution.ErrBlobUnknown)
	}

	// The rejected copy must not be left behind next to the upload.
	files, err := driver.List(t.Context(), path.Dir(driver.upload))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasPrefix(path.Base(f), "verified-") {
			t.Errorf("rejected copy left at %s", f)
		}
	}
}

// Reading the status of an upload resumes and closes it. That must not write
// to storage: the upload may have been removed in the meantime.
func TestResumeAndCloseDoesNotRecreateUpload(t *testing.T) {
	driver := inmemory.New()
	blobs := newTestBlobs(t, driver)
	id := startTestUpload(t, blobs, []byte("content"))

	status := resumeTestUpload(t, blobs, id)
	upload := resumeTestUpload(t, blobs, id)
	if err := upload.Cancel(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := status.Close(); err != nil {
		t.Fatal(err)
	}

	dir := path.Dir(upload.(*blobWriter).path)
	if _, err := driver.Stat(t.Context(), dir); !errors.As(err, &storagedriver.PathNotFoundError{}) {
		t.Fatalf("upload directory %s exists after cancel (err %v)", dir, err)
	}
}

func TestCommitEmptyUpload(t *testing.T) {
	blobs := newTestBlobs(t, inmemory.New())
	upload, err := blobs.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dgst := digest.FromBytes(nil)
	if _, err := upload.Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(err)
	}
	rc, err := blobs.Open(t.Context(), dgst)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if got, err := io.ReadAll(rc); err != nil || len(got) != 0 {
		t.Fatalf("got %q, %v", got, err)
	}
}

// An upload removed while it is being committed has no content left to
// publish. If the blob exists already, linking to it would cache a descriptor
// with the size of the missing upload for every repository.
func TestCommitRejectsRemovedUpload(t *testing.T) {
	driver := inmemory.New()
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")
	dgst := digest.FromBytes(content)
	if _, err := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content)).Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(err)
	}

	upload, err := blobs.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := upload.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := driver.Delete(t.Context(), path.Dir(upload.(*blobWriter).path)); err != nil {
		t.Fatal(err)
	}
	if desc, err := upload.Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != distribution.ErrBlobInvalidLength {
		t.Fatalf("Commit: got %+v, %v, want %v", desc, err, distribution.ErrBlobInvalidLength)
	}
}

// disconnectDriver cancels the request while the upload is being copied.
type disconnectDriver struct {
	storagedriver.StorageDriver
	disconnect context.CancelFunc
	cleanupErr error
	cleaned    bool
}

type disconnectWriter struct {
	storagedriver.FileWriter
	d *disconnectDriver
}

func (d *disconnectDriver) Writer(ctx context.Context, p string, append bool) (storagedriver.FileWriter, error) {
	fw, err := d.StorageDriver.Writer(ctx, p, append)
	if err == nil && strings.HasPrefix(path.Base(p), "verified-") {
		return &disconnectWriter{FileWriter: fw, d: d}, nil
	}
	return fw, err
}

func (w *disconnectWriter) Write([]byte) (int, error) {
	w.d.disconnect()
	return 0, context.Canceled
}

func (w *disconnectWriter) Cancel(ctx context.Context) error {
	w.d.cleaned, w.d.cleanupErr = true, ctx.Err()
	return w.FileWriter.Cancel(ctx)
}

// A client that disconnects during the copy cancels the request context. The
// copy must still be discarded: on S3 nothing else aborts its parts.
func TestCommitDiscardsCopyAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := &disconnectDriver{StorageDriver: inmemory.New(), disconnect: cancel}
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")

	upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
	if _, err := upload.Commit(ctx, v1.Descriptor{Digest: digest.FromBytes(content)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit: got %v, want %v", err, context.Canceled)
	}
	if !driver.cleaned || driver.cleanupErr != nil {
		t.Fatalf("copy discarded: %v, with context error %v", driver.cleaned, driver.cleanupErr)
	}
}

// resizeDriver changes the upload right after its size was read.
type resizeDriver struct {
	storagedriver.StorageDriver
	upload string
	resize func() error
}

func (d *resizeDriver) Stat(ctx context.Context, p string) (storagedriver.FileInfo, error) {
	fi, err := d.StorageDriver.Stat(ctx, p)
	if err == nil && p == d.upload {
		err = d.resize()
	}
	return fi, err
}

// The size of a committed descriptor is cached for every repository, so it has
// to be that of the content the digest was checked on. A SHA-512 digest makes
// Commit hash the upload again, after it has read its size.
func TestCommitRejectsUploadResizedAfterStat(t *testing.T) {
	content := []byte("genuine content")
	for _, tc := range []struct {
		name          string
		start, resize []byte
		existing      []byte
	}{
		{name: "grown", start: content[:len(content)-1], resize: content},
		{name: "grown to an existing blob", start: content[:len(content)-1], resize: content, existing: content},
		{name: "grown over an incomplete blob", start: content[:5], resize: content, existing: content[:5]},
		{name: "emptied", start: content, resize: []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := &resizeDriver{StorageDriver: inmemory.New()}
			blobs := newTestBlobs(t, driver)
			dgst := digest.SHA512.FromBytes(tc.resize)
			if tc.existing != nil {
				blobPath, err := pathFor(blobDataPathSpec{digest: dgst})
				if err != nil {
					t.Fatal(err)
				}
				if err := driver.PutContent(t.Context(), blobPath, tc.existing); err != nil {
					t.Fatal(err)
				}
			}

			upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, tc.start))
			driver.upload = upload.(*blobWriter).path
			driver.resize = func() error { return driver.PutContent(t.Context(), driver.upload, tc.resize) }
			desc, err := upload.Commit(t.Context(), v1.Descriptor{Digest: dgst})
			if invalid := (distribution.ErrBlobInvalidDigest{}); !errors.As(err, &invalid) {
				t.Fatalf("Commit: got size %d, %v, want an invalid digest error", desc.Size, err)
			}
		})
	}
}

// A blob of the wrong size, such as one an interrupted Move left behind, must
// not be linked to.
func TestCommitReplacesIncompleteBlob(t *testing.T) {
	driver := inmemory.New()
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")
	dgst := digest.FromBytes(content)
	blobPath, err := pathFor(blobDataPathSpec{digest: dgst})
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.PutContent(t.Context(), blobPath, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content)).Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(err)
	}
	if got, err := blobs.Get(t.Context(), dgst); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// moveDriver records what is moved and can fail to do so, as it does when the
// request is cancelled. Like a remote driver it refuses a cancelled context.
type moveDriver struct {
	storagedriver.StorageDriver
	src        string
	disconnect context.CancelFunc
}

func (d *moveDriver) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.StorageDriver.Delete(ctx, p)
}

func (d *moveDriver) Move(ctx context.Context, src, dst string) error {
	d.src = src
	if d.disconnect != nil {
		d.disconnect()
		return ctx.Err()
	}
	return d.StorageDriver.Move(ctx, src, dst)
}

func TestCommitDiscardsCopyAfterFailedMove(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := &moveDriver{StorageDriver: inmemory.New(), disconnect: cancel}
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")

	upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
	if _, err := upload.Commit(ctx, v1.Descriptor{Digest: digest.FromBytes(content)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit: got %v, want %v", err, context.Canceled)
	}
	if _, err := driver.Stat(t.Context(), driver.src); !errors.As(err, &storagedriver.PathNotFoundError{}) {
		t.Fatalf("copy exists at %q (err %v)", driver.src, err)
	}
}

// Nobody else can have an upload open that is committed by the writer that
// created it, as the pull-through cache does. It needs no copy.
func TestCommitMovesUploadThatWasNeverResumed(t *testing.T) {
	driver := &moveDriver{StorageDriver: inmemory.New()}
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")
	upload, err := blobs.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := upload.Write(content); err != nil {
		t.Fatal(err)
	}
	if _, err := upload.Commit(t.Context(), v1.Descriptor{Digest: digest.FromBytes(content)}); err != nil {
		t.Fatal(err)
	}
	if want := upload.(*blobWriter).path; driver.src != want {
		t.Fatalf("moved %q, want the upload %q", driver.src, want)
	}
}

// pushDriver has another client push the same blob while an upload is copied.
type pushDriver struct {
	storagedriver.StorageDriver
	push  func()
	moves int
}

func (d *pushDriver) Writer(ctx context.Context, p string, append bool) (storagedriver.FileWriter, error) {
	if push := d.push; push != nil && strings.HasPrefix(path.Base(p), "verified-") {
		d.push = nil
		push()
	}
	return d.StorageDriver.Writer(ctx, p, append)
}

func (d *pushDriver) Move(ctx context.Context, src, dst string) error {
	d.moves++
	return d.StorageDriver.Move(ctx, src, dst)
}

// The copy of a large upload takes a while. A blob published meanwhile must be
// left alone: a Move that is interrupted could damage it.
func TestCommitKeepsBlobPublishedDuringCopy(t *testing.T) {
	driver := &pushDriver{StorageDriver: inmemory.New()}
	blobs := newTestBlobs(t, driver)
	content := []byte("genuine content")
	dgst := digest.FromBytes(content)

	upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
	other := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
	driver.push = func() {
		if _, err := other.Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
			t.Error(err)
		}
	}
	if _, err := upload.Commit(t.Context(), v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(err)
	}
	if driver.moves != 1 {
		t.Errorf("blob was moved into place %d times, want once", driver.moves)
	}
	dir := path.Dir(upload.(*blobWriter).path)
	if _, err := driver.Stat(t.Context(), dir); !errors.As(err, &storagedriver.PathNotFoundError{}) {
		t.Errorf("upload directory %s exists after commit (err %v)", dir, err)
	}
}

// failingDriver fails either to look for the blob once the upload is copied,
// or to close the copy.
type failingDriver struct {
	storagedriver.StorageDriver
	blob, copy          string
	failStat, failClose error
}

type failingWriter struct {
	storagedriver.FileWriter
	err error
}

func (d *failingDriver) Stat(ctx context.Context, p string) (storagedriver.FileInfo, error) {
	if p == d.blob && d.copy != "" && d.failStat != nil {
		return nil, d.failStat
	}
	return d.StorageDriver.Stat(ctx, p)
}

func (d *failingDriver) Writer(ctx context.Context, p string, append bool) (storagedriver.FileWriter, error) {
	fw, err := d.StorageDriver.Writer(ctx, p, append)
	if err == nil && strings.HasPrefix(path.Base(p), "verified-") {
		d.copy = p
		return &failingWriter{FileWriter: fw, err: d.failClose}, nil
	}
	return fw, err
}

func (w *failingWriter) Close() error {
	return errors.Join(w.FileWriter.Close(), w.err)
}

// Whatever fails once the copy is complete, it must not be left behind.
func TestCommitDiscardsCopyAfterLateFailure(t *testing.T) {
	content := []byte("genuine content")
	dgst := digest.FromBytes(content)
	blobPath, err := pathFor(blobDataPathSpec{digest: dgst})
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("storage failed")
	for name, driver := range map[string]*failingDriver{
		"stat":  {failStat: failure},
		"close": {failClose: failure},
	} {
		t.Run(name, func(t *testing.T) {
			driver.StorageDriver, driver.blob = inmemory.New(), blobPath
			blobs := newTestBlobs(t, driver)
			upload := resumeTestUpload(t, blobs, startTestUpload(t, blobs, content))
			if _, err := upload.Commit(t.Context(), v1.Descriptor{Digest: dgst}); !errors.Is(err, failure) {
				t.Fatalf("Commit: got %v, want %v", err, failure)
			}
			if _, err := driver.StorageDriver.Stat(t.Context(), driver.copy); !errors.As(err, &storagedriver.PathNotFoundError{}) {
				t.Fatalf("copy exists at %q (err %v)", driver.copy, err)
			}
		})
	}
}
