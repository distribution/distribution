package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/internal/uuid"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

var errResumableDigestNotAvailable = errors.New("resumable digest not available")

const (
	// digestSha256Empty is the canonical sha256 digest of empty data
	digestSha256Empty = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	// copyCleanupTimeout bounds cleanup that goes on after the client is gone.
	// There is one file to remove, which takes a few calls to the storage, so a
	// minute is plenty and a stuck call does not hold the request for long. If
	// it runs out, a finished copy is left to upload purging.
	copyCleanupTimeout = time.Minute
)

// blobWriter is used to control the various aspects of resumable
// blob upload.
type blobWriter struct {
	ctx       context.Context
	blobStore *linkedBlobStore

	id        string
	startedAt time.Time
	digester  digest.Digester
	written   int64 // track the write to digester

	fileWriter storagedriver.FileWriter
	driver     storagedriver.StorageDriver
	path       string

	resumed                bool // others may have the upload open too
	resumableDigestEnabled bool
	closed                 bool
	committed              bool
	cancelled              bool
}

var _ distribution.BlobWriter = &blobWriter{}

// ID returns the identifier for this upload.
func (bw *blobWriter) ID() string {
	return bw.id
}

func (bw *blobWriter) StartedAt() time.Time {
	return bw.startedAt
}

// Commit marks the upload as completed, returning a valid descriptor. The
// final size and digest are checked against the first descriptor provided.
func (bw *blobWriter) Commit(ctx context.Context, desc v1.Descriptor) (v1.Descriptor, error) {
	dcontext.GetLogger(ctx).Debug("(*blobWriter).Commit")

	if err := bw.fileWriter.Commit(ctx); err != nil {
		return v1.Descriptor{}, err
	}

	bw.Close()
	desc.Size = bw.Size()

	canonical, err := bw.validateBlob(ctx, desc)
	if err != nil {
		return v1.Descriptor{}, err
	}

	if err := bw.publishBlob(ctx, canonical); err != nil {
		return v1.Descriptor{}, err
	}

	if err := bw.blobStore.linkBlob(ctx, canonical, desc.Digest); err != nil {
		return v1.Descriptor{}, err
	}

	if err := bw.removeResources(ctx); err != nil {
		return v1.Descriptor{}, err
	}

	err = bw.blobStore.blobAccessController.SetDescriptor(ctx, canonical.Digest, canonical)
	if err != nil {
		return v1.Descriptor{}, err
	}

	bw.committed = true
	return canonical, nil
}

// Cancel the blob upload process, releasing any resources associated with
// the writer and canceling the operation.
func (bw *blobWriter) Cancel(ctx context.Context) error {
	dcontext.GetLogger(ctx).Debug("(*blobWriter).Cancel")
	if err := bw.fileWriter.Cancel(ctx); err != nil {
		return err
	}
	bw.cancelled = true

	if err := bw.Close(); err != nil {
		dcontext.GetLogger(ctx).Errorf("error closing blobwriter: %s", err)
	}

	return bw.removeResources(ctx)
}

func (bw *blobWriter) Size() int64 {
	return bw.fileWriter.Size()
}

func (bw *blobWriter) Write(p []byte) (int, error) {
	// Ensure that the current write offset matches how many bytes have been
	// written to the digester. If not, we need to update the digest state to
	// match the current write position.
	if err := bw.resumeDigest(bw.blobStore.ctx); err != nil && err != errResumableDigestNotAvailable {
		return 0, err
	}

	_, err := bw.fileWriter.Write(p)
	if err != nil {
		return 0, err
	}

	n, err := bw.digester.Hash().Write(p)
	bw.written += int64(n)

	return n, err
}

