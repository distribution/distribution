package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/cache/memory"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/distribution/distribution/v3/registry/storage/driver/inmemory"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

var (
	sbsMu      sync.Mutex
	randSource rand.Rand
)

type statsBlobStore struct {
	stats map[string]int
	blobs distribution.BlobStore
}

func init() {
	randSource = *rand.New(rand.NewSource(42))
}

func (sbs statsBlobStore) Put(ctx context.Context, mediaType string, p []byte) (v1.Descriptor, error) {
	sbsMu.Lock()
	sbs.stats["put"]++
	sbsMu.Unlock()

	return sbs.blobs.Put(ctx, mediaType, p)
}

func (sbs statsBlobStore) Get(ctx context.Context, dgst digest.Digest) ([]byte, error) {
	sbsMu.Lock()
	sbs.stats["get"]++
	sbsMu.Unlock()

	return sbs.blobs.Get(ctx, dgst)
}

func (sbs statsBlobStore) Create(ctx context.Context, options ...distribution.BlobCreateOption) (distribution.BlobWriter, error) {
	sbsMu.Lock()
	sbs.stats["create"]++
	var opts distribution.CreateOptions
	for _, option := range options {
		if err := option.Apply(&opts); err != nil {
			sbsMu.Unlock()
			return nil, err
		}
	}
	if opts.DigestAlgorithm != "" {
		sbs.stats["create:"+string(opts.DigestAlgorithm)]++
	}
	sbsMu.Unlock()

	return sbs.blobs.Create(ctx, options...)
}

func (sbs statsBlobStore) Resume(ctx context.Context, id string) (distribution.BlobWriter, error) {
	sbsMu.Lock()
	sbs.stats["resume"]++
	sbsMu.Unlock()

	return sbs.blobs.Resume(ctx, id)
}

func (sbs statsBlobStore) Open(ctx context.Context, dgst digest.Digest) (io.ReadSeekCloser, error) {
	sbsMu.Lock()
	sbs.stats["open"]++
	sbsMu.Unlock()

	return sbs.blobs.Open(ctx, dgst)
}

func (sbs statsBlobStore) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, dgst digest.Digest) error {
	sbsMu.Lock()
	sbs.stats["serveblob"]++
	sbsMu.Unlock()

	return sbs.blobs.ServeBlob(ctx, w, r, dgst)
}

func (sbs statsBlobStore) Stat(ctx context.Context, dgst digest.Digest) (v1.Descriptor, error) {
	sbsMu.Lock()
	sbs.stats["stat"]++
	sbsMu.Unlock()

	return sbs.blobs.Stat(ctx, dgst)
}

func (sbs statsBlobStore) Delete(ctx context.Context, dgst digest.Digest) error {
	sbsMu.Lock()
	sbs.stats["delete"]++
	sbsMu.Unlock()

	return sbs.blobs.Delete(ctx, dgst)
}

type testEnv struct {
	numUnique int
	inRemote  []v1.Descriptor
	store     proxyBlobStore
	ctx       context.Context
}

func (te *testEnv) LocalStats() *map[string]int {
	sbsMu.Lock()
	ls := te.store.localStore.(statsBlobStore).stats
	sbsMu.Unlock()
	return &ls
}

func (te *testEnv) RemoteStats() *map[string]int {
	sbsMu.Lock()
	rs := te.store.remoteStore.(statsBlobStore).stats
	sbsMu.Unlock()
	return &rs
}

