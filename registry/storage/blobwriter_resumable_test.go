//go:build !noresumabledigest

package storage

import (
	"context"
	"errors"
	"strings"
	"testing"

	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
)

type checkpointDriver struct {
	storagedriver.StorageDriver
	writes int
	err    error
}

func (d *checkpointDriver) PutContent(ctx context.Context, path string, content []byte) error {
	if strings.Contains(path, "/hashstates/") {
		d.writes++
		if d.err != nil {
			return d.err
		}
	}
	return d.StorageDriver.PutContent(ctx, path, content)
}

type closeFailingWriter struct {
	storagedriver.FileWriter
	closes int
	err    error
	gcs    bool
}

// Close fails after closing the inner writer, as the drivers do when their
// final flush fails. With gcs set, a repeated close succeeds, as in the gcs
// driver.
func (w *closeFailingWriter) Close() error {
	w.closes++
	if w.gcs && w.closes > 1 {
		return nil
	}
	err := w.FileWriter.Close()
	if w.err != nil {
		return w.err
	}
	return err
}

func TestBlobWriterClose(t *testing.T) {
	checkpointErr := errors.New("checkpoint failed")
	closeErr := errors.New("driver close failed")
	for _, tc := range []struct {
		name          string
		disabled      bool
		checkpointErr error
		closeErr      error
		gcs           bool
		retryWrites   bool
	}{
		{name: "success"},
		{name: "disabled digests", disabled: true},
		{name: "checkpoint retry", checkpointErr: checkpointErr, retryWrites: true},
		{name: "driver close failure", closeErr: closeErr},
		{name: "gcs driver close failure", closeErr: closeErr, gcs: true},
		{name: "gcs checkpoint and driver close failure", checkpointErr: checkpointErr, closeErr: closeErr, gcs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			driver := &checkpointDriver{StorageDriver: inmemory.New()}
			registry, err := NewRegistry(ctx, driver)
			if err != nil {
				t.Fatal(err)
			}
			name, _ := reference.WithName("foo/bar")
			repository, err := registry.Repository(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			upload, err := repository.Blobs(ctx).Create(ctx)
			if err != nil {
				t.Fatal(err)
			}
			bw := upload.(*blobWriter)
			bw.resumableDigestEnabled = !tc.disabled
			writer := &closeFailingWriter{FileWriter: bw.fileWriter, err: tc.closeErr, gcs: tc.gcs}
			bw.fileWriter = writer
			if _, err := upload.Write([]byte{1, 2, 3}); err != nil {
				t.Fatal(err)
			}

			driver.err = tc.checkpointErr
			err = upload.Close()
			if tc.checkpointErr == nil && tc.closeErr == nil && err != nil {
				t.Fatalf("first close: %v", err)
			}
			for _, want := range []error{tc.checkpointErr, tc.closeErr} {
				if want != nil && !errors.Is(err, want) {
					t.Fatalf("first close: got %v, want %v", err, want)
				}
			}
			if tc.checkpointErr == nil && err != tc.closeErr {
				t.Fatalf("first close: got %v, want the driver error unwrapped", err)
			}
			wantWrites := 1
			if tc.disabled {
				wantWrites = 0
			}
			if writer.closes != 1 || driver.writes != wantWrites {
				t.Fatalf("first close: %d driver closes, %d checkpoints; want 1, %d", writer.closes, driver.writes, wantWrites)
			}

			driver.err, writer.err = nil, nil
			if tc.closeErr != nil {
				for range 2 {
					if err := upload.Close(); !errors.Is(err, tc.closeErr) {
						t.Fatalf("later close: got %v, want %v", err, tc.closeErr)
					}
				}
				if writer.closes != 1 || driver.writes != wantWrites {
					t.Fatalf("later close: %d driver closes, %d checkpoints; want 1, %d", writer.closes, driver.writes, wantWrites)
				}
				return
			}
			if tc.retryWrites {
				if err := upload.Close(); err != nil {
					t.Fatalf("retry: %v", err)
				}
				wantWrites++
				if writer.closes != 1 || driver.writes != wantWrites {
					t.Fatalf("retry: %d driver closes, %d checkpoints; want 1, %d", writer.closes, driver.writes, wantWrites)
				}
			}
			if err := upload.Close(); err == nil || err.Error() != "already closed" {
				t.Fatalf("repeated close: got %v, want driver already-closed error", err)
			}
			if writer.closes != 2 || driver.writes != wantWrites {
				t.Fatalf("repeated close: %d driver closes, %d checkpoints; want 2, %d", writer.closes, driver.writes, wantWrites)
			}
		})
	}
}
