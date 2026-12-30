package storage

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/internal/uuid"
	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/base"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
)

func testUploadFS(t *testing.T, numUploads int, repoName string, startedAt time.Time) (driver.StorageDriver, context.Context) {
	d := inmemory.New()
	ctx := context.Background()
	for range numUploads {
		addUploads(ctx, t, d, uuid.NewString(), repoName, startedAt)
	}
	return d, ctx
}

func addUploads(ctx context.Context, t *testing.T, d driver.StorageDriver, uploadID, repo string, startedAt time.Time) {
	dataPath, err := pathFor(uploadDataPathSpec{name: repo, id: uploadID})
	if err != nil {
		t.Fatal("Unable to resolve path")
	}
	if err := d.PutContent(ctx, dataPath, []byte("")); err != nil {
		t.Fatal("Unable to write data file")
	}

	startedAtPath, err := pathFor(uploadStartedAtPathSpec{name: repo, id: uploadID})
	if err != nil {
		t.Fatal("Unable to resolve path")
	}

	if err := d.PutContent(ctx, startedAtPath, []byte(startedAt.Format(time.RFC3339))); err != nil {
		t.Fatal("Unable to write startedAt file")
	}
}

func TestPurgeGather(t *testing.T) {
	uploadCount := 5
	fs, ctx := testUploadFS(t, uploadCount, "test-repo", time.Now())
	uploadData, errs := getOutstandingUploads(ctx, fs)
	if len(errs) != 0 {
		t.Errorf("Unexpected errors: %q", errs)
	}
	if len(uploadData) != uploadCount {
		t.Errorf("Unexpected upload file count: %d != %d", uploadCount, len(uploadData))
	}
}

func TestPurgeNone(t *testing.T) {
	fs, ctx := testUploadFS(t, 10, "test-repo", time.Now())
	oneHourAgo := time.Now().Add(-1 * time.Hour)
	deleted, errs := PurgeUploads(ctx, fs, oneHourAgo, true)
	if len(errs) != 0 {
		t.Error("Unexpected errors", errs)
	}
	if len(deleted) != 0 {
		t.Errorf("Unexpectedly deleted files for time: %s", oneHourAgo)
	}
}

func TestPurgeAll(t *testing.T) {
	uploadCount := 10
	oneHourAgo := time.Now().Add(-1 * time.Hour)
	fs, ctx := testUploadFS(t, uploadCount, "test-repo", oneHourAgo)

	// Ensure > 1 repos are purged
	addUploads(ctx, t, fs, uuid.NewString(), "test-repo2", oneHourAgo)
	uploadCount++

	deleted, errs := PurgeUploads(ctx, fs, time.Now(), true)
	if len(errs) != 0 {
		t.Error("Unexpected errors:", errs)
	}
	fileCount := uploadCount
	if len(deleted) != fileCount {
		t.Errorf("Unexpectedly deleted file count %d != %d",
			len(deleted), fileCount)
	}
}

func TestPurgeSome(t *testing.T) {
	oldUploadCount := 5
	oneHourAgo := time.Now().Add(-1 * time.Hour)
	fs, ctx := testUploadFS(t, oldUploadCount, "library/test-repo", oneHourAgo)

	newUploadCount := 4

	for range newUploadCount {
		addUploads(ctx, t, fs, uuid.NewString(), "test-repo", time.Now().Add(1*time.Hour))
	}

	deleted, errs := PurgeUploads(ctx, fs, time.Now(), true)
	if len(errs) != 0 {
		t.Error("Unexpected errors:", errs)
	}
	if len(deleted) != oldUploadCount {
		t.Errorf("Unexpectedly deleted file count %d != %d",
			len(deleted), oldUploadCount)
	}
}