// Populate remote store and record the digests
func makeTestEnv(t *testing.T, name string) *testEnv {
	t.Helper()

	nameRef, err := reference.WithName(name)
	if err != nil {
		t.Fatalf("unable to parse reference: %s", err)
	}

	ctx := context.Background()

	truthDir := t.TempDir()
	cacheDir := t.TempDir()

	localDriver, err := filesystem.FromParameters(map[string]any{
		"rootdirectory": truthDir,
	})
	if err != nil {
		t.Fatalf("unable to create filesystem driver: %s", err)
	}

	// todo: create a tempfile area here
	localRegistry, err := storage.NewRegistry(ctx, localDriver, storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)), storage.EnableRedirect, storage.DisableDigestResumption)
	if err != nil {
		t.Fatalf("error creating registry: %v", err)
	}
	localRepo, err := localRegistry.Repository(ctx, nameRef)
	if err != nil {
		t.Fatalf("unexpected error getting repo: %v", err)
	}

	cacheDriver, err := filesystem.FromParameters(map[string]any{
		"rootdirectory": cacheDir,
	})
	if err != nil {
		t.Fatalf("unable to create filesystem driver: %s", err)
	}

	truthRegistry, err := storage.NewRegistry(ctx, cacheDriver, storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)))
	if err != nil {
		t.Fatalf("error creating registry: %v", err)
	}
	truthRepo, err := truthRegistry.Repository(ctx, nameRef)
	if err != nil {
		t.Fatalf("unexpected error getting repo: %v", err)
	}

	truthBlobs := statsBlobStore{
		stats: make(map[string]int),
		blobs: truthRepo.Blobs(ctx),
	}

	localBlobs := statsBlobStore{
		stats: make(map[string]int),
		blobs: localRepo.Blobs(ctx),
	}

	s := scheduler.New(ctx, inmemory.New(), "/scheduler-state.json")

	proxyBlobStore := proxyBlobStore{
		repositoryName:    nameRef,
		downloads:         &sync.Map{},
		cacheWriteTimeout: 5 * time.Minute,
		remoteStore:       truthBlobs,
		localStore:        localBlobs,
		scheduler:         s,
		authChallenger:    &mockChallenger{},
	}

	te := &testEnv{
		store: proxyBlobStore,
		ctx:   ctx,
	}
	return te
}

func makeBlob(size int) []byte {
	blob := make([]byte, size)
	for i := range size {
		blob[i] = byte('A' + randSource.Int()%48)
	}
	return blob
}

func populate(t *testing.T, te *testEnv, blobCount, size, numUnique int) {
	var inRemote []v1.Descriptor

	for range numUnique {
		bytes := makeBlob(size)
		for j := 0; j < blobCount/numUnique; j++ {
			desc, err := te.store.remoteStore.Put(te.ctx, "", bytes)
			if err != nil {
				t.Fatal("Put in store")
			}

			inRemote = append(inRemote, desc)
		}
	}

	te.inRemote = inRemote
	te.numUnique = numUnique
}

func TestProxyStoreGet(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	localStats := te.LocalStats()
	remoteStats := te.RemoteStats()

	populate(t, te, 1, 10, 1)
	_, err := te.store.Get(te.ctx, te.inRemote[0].Digest)
	if err != nil {
		t.Fatal(err)
	}

	if (*localStats)["get"] != 1 && (*localStats)["put"] != 1 {
		t.Errorf("Unexpected local counts")
	}

	if (*remoteStats)["get"] != 1 {
		t.Errorf("Unexpected remote get count")
	}

	_, err = te.store.Get(te.ctx, te.inRemote[0].Digest)
	if err != nil {
		t.Fatal(err)
	}

	if (*localStats)["get"] != 2 && (*localStats)["put"] != 1 {
		t.Errorf("Unexpected local counts")
	}

	if (*remoteStats)["get"] != 1 {
		t.Errorf("Unexpected remote get count")
	}
}

func TestProxyStoreServeSha512(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	blob := makeBlob(1024)
	dgst := digest.SHA512.FromBytes(blob)

	rw, err := te.store.remoteStore.Create(te.ctx, storage.WithDigestAlgorithm(digest.SHA512))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Write(blob); err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Commit(te.ctx, v1.Descriptor{Digest: dgst}); err != nil {
		t.Fatal(err)
	}

	localStats := te.LocalStats()

	w := httptest.NewRecorder()
	r, err := http.NewRequest(http.MethodGet, "http://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := te.store.ServeBlob(te.ctx, w, r, dgst); err != nil {
		t.Fatal(err)
	}
	if got := w.Body.Bytes(); string(got) != string(blob) {
		t.Fatalf("unexpected blob content served: %d bytes", len(got))
	}

	// the cached copy is stored under (and was hashed with) the sha512 digest
	if _, err := te.store.localStore.Stat(te.ctx, dgst); err != nil {
		t.Fatalf("blob not cached locally under %v: %v", dgst, err)
	}
	if (*localStats)["create:sha512"] != 1 {
		t.Errorf("local blob was not created with the sha512 digest algorithm declared: %v", *localStats)
	}
}