func (bw *blobWriter) ReadFrom(r io.Reader) (n int64, err error) {
	// Ensure that the current write offset matches how many bytes have been
	// written to the digester. If not, we need to update the digest state to
	// match the current write position.
	if err := bw.resumeDigest(bw.blobStore.ctx); err != nil && err != errResumableDigestNotAvailable {
		return 0, err
	}

	// Using a TeeReader instead of MultiWriter ensures Copy returns
	// the amount written to the digester as well as ensuring that we
	// write to the fileWriter first
	tee := io.TeeReader(r, bw.fileWriter)
	nn, err := io.Copy(bw.digester.Hash(), tee)
	bw.written += nn

	return nn, err
}

func (bw *blobWriter) Close() error {
	if bw.committed {
		return errors.New("blobwriter close after commit")
	}

	if bw.cancelled {
		// The upload is being discarded, so there is no hash state worth
		// saving. Writing it would recreate the upload directory after
		// removeResources deleted it, without a startedat file, and
		// PurgeUploads never removes such a directory. The file writer has
		// already been cancelled, so an error from closing it is expected.
		_ = bw.fileWriter.Close()
		return nil
	}

	if !bw.resumableDigestEnabled {
		return bw.fileWriter.Close()
	}

	// Do not checkpoint the same writer again after a successful close, nor one
	// whose digester is at offset zero: that state is never read, and writing it
	// could recreate an upload that has been removed since it was resumed.
	if !bw.closed && bw.written > 0 {
		if err := bw.storeHashState(bw.blobStore.ctx); err != nil && err != errResumableDigestNotAvailable {
			return err
		}
	}

	err := bw.fileWriter.Close()
	if err == nil {
		bw.closed = true
	}
	return err
}

// validateBlob checks the data against the digest, returning an error if it
// does not match. The canonical descriptor is returned.
func (bw *blobWriter) validateBlob(ctx context.Context, desc v1.Descriptor) (v1.Descriptor, error) {
	var (
		verified, fullHash bool
		canonical          digest.Digest
	)

	if desc.Digest == "" {
		// if no descriptors are provided, we have nothing to validate
		// against. We don't really want to support this for the registry.
		return v1.Descriptor{}, distribution.ErrBlobInvalidDigest{
			Reason: fmt.Errorf("cannot validate against empty digest"),
		}
	}

	if err := desc.Digest.Validate(); err != nil {
		return v1.Descriptor{}, distribution.ErrBlobInvalidDigest{
			Digest: desc.Digest,
			Reason: err,
		}
	}

	var size int64

	// Stat the on disk file
	if fi, err := bw.driver.Stat(ctx, bw.path); err != nil {
		switch err := err.(type) {
		case storagedriver.PathNotFoundError:
			// Expected if no data was received: the size is zero then.
		default:
			// Any other error we want propagated up the stack.
			return v1.Descriptor{}, err
		}
	} else {
		if fi.IsDir() {
			return v1.Descriptor{}, fmt.Errorf("unexpected directory at upload location %q", bw.path)
		}

		size = fi.Size()
	}

	if desc.Size != size {
		return v1.Descriptor{}, distribution.ErrBlobInvalidLength
	}

	// TODO(stevvooe): This section is very meandering. Need to be broken down
	// to be a lot more clear.

	if err := bw.resumeDigest(ctx); err == nil {
		canonical = bw.digester.Digest()

		if canonical.Algorithm() == desc.Digest.Algorithm() {
			// Common case: client and server prefer the same canonical digest
			// algorithm - currently SHA256.
			verified = desc.Digest == canonical
		} else {
			// The client wants to use a different digest algorithm. They'll just
			// have to be patient and wait for us to download and re-hash the
			// uploaded content using that digest algorithm.
			fullHash = true
		}
	} else if err == errResumableDigestNotAvailable {
		// Not using resumable digests, so we need to hash the entire layer.
		fullHash = true
	} else {
		return v1.Descriptor{}, err
	}

	if fullHash {
		// a fantastic optimization: if the written data and the size are
		// the same, we don't need to read the data from the backend. This is
		// because we've written the entire file in the lifecycle of the
		// current instance.
		if bw.written == size && bw.digester.Digest().Algorithm() == desc.Digest.Algorithm() {
			canonical = bw.digester.Digest()
			verified = desc.Digest == canonical
		}

		// If the check based on size fails, we fall back to the slowest of
		// paths. We may be able to make the size-based check a stronger
		// guarantee, so this may be defensive.
		if !verified {
			// Read the file from the backend driver and validate it.
			fr, err := newFileReader(ctx, bw.driver, bw.path, desc.Size)
			if err != nil {
				return v1.Descriptor{}, err
			}
			defer fr.Close()

			// desc.Digest was validated above, so its algorithm is available.
			digester := desc.Digest.Algorithm().Digester()
			n, err := io.Copy(digester.Hash(), fr)
			if err != nil {
				return v1.Descriptor{}, err
			}
			if n != desc.Size {
				return v1.Descriptor{}, errUploadChanged(desc.Digest)
			}

			canonical = digester.Digest()
			verified = desc.Digest == canonical
		}
	}

	if !verified {
		dcontext.GetLoggerWithFields(ctx,
			map[any]any{
				"canonical": canonical,
				"provided":  desc.Digest,
			}, "canonical", "provided").
			Errorf("canonical digest does match provided digest")
		return v1.Descriptor{}, distribution.ErrBlobInvalidDigest{
			Digest: desc.Digest,
			Reason: fmt.Errorf("content does not match digest"),
		}
	}

	// update desc with canonical hash
	desc.Digest = canonical

	if desc.MediaType == "" {
		desc.MediaType = "application/octet-stream"
	}

	return desc, nil
}

