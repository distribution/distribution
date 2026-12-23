package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/reference"
)

type proxyBlobStore struct {
	downloads         *sync.Map
	localStore        distribution.BlobStore
	localStatter      distribution.BlobStatter
	remoteStore       distribution.BlobStore
	scheduler         *scheduler.Cache
	cache             *blobCache
	cacheWriteTimeout time.Duration
	rangePassthrough  bool
	repositoryName    reference.Named
	authChallenger    authChallenger
}

var _ distribution.BlobStore = &proxyBlobStore{}

// A download completes when the cache has verified the blob, before any
// client starts reading it. Each request serves its own response.
type blobDownload struct {
	done chan struct{}
	desc v1.Descriptor
	err  error
}

func setResponseHeaders(h http.Header, desc v1.Descriptor, digest digest.Digest) {
	h.Set("Content-Length", strconv.FormatInt(desc.Size, 10))
	h.Set("Content-Type", desc.MediaType)
	h.Set("Docker-Content-Digest", digest.String())
	h.Set("Etag", fmt.Sprintf(`"%s"`, digest))
}

var blobCopyPool = sync.Pool{
	New: func() any { return new([32 * 1024]byte) },
}

// blobResponseWriter sets the blob headers on the first body write. Until then
// the handler can still send an error response with its own headers.
type blobResponseWriter struct {
	dst    io.Writer
	header http.Header
	desc   v1.Descriptor
	digest digest.Digest
}

func (w *blobResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.header != nil {
		setResponseHeaders(w.header, w.desc, w.digest)
		w.header = nil
	}
	return w.dst.Write(p)
}

func (pbs *proxyBlobStore) serveBlobRange(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest) (bool, error) {
	if !pbs.rangePassthrough || r.Method != http.MethodGet || r.Header.Get("Range") == "" {
		return false, nil
	}

	// The size-based cache handler skips the preliminary Stat. The origin client needs
	// the expected size to verify a chunked 200 when Range is ignored.
	if pbs.cache != nil {
		if _, err := pbs.remoteStore.Stat(ctx, dgst); err != nil {
			return true, err
		}
	}

	// Pass-through responses never populate the cache. The origin client
	// verifies a full 200 fallback before writing to the response.
	err := pbs.remoteStore.ServeBlob(ctx, w, r, dgst)
	status := ctx.Value("http.response.status")
	if err == nil && (status == http.StatusOK || status == http.StatusPartialContent) {
		written := ctx.Value("http.response.written").(int64)
		proxyMetrics.BlobPull(uint64(written))
		proxyMetrics.BlobPush(uint64(written), false)
	}
	return true, err
}

func (pbs *proxyBlobStore) acquire(ctx context.Context, dgst digest.Digest) (*scheduler.Handle, error) {
	return pbs.scheduler.Acquire(ctx, storage.CacheLink{Repository: pbs.repositoryName.Name(), Digest: dgst})
}

func (pbs *proxyBlobStore) localStat(ctx context.Context, handle *scheduler.Handle, dgst digest.Digest) (v1.Descriptor, error) {
	if !handle.Local() {
		return v1.Descriptor{}, distribution.ErrBlobUnknown
	}
	return pbs.localStore.Stat(handle.LocalContext(ctx), dgst)
}

func (pbs *proxyBlobStore) serveLocalBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest, handle *scheduler.Handle) (bool, error) {
	// In LRU mode ServeBlob checks the link and data directly. Avoid
	// repeating both lookups just to get a descriptor for metrics.
	var desc v1.Descriptor
	if pbs.cache == nil {
		var err error
		desc, err = pbs.localStat(ctx, handle, dgst)
		if err != nil {
			return false, nil
		}
	}

	contentType, hadType := w.Header()["Content-Type"]
	err := pbs.localStore.ServeBlob(handle.LocalContext(ctx), w, r, dgst)
	status := ctx.Value("http.response.status")
	if err == nil {
		if status == http.StatusTemporaryRedirect && handle.TracksRedirects() {
			handle.Redirected()
		}
		if pbs.cache == nil {
			proxyMetrics.BlobPush(uint64(desc.Size), true)
		}
		return true, nil
	}
	if status != 0 || !errors.Is(err, distribution.ErrBlobUnknown) {
		return false, err
	}

	// The local store sets Content-Type before opening the file.
	if hadType {
		w.Header()["Content-Type"] = contentType
	} else {
		w.Header().Del("Content-Type")
	}
	return false, nil
}

