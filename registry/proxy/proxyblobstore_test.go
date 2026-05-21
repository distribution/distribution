package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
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
		repositoryName: nameRef,
		remoteStore:    truthBlobs,
		localStore:     localBlobs,
		scheduler:      s,
		authChallenger: &mockChallenger{},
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
			te.store.cacheWriteTimeout = 5 * time.Minute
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

type emptyRemoteBlobStore struct {
	distribution.BlobStore
	openErr error
}

func (s emptyRemoteBlobStore) Open(context.Context, digest.Digest) (io.ReadSeekCloser, error) {
	if s.openErr != nil {
		return nil, s.openErr
	}
	return os.Open(os.DevNull)
}

func TestProxyStoreInflightBlobHeaders(t *testing.T) {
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
			te.store.remoteStore = emptyRemoteBlobStore{BlobStore: remote, openErr: tc.openErr}
			mu.Lock()
			inflight[desc.Digest] = struct{}{}
			mu.Unlock()
			t.Cleanup(func() {
				mu.Lock()
				delete(inflight, desc.Digest)
				mu.Unlock()
			})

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
			if w.Header().Get("Content-Length") != "0" || w.Header().Get("Docker-Content-Digest") != desc.Digest.String() {
				t.Errorf("unexpected empty blob headers: %v", w.Header())
			}
		})
	}
}

func TestProxyStoreCacheWriteErrorPreservesBlobHeaders(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	populate(t, te, 1, 10, 1)
	dgst := te.inRemote[0].Digest
	w := httptest.NewRecorder()
	reader, cache := io.Pipe()
	reader.Close()
	defer cache.Close()

	_, err := te.store.copyContent(te.ctx, dgst, io.MultiWriter(w, cache), w.Header())
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("copyContent error = %v, want cache write failure", err)
	}
	resp := w.Result()
	defer resp.Body.Close()
	if digest.FromBytes(w.Body.Bytes()) != dgst || resp.Header.Get("Docker-Content-Digest") != dgst.String() {
		t.Fatal("client did not receive the blob and its digest before the cache write failed")
	}
	if !reflect.DeepEqual(w.Header(), resp.Header) {
		t.Errorf("cache write failure changed committed headers from %v to %v", resp.Header, w.Header())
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

	remoteBlobCount := len(te.inRemote)
	sbsMu.Lock()
	if (*localStats)["stat"] != remoteBlobCount*numClients*2 && (*localStats)["create"] != te.numUnique {
		sbsMu.Unlock()
		t.Fatal("Expected: stat:", remoteBlobCount*numClients, "create:", remoteBlobCount, "Got: stat:", (*localStats)["stat"], "create:", (*localStats)["create"])
	}
	sbsMu.Unlock()

	// Wait for any async storage goroutines to finish
	time.Sleep(3 * time.Second)

	sbsMu.Lock()
	remoteStatCount := (*remoteStats)["stat"]
	remoteOpenCount := (*remoteStats)["open"]
	sbsMu.Unlock()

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
	if (*remoteStats)["stat"] != remoteStatCount && (*remoteStats)["open"] != remoteOpenCount {
		t.Fatalf("unexpected remote stats: %#v", remoteStats)
	}
}

// readerFromRecorder fails the test if a copy selects ReadFrom.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
	t *testing.T
}

func (w readerFromRecorder) ReadFrom(r io.Reader) (int64, error) {
	w.t.Error("copyContent used ReadFrom; wrappers such as promhttp send 200 before the first byte")
	return io.Copy(w.ResponseRecorder, r)
}

func TestProxyStoreServeInflightUsesWrite(t *testing.T) {
	te := makeTestEnv(t, "foo/bar")
	populate(t, te, 1, 10, 1)
	dgst := te.inRemote[0].Digest
	mu.Lock()
	inflight[dgst] = struct{}{}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(inflight, dgst)
		mu.Unlock()
	})
	w := readerFromRecorder{httptest.NewRecorder(), t}
	if err := te.store.ServeBlob(te.ctx, w, httptest.NewRequest(http.MethodGet, "/", nil), dgst); err != nil {
		t.Fatal(err)
	}
	if w.Body.Len() != 10 {
		t.Errorf("body length = %d, want 10", w.Body.Len())
	}
}

// TestProxyStoreServeBlobTouchesScheduler asserts that a cache hit refreshes
// the scheduler entry so a hot blob does not expire on its first-pull TTL.
// We register a short TTL, hit ServeBlob repeatedly with gaps shorter than
// that TTL but whose sum exceeds it, and verify the expiry callback never
// fires within the observation window. Without the touch this would expire
// after the first TTL elapses.
func TestProxyStoreServeBlobTouchesScheduler(t *testing.T) {
	ctx := context.Background()

	nameRef, err := reference.WithName("touch/hot")
	if err != nil {
		t.Fatalf("WithName: %v", err)
	}

	drv := inmemory.New()
	reg, err := storage.NewRegistry(ctx, drv,
		storage.BlobDescriptorCacheProvider(memory.NewInMemoryBlobDescriptorCacheProvider(memory.UnlimitedSize)),
		storage.EnableRedirect, storage.DisableDigestResumption)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	repo, err := reg.Repository(ctx, nameRef)
	if err != nil {
		t.Fatalf("Repository: %v", err)
	}

	// Put a blob into the local store so serveLocal returns served=true.
	blob := []byte("touch-on-hit payload")
	desc, err := repo.Blobs(ctx).Put(ctx, "", blob)
	if err != nil {
		t.Fatalf("local Put: %v", err)
	}

	var fired int32
	var firedMu sync.Mutex
	s := scheduler.New(ctx, drv, "/scheduler-touch.json")
	s.OnBlobExpire(func(ref reference.Reference) error {
		firedMu.Lock()
		fired++
		firedMu.Unlock()
		return nil
	})
	if err := s.Start(); err != nil {
		t.Fatalf("scheduler Start: %v", err)
	}
	defer s.Stop()

	ttl := 100 * time.Millisecond
	pbs := &proxyBlobStore{
		repositoryName: nameRef,
		localStore:     repo.Blobs(ctx),
		remoteStore:    repo.Blobs(ctx), // unused on cache hits
		scheduler:      s,
		ttl:            &ttl,
		authChallenger: &mockChallenger{},
	}

	canonical, err := reference.WithDigest(nameRef, desc.Digest)
	if err != nil {
		t.Fatalf("WithDigest: %v", err)
	}
	if err := s.AddBlob(canonical, ttl); err != nil {
		t.Fatalf("seed AddBlob: %v", err)
	}

	// Three ServeBlob calls separated by 60 ms (each well under the 100 ms
	// TTL). Total elapsed time across all calls is 180 ms — without touch,
	// the entry would have expired around the 100 ms mark, firing the
	// callback at least once.
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		r, err := http.NewRequest("GET", "/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := pbs.ServeBlob(ctx, w, r, desc.Digest); err != nil {
			t.Fatalf("ServeBlob call %d: %v", i+1, err)
		}
		time.Sleep(60 * time.Millisecond)
	}

	firedMu.Lock()
	got := fired
	firedMu.Unlock()
	if got != 0 {
		t.Fatalf("expiry callback fired %d times during repeated cache hits; touch did not refresh the timer", got)
	}
}