func TestProxyStoreGetSha512(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	blob := makeBlob(1024)
	dgst := digest.SHA512.FromBytes(blob)

	if _, err := te.store.remoteStore.Put(storage.WithPutDigestAlgorithm(te.ctx, digest.SHA512), "", blob); err != nil {
		t.Fatal(err)
	}

	remoteStats := te.RemoteStats()

	got, err := te.store.Get(te.ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(blob) {
		t.Fatalf("unexpected blob content: %d bytes", len(got))
	}

	if _, err := te.store.localStore.Stat(te.ctx, dgst); err != nil {
		t.Fatalf("blob not cached locally under %v: %v", dgst, err)
	}

	// Second Get should hit local cache rather than remote.
	got, err = te.store.Get(te.ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(blob) {
		t.Fatalf("unexpected cached blob content: %d bytes", len(got))
	}
	if (*remoteStats)["get"] != 1 {
		t.Errorf("expected 1 remote get, got %d", (*remoteStats)["get"])
	}
}

func TestProxyStoreGetWithoutScheduler(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	te.store.scheduler = nil

	populate(t, te, 1, 10, 1)

	_, err := te.store.Get(te.ctx, te.inRemote[0].Digest)
	if err != nil {
		t.Fatal(err)
	}
}

func TestProxyStoreStat(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	remoteBlobCount := 1
	populate(t, te, remoteBlobCount, 10, 1)

	localStats := te.LocalStats()
	remoteStats := te.RemoteStats()

	// Stat - touches both stores
	for _, d := range te.inRemote {
		_, err := te.store.Stat(te.ctx, d.Digest)
		if err != nil {
			t.Fatal("Error stating proxy store")
		}
	}

	if (*localStats)["stat"] != remoteBlobCount {
		t.Errorf("Unexpected local stat count")
	}

	if (*remoteStats)["stat"] != remoteBlobCount {
		t.Errorf("Unexpected remote stat count")
	}

	if te.store.authChallenger.(*mockChallenger).count != len(te.inRemote) {
		t.Fatalf("Unexpected auth challenge count, got %#v", te.store.authChallenger)
	}
}

func TestProxyStoreETagRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "empty", data: []byte{}},
		{name: "one byte", data: []byte("x")},
		{name: "65 bytes", data: []byte(strings.Repeat("x", 65))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := makeTestEnv(t, "foo/bar")
			desc, err := te.store.remoteStore.Put(te.ctx, "application/octet-stream", tc.data)
			if err != nil {
				t.Fatal(err)
			}

			serve := func(etag string) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/", nil)
				r.Header.Set("If-None-Match", etag)
				w := httptest.NewRecorder()
				if err := te.store.ServeBlob(te.ctx, w, r, desc.Digest); err != nil {
					t.Fatal(err)
				}
				return w
			}

			cold := serve("")
			etag := cold.Header().Get("ETag")
			conditional := serve(etag)
			if conditional.Code != http.StatusNotModified || conditional.Body.Len() != 0 {
				t.Errorf("conditional GET with cold ETag %q returned status %d and %d body bytes", etag, conditional.Code, conditional.Body.Len())
			}

			warm := serve("")
			for _, w := range []*httptest.ResponseRecorder{cold, warm, serve(`"stale"`)} {
				if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), tc.data) {
					t.Errorf("full GET returned status %d and body %q", w.Code, w.Body.Bytes())
				}
				if got := w.Header().Get("Content-Length"); got != strconv.Itoa(len(tc.data)) {
					t.Errorf("Content-Length = %q, want %d", got, len(tc.data))
				}
				if got := w.Header().Get("Docker-Content-Digest"); got != desc.Digest.String() {
					t.Errorf("Docker-Content-Digest = %q, want %s", got, desc.Digest)
				}
				if got := w.Header().Get("ETag"); got != `"`+desc.Digest.String()+`"` {
					t.Errorf("ETag = %q, want quoted digest %s", got, desc.Digest)
				}
			}
		})
	}
}

// streamBlobStore supplies a controlled reader while retaining the real store's metadata.
type streamBlobStore struct {
	distribution.BlobStore
	reader  io.ReadCloser
	openErr error
	opens   int
}

func (s *streamBlobStore) Open(context.Context, digest.Digest) (io.ReadSeekCloser, error) {
	s.opens++
	if s.openErr != nil {
		return nil, s.openErr
	}
	return struct {
		io.ReadCloser
		io.Seeker
	}{s.reader, nil}, nil
}

type copyErrorRecorder struct {
	*httptest.ResponseRecorder
	writeErr error
}