func (pbs *proxyBlobStore) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest) error {
	var success bool
	if pbs.cache != nil {
		if err := pbs.cache.acquire(ctx, dgst); err != nil {
			return err
		}
		defer func() { pbs.cache.finish(dgst, success) }()
	}
	handle, err := pbs.acquire(ctx, dgst)
	if err != nil {
		return err
	}
	defer handle.Release()

	// Local reads and range requests both need the response status.
	// The registry's HTTP handler already tracks it.
	if tracked, _ := dcontext.GetResponseWriter(ctx); tracked != w {
		ctx, w = dcontext.WithResponseWriter(ctx, w)
	}
	if served, err := pbs.serveLocalBlob(ctx, w, r, dgst, handle); served || err != nil {
		if served && pbs.cache != nil {
			// A short or failed response must not promote the blob.
			switch ctx.Value("http.response.status") {
			case http.StatusNotModified:
				success = true
			case http.StatusOK, http.StatusPartialContent:
				written := ctx.Value("http.response.written").(int64)
				length, parseErr := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
				if r.Method == http.MethodHead || (parseErr == nil && written == length) {
					success = true
					proxyMetrics.BlobPush(uint64(written), true)
				}
			}
		}
		return err
	}

	if err := pbs.authChallenger.tryEstablishChallenges(ctx); err != nil {
		return err
	}

	if served, err := pbs.serveBlobRange(ctx, w, r, dgst); served || err != nil {
		return err
	}

	ref, err := reference.WithDigest(pbs.repositoryName, dgst)
	if err != nil {
		return err
	}
	desc, hit, err := pbs.ensureCached(ctx, ref, handle)
	if err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Method == http.MethodHead || desc.Size == 0 {
		setResponseHeaders(w.Header(), desc, dgst)
		success = true
		proxyMetrics.BlobPush(uint64(desc.Size), hit)
		return nil
	}

	// Preserve the full response on a cold GET, even if the request had a
	// Range header and origin range pass-through is disabled.
	reader, err := pbs.localStore.Open(handle.LocalContext(ctx), dgst)
	if err != nil {
		return err
	}
	defer reader.Close()
	dst := &blobResponseWriter{dst: w, header: w.Header(), desc: desc, digest: dgst}
	buf := blobCopyPool.Get().(*[32 * 1024]byte)
	defer blobCopyPool.Put(buf)
	n, err := io.CopyBuffer(dst, io.LimitReader(reader, desc.Size), buf[:])
	if err != nil || n != desc.Size {
		if dst.header == nil {
			// The response has started. Don't append a JSON error to the blob.
			panic(http.ErrAbortHandler)
		}
		if err == nil {
			return io.EOF
		}
		return err
	}
	success = true
	proxyMetrics.BlobPush(uint64(desc.Size), hit)
	return nil
}

func (pbs *proxyBlobStore) ensureCached(ctx context.Context, ref reference.Canonical, handle *scheduler.Handle) (v1.Descriptor, bool, error) {
	key := ref.String()
	d := &blobDownload{done: make(chan struct{})}
	if pending, ok := pbs.downloads.LoadOrStore(key, d); ok {
		other := pending.(*blobDownload)
		select {
		case <-ctx.Done():
			return v1.Descriptor{}, false, ctx.Err()
		case <-other.done:
			return other.desc, true, other.err
		}
	}
	// Remove the entry before waking waiters so they can retry a failed download.
	defer close(d.done)
	defer pbs.downloads.Delete(key)

	// Other clients may be waiting, so give the shared cache check and
	// download their own deadline even if the first client disconnects.
	cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pbs.cacheWriteTimeout)
	defer cancel()

	// Another pull may have filled the cache. Confirm the file exists
	// because a cached descriptor can outlive it.
	if desc, err := pbs.localStat(cacheCtx, handle, ref.Digest()); err == nil {
		_, d.err = pbs.localStatter.Stat(cacheCtx, desc.Digest)
		if !errors.Is(d.err, distribution.ErrBlobUnknown) {
			d.desc = desc
			return desc, true, d.err
		}
	}

	d.desc, d.err = pbs.cacheBlob(cacheCtx, ref, handle)
	return d.desc, false, d.err
}