// publishBlob puts the data into its final, hash-qualified destination,
// identified by the digest in desc. An upload that was resumed is not moved
// there itself: another request, possibly on another registry instance, may
// still have it open for writing. A copy is, once its digest and size match.
func (bw *blobWriter) publishBlob(ctx context.Context, desc v1.Descriptor) error {
	blobPath, err := pathFor(blobDataPathSpec{
		digest: desc.Digest,
	})
	if err != nil {
		return err
	}

	if exists, err := bw.blobExists(ctx, blobPath, desc.Size); err != nil || exists {
		return err
	}

	// An empty upload may not have a file on disk.
	if desc.Digest == desc.Digest.Algorithm().FromBytes(nil) {
		if desc.Size != 0 {
			return errUploadChanged(desc.Digest)
		}
		return bw.blobStore.driver.PutContent(ctx, blobPath, []byte{})
	}

	// Only the writer that created the upload has had it open.
	if !bw.resumed {
		return bw.blobStore.driver.Move(ctx, bw.path, blobPath)
	}

	// Verify the copy at a path no other request knows. At the blob path, a
	// concurrent push of the same digest could link to it too early.
	verifiedPath, err := pathFor(uploadVerifiedPathSpec{
		name: bw.blobStore.repository.Named().Name(),
		id:   bw.id,
		copy: uuid.NewString(),
	})
	if err != nil {
		return err
	}
	moved := false
	defer func() {
		if moved {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copyCleanupTimeout)
		defer cancel()
		switch err := bw.blobStore.driver.Delete(cleanupCtx, verifiedPath).(type) {
		case nil, storagedriver.PathNotFoundError: // an incomplete copy is gone already
		default:
			dcontext.GetLogger(ctx).Errorf("unable to delete verified copy %q: %v", verifiedPath, err)
		}
	}()
	if err := bw.copyVerified(ctx, verifiedPath, desc); err != nil {
		return err
	}

	// Another push may have published the blob during the copy.
	if exists, err := bw.blobExists(ctx, blobPath, desc.Size); err != nil || exists {
		return err
	}

	// TODO(stevvooe): We should also write the mediatype when executing this move.

	if err := bw.blobStore.driver.Move(ctx, verifiedPath, blobPath); err != nil {
		return err
	}
	moved = true
	return nil
}