func (w copyErrorRecorder) Write(p []byte) (int, error) {
	n, _ := w.ResponseRecorder.Write(p)
	return n, w.writeErr
}

func TestProxyStoreCacheCopyError(t *testing.T) {
	const size = 64
	for _, tc := range []struct {
		body     string
		writeErr error
	}{
		{},
		{body: "partial"},
		{body: strings.Repeat("x", size), writeErr: io.ErrClosedPipe},
	} {
		te := makeTestEnv(t, "foo/bar")
		populate(t, te, 1, size, 1)
		te.store.localStore = &streamBlobStore{BlobStore: te.store.localStore, reader: io.NopCloser(strings.NewReader(tc.body))}
		w := copyErrorRecorder{httptest.NewRecorder(), tc.writeErr}
		var err error
		var aborted any
		func() {
			defer func() { aborted = recover() }()
			err = te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), te.inRemote[0].Digest)
		}()
		if tc.body == "" {
			if aborted != nil || !errors.Is(err, io.EOF) || len(w.Header()) != 0 {
				t.Fatalf("before first write: panic=%v error=%v headers=%v", aborted, err, w.Header())
			}
		} else if aborted != http.ErrAbortHandler || w.Body.String() != tc.body {
			t.Fatalf("after first write: panic=%v body=%q", aborted, w.Body.String())
		}
	}
}

type timeoutBlobStore struct {
	distribution.BlobStore
	writer *timeoutBlobWriter
}

func (s timeoutBlobStore) Create(ctx context.Context, _ ...distribution.BlobCreateOption) (distribution.BlobWriter, error) {
	s.writer.ctx = ctx
	return s.writer, nil
}

type timeoutBlobWriter struct {
	distribution.BlobWriter
	ctx      context.Context
	canceled bool
}

func (w *timeoutBlobWriter) ReadFrom(io.Reader) (int64, error) {
	<-w.ctx.Done()
	return 0, w.ctx.Err()
}

func (w *timeoutBlobWriter) Cancel(ctx context.Context) error {
	_, bounded := ctx.Deadline()
	w.canceled = bounded && ctx.Err() == nil
	return nil
}

func TestProxyStoreTimeoutCleanup(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	populate(t, te, 1, 64, 1)
	writer := &timeoutBlobWriter{}
	te.store.localStore = timeoutBlobStore{te.store.localStore, writer}
	synctest.Test(t, func(t *testing.T) {
		err := te.store.ServeBlob(te.ctx, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), te.inRemote[0].Digest)
		if !errors.Is(err, context.DeadlineExceeded) || !writer.canceled {
			t.Fatalf("download error = %v, canceled with live deadline = %v", err, writer.canceled)
		}
	})
}

func TestProxyStoreBlobHeaders(t *testing.T) {
	openErr := errors.New("cannot open upstream blob")
	for _, tc := range []struct {
		name    string
		content string
		openErr error
		wantErr error
	}{
		{name: "open fails", content: "blob", openErr: openErr, wantErr: openErr},
		{name: "first read fails", content: "blob", wantErr: io.EOF},
		{name: "empty blob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := makeTestEnv(t, "foo/bar")
			remote := te.store.remoteStore
			desc, err := remote.Put(te.ctx, "application/octet-stream", []byte(tc.content))
			if err != nil {
				t.Fatal(err)
			}
			te.store.remoteStore = &streamBlobStore{BlobStore: remote, reader: http.NoBody, openErr: tc.openErr}

			w := httptest.NewRecorder()
			w.Header().Set("ETag", `"original"`)
			before := w.Header().Clone()
			err = te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), desc.Digest)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ServeBlob error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if !reflect.DeepEqual(w.Header(), before) {
					t.Errorf("failed transfer changed headers from %v to %v", before, w.Header())
				}
				return
			}
			if (*te.LocalStats())["open"] != 0 {
				t.Fatal("reopened an empty blob")
			}
			if w.Header().Get("Content-Length") != "0" || w.Header().Get("Docker-Content-Digest") != desc.Digest.String() {
				t.Errorf("unexpected empty blob headers: %v", w.Header())
			}
		})
	}
}