func (pbs *proxyBlobStore) cacheBlob(ctx context.Context, ref reference.Canonical, handle *scheduler.Handle) (v1.Descriptor, error) {
	dgst := ref.Digest()
	desc, err := pbs.remoteStore.Stat(ctx, dgst)
	if err != nil {
		return v1.Descriptor{}, err
	}
	remote, err := pbs.remoteStore.Open(ctx, dgst)
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer remote.Close()

	// Declare the algorithm up front so the upload stream-hashes with it
	// instead of re-reading the blob at commit.
	bw, err := pbs.localStore.Create(ctx, storage.WithDigestAlgorithm(dgst.Algorithm()))
	if err != nil {
		return v1.Descriptor{}, err
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		// Aborting a multipart upload may require a network request even
		// when the download timed out.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pbs.cacheWriteTimeout)
		defer cancel()
		if err := bw.Cancel(cleanupCtx); err != nil {
			dcontext.GetLogger(ctx).WithError(err).Error("Error canceling blob writer")
		}
	}()

	// Commit verifies the downloaded bytes against the requested digest.
	// No response headers or body can be sent until this succeeds.
	if _, err := io.CopyN(bw, remote, desc.Size); err != nil {
		return v1.Descriptor{}, err
	}
	desc.Digest = dgst
	err = handle.Publish(ctx, func() (digest.Digest, error) {
		stored, err := bw.Commit(ctx, desc)
		committed = err == nil
		if pbs.cache != nil {
			pbs.cache.record(ctx, dgst, storage.BlobLink{Repository: ref.Name()}, desc.Size, err)
		}
		return stored.Digest, err
	})
	if err != nil {
		return v1.Descriptor{}, err
	}
	proxyMetrics.BlobPull(uint64(desc.Size))
	return desc, nil
}

func (pbs *proxyBlobStore) Stat(ctx context.Context, dgst digest.Digest) (v1.Descriptor, error) {
	if pbs.cache != nil {
		if err := pbs.cache.acquire(ctx, dgst); err != nil {
			return v1.Descriptor{}, err
		}
		defer pbs.cache.finish(dgst, false)
	}
	handle, err := pbs.acquire(ctx, dgst)
	if err != nil {
		return v1.Descriptor{}, err
	}
	defer handle.Release()
	desc, err := pbs.localStat(ctx, handle, dgst)
	if err == nil {
		// The HTTP handler passes this digest to ServeBlob. An alias must
		// keep identifying the repository link the client requested.
		desc.Digest = dgst
		return desc, nil
	}

	if err != distribution.ErrBlobUnknown {
		return v1.Descriptor{}, err
	}

	if err := pbs.authChallenger.tryEstablishChallenges(ctx); err != nil {
		return v1.Descriptor{}, err
	}

	return pbs.remoteStore.Stat(ctx, dgst)
}

func (pbs *proxyBlobStore) Get(ctx context.Context, dgst digest.Digest) ([]byte, error) {
	var success bool
	if pbs.cache != nil {
		if err := pbs.cache.acquire(ctx, dgst); err != nil {
			return nil, err
		}
		defer func() { pbs.cache.finish(dgst, success) }()
	}
	handle, err := pbs.acquire(ctx, dgst)
	if err != nil {
		return nil, err
	}
	defer handle.Release()
	if handle.Local() {
		if blob, err := pbs.localStore.Get(handle.LocalContext(ctx), dgst); err == nil {
			success = true
			return blob, nil
		}
	}

	if err := pbs.authChallenger.tryEstablishChallenges(ctx); err != nil {
		return []byte{}, err
	}

	blob, err := pbs.remoteStore.Get(ctx, dgst)
	if err != nil {
		return []byte{}, err
	}

	err = handle.Publish(ctx, func() (digest.Digest, error) {
		stored, err := pbs.localStore.Put(storage.WithPutDigestAlgorithm(ctx, dgst.Algorithm()), "", blob)
		if pbs.cache != nil {
			pbs.cache.record(ctx, dgst, storage.BlobLink{Repository: pbs.repositoryName.Name()}, int64(len(blob)), err)
		}
		return stored.Digest, err
	})
	if err != nil {
		return []byte{}, err
	}
	success = true
	return blob, nil
}

// Unsupported functions
func (pbs *proxyBlobStore) Put(ctx context.Context, mediaType string, p []byte) (v1.Descriptor, error) {
	return v1.Descriptor{}, distribution.ErrUnsupported
}

func (pbs *proxyBlobStore) Create(ctx context.Context, options ...distribution.BlobCreateOption) (distribution.BlobWriter, error) {
	return nil, distribution.ErrUnsupported
}

func (pbs *proxyBlobStore) Resume(ctx context.Context, id string) (distribution.BlobWriter, error) {
	return nil, distribution.ErrUnsupported
}

func (pbs *proxyBlobStore) Mount(ctx context.Context, sourceRepo reference.Named, dgst digest.Digest) (v1.Descriptor, error) {
	return v1.Descriptor{}, distribution.ErrUnsupported
}

func (pbs *proxyBlobStore) Open(ctx context.Context, dgst digest.Digest) (io.ReadSeekCloser, error) {
	return nil, distribution.ErrUnsupported
}

func (pbs *proxyBlobStore) Delete(ctx context.Context, dgst digest.Digest) error {
	return distribution.ErrUnsupported
}