func TestPurgeOnlyUploads(t *testing.T) {
	oldUploadCount := 5
	oneHourAgo := time.Now().Add(-1 * time.Hour)
	fs, ctx := testUploadFS(t, oldUploadCount, "test-repo", oneHourAgo)

	// Create a directory tree outside _uploads and ensure
	// these files aren't deleted.
	dataPath, err := pathFor(uploadDataPathSpec{name: "test-repo", id: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	nonUploadPath := strings.ReplaceAll(dataPath, "_upload", "_important")
	if strings.Contains(nonUploadPath, "_upload") {
		t.Fatal("Non-upload path not created correctly")
	}

	nonUploadFile := path.Join(nonUploadPath, "file")
	if err = fs.PutContent(ctx, nonUploadFile, []byte("")); err != nil {
		t.Fatal("Unable to write data file")
	}

	deleted, errs := PurgeUploads(ctx, fs, time.Now(), true)
	if len(errs) != 0 {
		t.Error("Unexpected errors", errs)
	}
	for _, file := range deleted {
		if !strings.Contains(file, "_upload") {
			t.Error("Non-upload file deleted")
		}
	}
}

func TestPurgeMissingStartedAt(t *testing.T) {
	oneHourAgo := time.Now().Add(-1 * time.Hour)
	fs, ctx := testUploadFS(t, 1, "test-repo", oneHourAgo)

	err := fs.Walk(ctx, "/", func(fileInfo driver.FileInfo) error {
		filePath := fileInfo.Path()
		_, file := path.Split(filePath)

		if file == "startedat" {
			if err := fs.Delete(ctx, filePath); err != nil {
				t.Fatalf("Unable to delete startedat file: %s", filePath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Unexpected error during Walk: %s ", err.Error())
	}
	deleted, errs := PurgeUploads(ctx, fs, time.Now(), true)
	if len(errs) > 0 {
		t.Errorf("Unexpected errors")
	}
	if len(deleted) > 0 {
		t.Errorf("Files unexpectedly deleted: %s", deleted)
	}
}

// purgeAbortDriver records the prefixes PurgeUploads asks to abort multipart
// uploads under, and can be made to fail. Incomplete parts are not listable
// objects, so a purge that only deletes the directory leaves them behind.
type purgeAbortDriver struct {
	driver.StorageDriver
	aborted  []string
	abortErr error
}

func (d *purgeAbortDriver) AbortMultipartUploads(ctx context.Context, prefix string) error {
	d.aborted = append(d.aborted, prefix)
	return d.abortErr
}

func TestPurgeAbortsMultipartUploads(t *testing.T) {
	inner, ctx := testUploadFS(t, 2, "test-repo", time.Now().Add(-48*time.Hour))
	d := &purgeAbortDriver{StorageDriver: inner}

	deleted, errs := PurgeUploads(ctx, d, time.Now().Add(-24*time.Hour), true)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %q", errs)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted %d directories, want 2", len(deleted))
	}
	if len(d.aborted) != 2 {
		t.Fatalf("multipart aborts = %v, want one per purged upload", d.aborted)
	}
	for _, prefix := range d.aborted {
		if !strings.Contains(prefix, "_uploads") {
			t.Fatalf("abort prefix %q is not an upload directory", prefix)
		}
	}
}

// Drivers reach the registry wrapped in base.Base, which only promotes the
// methods of the StorageDriver interface it embeds.
func TestPurgeAbortsMultipartUploadsThroughWrapper(t *testing.T) {
	inner, ctx := testUploadFS(t, 1, "test-repo", time.Now().Add(-48*time.Hour))
	aborter := &purgeAbortDriver{StorageDriver: inner}
	wrapped := &base.Base{StorageDriver: aborter}

	deleted, errs := PurgeUploads(ctx, wrapped, time.Now().Add(-24*time.Hour), true)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %q", errs)
	}
	if len(deleted) != 1 {
		t.Fatalf("deleted %d directories, want 1", len(deleted))
	}
	if len(aborter.aborted) != 1 {
		t.Fatalf("multipart aborts = %v, want the wrapped driver to be asked", aborter.aborted)
	}
}

func TestPurgeAbortFailureKeepsDirectory(t *testing.T) {
	inner, ctx := testUploadFS(t, 1, "test-repo", time.Now().Add(-48*time.Hour))
	d := &purgeAbortDriver{StorageDriver: inner, abortErr: errors.New("abort unavailable")}

	deleted, errs := PurgeUploads(ctx, d, time.Now().Add(-24*time.Hour), true)
	if len(deleted) != 0 {
		t.Fatalf("directories reported as reclaimed after a failed abort: %v", deleted)
	}
	if len(errs) != 1 {
		t.Fatalf("abort failure not reported: %q", errs)
	}
	// The parts outlive the directory, so it has to stay discoverable for the
	// next purge to retry the abort.
	uploads, errs := getOutstandingUploads(ctx, d)
	if len(errs) != 0 || len(uploads) != 1 {
		t.Fatalf("upload directory not left for a later purge: %v, %q", uploads, errs)
	}
}