func TestProxyStoreColdHead(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	populate(t, te, 1, 64, 1)
	dgst := te.inRemote[0].Digest
	w := httptest.NewRecorder()
	if err := te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodHead, "/", nil), dgst); err != nil {
		t.Fatal(err)
	}
	if w.Header().Get("Content-Length") != "64" || w.Header().Get("Docker-Content-Digest") != dgst.String() || w.Body.Len() != 0 {
		t.Fatalf("HEAD returned %d bytes and headers %v", w.Body.Len(), w.Header())
	}
	if _, err := te.store.localStore.Stat(te.ctx, dgst); err != nil || (*te.LocalStats())["open"] != 0 {
		t.Fatalf("expected a cached blob without readback: %v, stats %v", err, *te.LocalStats())
	}
}

func TestProxyStoreWaitForVerification(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelRequest int // 1 or 2, zero leaves both connected
		mismatch      bool
	}{
		{name: "verified"},
		{name: "initiator disconnected", cancelRequest: 1},
		{name: "waiter disconnected", cancelRequest: 2},
		{name: "verification failed", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			te := makeTestEnv(t, "foo/bar")
			data := []byte("verified")
			remote := te.store.remoteStore
			desc, err := remote.Put(te.ctx, "", data)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				reader, writer := io.Pipe()
				defer writer.Close()
				stream := &streamBlobStore{BlobStore: remote, reader: reader}
				te.store.remoteStore = stream
				ctxs := [2]context.Context{te.ctx, te.ctx}
				var cancel context.CancelFunc
				if tc.cancelRequest != 0 {
					ctxs[tc.cancelRequest-1], cancel = context.WithCancel(te.ctx)
					defer cancel()
				}
				responses := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
				var errs [2]error
				serve := func(i int) {
					ctx := ctxs[i]
					errs[i] = te.store.ServeBlob(ctx, responses[i], httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil), desc.Digest)
				}
				before := proxyMetrics.blobMetrics
				go serve(0)
				if _, err := writer.Write(data[:4]); err != nil {
					t.Fatal(err)
				}
				go serve(1)
				synctest.Wait()
				for _, w := range responses {
					if w.Body.Len() != 0 || len(w.Header()) != 0 {
						t.Fatal("response started before verification")
					}
				}
				if cancel != nil {
					cancel()
					synctest.Wait()
				}
				tail := data[4:]
				if tc.mismatch {
					tail = []byte("xxxx")
				}
				if _, err := writer.Write(tail); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if stream.opens != 1 {
					t.Fatalf("opened upstream %d times", stream.opens)
				}
				after := proxyMetrics.blobMetrics
				if after.Requests-before.Requests != (after.Hits-before.Hits)+(after.Misses-before.Misses) {
					t.Errorf("request count differs from hits plus misses: before=%+v after=%+v", before, after)
				}
				if sent := responses[0].Body.Len() + responses[1].Body.Len(); after.BytesPushed-before.BytesPushed != uint64(sent) {
					t.Errorf("counted %d bytes pushed, sent %d", after.BytesPushed-before.BytesPushed, sent)
				}
				for i, ctx := range ctxs {
					w := responses[i]
					switch {
					case tc.mismatch:
						if _, ok := errors.AsType[distribution.ErrBlobInvalidDigest](errs[i]); !ok {
							t.Fatalf("request %d: expected digest error, got %v", i, errs[i])
						}
					case ctx.Err() != nil:
						if !errors.Is(errs[i], context.Canceled) {
							t.Fatalf("request %d: expected cancellation, got %v", i, errs[i])
						}
					default:
						if errs[i] != nil || !bytes.Equal(w.Body.Bytes(), data) {
							t.Fatalf("request %d: body %q, error %v", i, w.Body.Bytes(), errs[i])
						}
						continue
					}
					if w.Body.Len() != 0 || len(w.Header()) != 0 {
						t.Fatal("failed request sent a blob response")
					}
				}
			})
			if tc.mismatch {
				if _, err := te.store.localStore.Stat(te.ctx, desc.Digest); !errors.Is(err, distribution.ErrBlobUnknown) {
					t.Fatalf("expected cache miss, got %v", err)
				}
				te.store.remoteStore = remote
				w := httptest.NewRecorder()
				if err := te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), desc.Digest); err != nil || !bytes.Equal(w.Body.Bytes(), data) {
					t.Fatalf("retry: body %q, error %v", w.Body.Bytes(), err)
				}
			}
		})
	}
}

func TestProxyStoreServeHighConcurrency(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	blobSize := 200
	blobCount := 10
	numUnique := 1
	populate(t, te, blobCount, blobSize, numUnique)

	numClients := 16
	testProxyStoreServe(t, te, numClients)
}