// blobExists reports whether there is a blob of the given size at blobPath.
func (bw *blobWriter) blobExists(ctx context.Context, blobPath string, size int64) (bool, error) {
	fi, err := bw.blobStore.driver.Stat(ctx, blobPath)
	if err != nil {
		if _, ok := err.(storagedriver.PathNotFoundError); ok {
			return false, nil
		}
		return false, err
	}
	// If the path exists, we can assume that the content has already been
	// uploaded, since the blob storage is content-addressable. While it may be
	// corrupted, detection of such corruption belongs elsewhere. A blob of
	// another size is incomplete though, and must not be linked to.
	return fi.Size() == size, nil
}

func errUploadChanged(dgst digest.Digest) error {
	return distribution.ErrBlobInvalidDigest{
		Digest: dgst,
		Reason: errors.New("upload changed while it was being committed"),
	}
}

// copyVerified copies the upload to dst, and discards the copy if it does not
// match the digest and size in desc.
func (bw *blobWriter) copyVerified(ctx context.Context, dst string, desc v1.Descriptor) (err error) {
	src, err := bw.blobStore.driver.Reader(ctx, bw.path, 0)
	if err != nil {
		return err
	}
	defer src.Close()

	fw, err := bw.blobStore.driver.Writer(ctx, dst, false)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copyCleanupTimeout)
			defer cancel()
			if cErr := fw.Cancel(cleanupCtx); cErr != nil {
				dcontext.GetLogger(ctx).Errorf("unable to cancel copy to %q: %v", dst, cErr)
			}
		}
		// Close a cancelled writer too, to release its buffers.
		if cErr := fw.Close(); err == nil {
			err = cErr
		}
	}()

	// One byte more than expected is enough to notice that the upload grew.
	verifier := desc.Digest.Verifier()
	n, err := io.Copy(fw, io.TeeReader(io.LimitReader(src, desc.Size+1), verifier))
	if err != nil {
		return err
	}
	if n != desc.Size || !verifier.Verified() {
		return errUploadChanged(desc.Digest)
	}
	if err := fw.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

// removeResources should clean up all resources associated with the upload
// instance. An error will be returned if the clean up cannot proceed. If the
// resources are already not present, no error will be returned.
func (bw *blobWriter) removeResources(ctx context.Context) error {
	dataPath, err := pathFor(uploadDataPathSpec{
		name: bw.blobStore.repository.Named().Name(),
		id:   bw.id,
	})
	if err != nil {
		return err
	}

	// Resolve and delete the containing directory, which should include any
	// upload related files.
	dirPath := path.Dir(dataPath)
	if err := bw.blobStore.driver.Delete(ctx, dirPath); err != nil {
		switch err := err.(type) {
		case storagedriver.PathNotFoundError:
			break // already gone!
		default:
			// This should be uncommon enough such that returning an error
			// should be okay. At this point, the upload should be mostly
			// complete, but perhaps the backend became unaccessible.
			dcontext.GetLogger(ctx).Errorf("unable to delete layer upload resources %q: %v", dirPath, err)
			return err
		}
	}

	return nil
}

func (bw *blobWriter) Reader() (io.ReadCloser, error) {
	// todo(richardscothern): Change to exponential backoff, i=0.5, e=2, n=4
	try := 1
	for try <= 5 {
		_, err := bw.driver.Stat(bw.ctx, bw.path)
		if err == nil {
			break
		}
		switch err.(type) {
		case storagedriver.PathNotFoundError:
			dcontext.GetLogger(bw.ctx).Debugf("Nothing found on try %d, sleeping...", try)
			time.Sleep(1 * time.Second)
			try++
		default:
			return nil, err
		}
	}

	readCloser, err := bw.driver.Reader(bw.ctx, bw.path, 0)
	if err != nil {
		return nil, err
	}

	return readCloser, nil
}
