package s3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A request that is cancelled while S3 assembles the parts must still abort
// the multipart upload: the writer counts as committed by then, so its caller
// cannot, and the parts are stored until somebody does.
func TestCommitAbortsUploadAfterDisconnect(t *testing.T) {
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	var aborted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Query().Has("uploads"):
			_, _ = io.WriteString(w, `<InitiateMultipartUploadResult><UploadId>id</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			w.Header().Set("ETag", `"etag"`)
		case r.Method == http.MethodPost:
			disconnect()
			<-r.Context().Done()
		case r.Method == http.MethodDelete:
			aborted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	d, err := New(t.Context(), DriverParameters{
		AccessKey:      "key",
		SecretKey:      "secret",
		Bucket:         "bucket",
		Region:         "us-east-1",
		RegionEndpoint: server.URL,
		ForcePathStyle: true,
		V4Auth:         true,
		ChunkSize:      minChunkSize,
		StorageClass:   noStorageClass,
	})
	if err != nil {
		t.Fatal(err)
	}
	fw, err := d.Writer(ctx, "/upload", false)
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	if _, err := fw.Write([]byte("content")); err != nil {
		t.Fatal(err)
	}
	if err := fw.Commit(ctx); err == nil {
		t.Fatal("Commit succeeded after the request was cancelled")
	}
	if !aborted.Load() {
		t.Error("the multipart upload was not aborted")
	}
}