func TestProxyStoreServeMany(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	blobSize := 200
	blobCount := 10
	numUnique := 4
	populate(t, te, blobCount, blobSize, numUnique)

	numClients := 4
	testProxyStoreServe(t, te, numClients)
}

// todo(richardscothern): blobCount must be smaller than num clients
func TestProxyStoreServeBig(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	blobSize := 2 * 1024 * 1024
	blobCount := 4
	numUnique := 2
	populate(t, te, blobCount, blobSize, numUnique)

	numClients := 4
	testProxyStoreServe(t, te, numClients)
}

func TestProxyStoreServeMetrics(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	blobSize := 200
	blobCount := 10
	numUnique := 10
	populate(t, te, blobCount, blobSize, numUnique)

	numClients := 1
	proxyMetrics = &proxyMetricsCollector{}
	testProxyStoreServe(t, te, numClients)

	expected := &proxyMetricsCollector{
		blobMetrics: Metrics{
			Requests:    uint64(blobCount*numClients + blobCount),
			Hits:        uint64(blobCount),
			Misses:      uint64(blobCount),
			BytesPushed: uint64(blobSize*blobCount*numClients + blobSize*blobCount),
			BytesPulled: uint64(blobSize * blobCount),
		},
	}

	if proxyMetrics.blobMetrics.Requests != expected.blobMetrics.Requests {
		t.Errorf("Expected blobMetrics.Requests %d but got %d", expected.blobMetrics.Requests, proxyMetrics.blobMetrics.Requests)
	}
	if proxyMetrics.blobMetrics.Hits != expected.blobMetrics.Hits {
		t.Errorf("Expected blobMetrics.Hits %d but got %d", expected.blobMetrics.Hits, proxyMetrics.blobMetrics.Hits)
	}
	if proxyMetrics.blobMetrics.Misses != expected.blobMetrics.Misses {
		t.Errorf("Expected blobMetrics.Misses %d but got %d", expected.blobMetrics.Misses, proxyMetrics.blobMetrics.Misses)
	}
	if proxyMetrics.blobMetrics.BytesPushed != expected.blobMetrics.BytesPushed {
		t.Errorf("Expected blobMetrics.BytesPushed %d but got %d", expected.blobMetrics.BytesPushed, proxyMetrics.blobMetrics.BytesPushed)
	}
	if proxyMetrics.blobMetrics.BytesPulled != expected.blobMetrics.BytesPulled {
		t.Errorf("Expected blobMetrics.BytesPulled %d but got %d", expected.blobMetrics.BytesPulled, proxyMetrics.blobMetrics.BytesPulled)
	}
}

func TestProxyStoreServeMetricsConcurrent(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")

	blobSize := 200
	blobCount := 10
	numUnique := 10
	populate(t, te, blobCount, blobSize, numUnique)

	numClients := 4
	proxyMetrics = &proxyMetricsCollector{}
	testProxyStoreServe(t, te, numClients)

	expected := &proxyMetricsCollector{
		blobMetrics: Metrics{
			Requests:    uint64(blobCount*numClients + blobCount),
			Hits:        uint64(blobCount),
			Misses:      uint64(blobCount),
			BytesPushed: uint64(blobSize*blobCount*numClients + blobSize*blobCount),
			BytesPulled: uint64(blobSize * blobCount),
		},
	}

	if proxyMetrics.blobMetrics.Requests != expected.blobMetrics.Requests {
		t.Errorf("Expected blobMetrics.Requests %d but got %d", expected.blobMetrics.Requests, proxyMetrics.blobMetrics.Requests)
	}
	if proxyMetrics.blobMetrics.Hits+proxyMetrics.blobMetrics.Misses != expected.blobMetrics.Requests {
		t.Errorf("Expected blobMetrics.Hits + blobMetrics.Misses %d but got %d", expected.blobMetrics.Requests, proxyMetrics.blobMetrics.Hits+proxyMetrics.blobMetrics.Misses)
	}
	if proxyMetrics.blobMetrics.Hits < expected.blobMetrics.Hits {
		t.Errorf("Expect blobMetrics.Hits %d to be >= %d", proxyMetrics.blobMetrics.Hits, expected.blobMetrics.Hits)
	}
	if proxyMetrics.blobMetrics.Misses < expected.blobMetrics.Misses {
		t.Errorf("Expect blobMetrics.Misses %d to be >= %d", proxyMetrics.blobMetrics.Misses, expected.blobMetrics.Misses)
	}
	if proxyMetrics.blobMetrics.BytesPushed != expected.blobMetrics.BytesPushed {
		t.Errorf("Expected blobMetrics.BytesPushed %d but got %d", expected.blobMetrics.BytesPushed, proxyMetrics.blobMetrics.BytesPushed)
	}
	if proxyMetrics.blobMetrics.BytesPulled < expected.blobMetrics.BytesPulled {
		t.Errorf("Expect blobMetrics.BytesPulled %d to be >= %d", proxyMetrics.blobMetrics.BytesPulled, expected.blobMetrics.BytesPulled)
	}
	if proxyMetrics.blobMetrics.BytesPulled > expected.blobMetrics.BytesPushed-expected.blobMetrics.BytesPulled {
		t.Errorf("Expect blobMetrics.BytesPulled %d to be <= %d", proxyMetrics.blobMetrics.BytesPulled, expected.blobMetrics.BytesPushed-expected.blobMetrics.BytesPulled)
	}
}

// testProxyStoreServe will create clients to consume all blobs
// populated in the truth store
func testProxyStoreServe(t *testing.T, te *testEnv, numClients int) {
	localStats := te.LocalStats()
	remoteStats := te.RemoteStats()

	var wg sync.WaitGroup
	var descHitMap = map[digest.Digest]bool{}
	var hitLock sync.Mutex

	for _, remoteBlob := range te.inRemote {
		descHitMap[remoteBlob.Digest] = true
	}

	for range numClients {
		// Serveblob - pulls through blobs
		wg.Go(func() {
			for _, remoteBlob := range te.inRemote {
				w := httptest.NewRecorder()
				r, err := http.NewRequest(http.MethodGet, "", nil)
				if err != nil {
					t.Error(err)
					return
				}

				err = te.store.ServeBlob(te.ctx, w, r, remoteBlob.Digest)
				if err != nil {
					t.Error(err)
					return
				}

				resp := w.Result()
				bodyBytes, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Error(err)
					return
				}
				localDigest := digest.FromBytes(bodyBytes)
				if localDigest != remoteBlob.Digest {
					t.Errorf("Mismatching blob fetch from proxy")
					return
				}
				if resp.Header.Get("Docker-Content-Digest") != localDigest.String() {
					t.Errorf("Mismatching digest in response header")
					return
				}

				desc, err := te.store.localStore.Stat(te.ctx, remoteBlob.Digest)
				if err != nil {
					continue
				}

				hitLock.Lock()
				delete(descHitMap, desc.Digest)
				hitLock.Unlock()
			}
		})
	}

	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}

	if len(descHitMap) > 0 {
		t.Errorf("Expected hit cache at least once, but it turns out that no caches was hit")
		t.FailNow()
	}

	sbsMu.Lock()
	creates := (*localStats)["create"]
	remoteStatCount := (*remoteStats)["stat"]
	remoteOpenCount := (*remoteStats)["open"]
	sbsMu.Unlock()
	if creates != te.numUnique || remoteOpenCount != te.numUnique {
		t.Fatalf("got %d cache writers and %d upstream opens for %d unique blobs", creates, remoteOpenCount, te.numUnique)
	}

	// Serveblob - blobs come from local
	for _, dr := range te.inRemote {
		w := httptest.NewRecorder()
		r, err := http.NewRequest(http.MethodGet, "", nil)
		if err != nil {
			t.Fatal(err)
		}

		err = te.store.ServeBlob(te.ctx, w, r, dr.Digest)
		if err != nil {
			t.Fatal(err)
		}

		dl := digest.FromBytes(w.Body.Bytes())
		if dl != dr.Digest {
			t.Errorf("Mismatching blob fetch from proxy")
		}
	}

	remoteStats = te.RemoteStats()

	// Ensure remote unchanged
	sbsMu.Lock()
	defer sbsMu.Unlock()
	if (*remoteStats)["stat"] != remoteStatCount || (*remoteStats)["open"] != remoteOpenCount {
		t.Fatalf("unexpected remote stats: %#v", remoteStats)
	}
}

// readerFromRecorder fails the test if a copy selects ReadFrom.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
	t *testing.T
}

func (w readerFromRecorder) ReadFrom(r io.Reader) (int64, error) {
	w.t.Error("ServeBlob used ReadFrom; wrappers such as promhttp send 200 before the first byte")
	return io.Copy(w.ResponseRecorder, r)
}

func TestProxyStoreServeUsesWrite(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	populate(t, te, 1, 10, 1)
	dgst := te.inRemote[0].Digest
	w := readerFromRecorder{httptest.NewRecorder(), t}
	if err := te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), dgst); err != nil {
		t.Fatal(err)
	}
	if w.Body.Len() != 10 {
		t.Errorf("body length = %d, want 10", w.Body.Len())
	}
}

func TestProxyStoreMissingLocalBlobFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deleteEnabled bool
	}{
		{name: "delete enabled", deleteEnabled: true},
		{name: "delete disabled", deleteEnabled: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			nameRef, err := reference.WithName("foo/bar")
			if err != nil {
				t.Fatalf("parse repository name: %v", err)
			}

			localDriver, err := filesystem.FromParameters(map[string]any{
				"rootdirectory": t.TempDir(),
			})
			if err != nil {
				t.Fatalf("create local driver: %v", err)
			}
			opts := []storage.RegistryOption{
				storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)),
				storage.DisableDigestResumption,
			}
			if tc.deleteEnabled {
				opts = append(opts, storage.EnableDelete)
			}
			localRegistry, err := storage.NewRegistry(ctx, localDriver, opts...)
			if err != nil {
				t.Fatalf("create local registry: %v", err)
			}
			localRepo, err := localRegistry.Repository(ctx, nameRef)
			if err != nil {
				t.Fatalf("local repository: %v", err)
			}

			remoteDriver := inmemory.New()
			remoteRegistry, err := storage.NewRegistry(ctx, remoteDriver)
			if err != nil {
				t.Fatalf("create remote registry: %v", err)
			}
			remoteRepo, err := remoteRegistry.Repository(ctx, nameRef)
			if err != nil {
				t.Fatalf("remote repository: %v", err)
			}

			payload := []byte("recoverable-blob-payload")
			desc, err := remoteRepo.Blobs(ctx).Put(ctx, "application/octet-stream", payload)
			if err != nil {
				t.Fatalf("seed remote blob: %v", err)
			}

			remoteStats := make(map[string]int)
			store := proxyBlobStore{
				downloads:         &sync.Map{},
				localStore:        localRepo.Blobs(ctx),
				remoteStore:       statsBlobStore{stats: remoteStats, blobs: remoteRepo.Blobs(ctx)},
				cacheWriteTimeout: time.Minute,
				repositoryName:    nameRef,
				authChallenger:    &mockChallenger{},
			}

			cold := httptest.NewRecorder()
			if err := store.ServeBlob(ctx, cold, httptest.NewRequest(http.MethodGet, "/", nil), desc.Digest); err != nil {
				t.Fatalf("cold ServeBlob: %v", err)
			}
			if !bytes.Equal(cold.Body.Bytes(), payload) {
				t.Fatalf("cold body = %q, want %q", cold.Body.Bytes(), payload)
			}

			// Simulate underlying blob data disappearing while descriptor cache stays warm.
			if err := storage.NewVacuum(ctx, localDriver).RemoveBlob(desc.Digest.String()); err != nil {
				t.Fatalf("remove local blob data: %v", err)
			}

			proxyMetrics = &proxyMetricsCollector{}
			warm := httptest.NewRecorder()
			if err := store.ServeBlob(ctx, warm, httptest.NewRequest(http.MethodGet, "/", nil), desc.Digest); err != nil {
				t.Fatalf("fallback ServeBlob: %v", err)
			}
			if warm.Code != http.StatusOK || !bytes.Equal(warm.Body.Bytes(), payload) {
				t.Fatalf("fallback response status=%d body=%q, want 200 %q", warm.Code, warm.Body.Bytes(), payload)
			}
			if proxyMetrics.blobMetrics.Hits != 0 || proxyMetrics.blobMetrics.Misses != 1 {
				t.Fatalf("unexpected fallback metrics: %+v", proxyMetrics.blobMetrics)
			}
			if proxyMetrics.blobMetrics.BytesPushed != uint64(len(payload)) {
				t.Fatalf("BytesPushed = %d, want %d", proxyMetrics.blobMetrics.BytesPushed, len(payload))
			}
			sbsMu.Lock()
			opens := remoteStats["open"]
			sbsMu.Unlock()
			if opens != 2 {
				t.Fatalf("remote opens = %d, want 2", opens)
			}
		})
	}
}
