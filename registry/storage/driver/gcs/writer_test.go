package gcs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/storage"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"google.golang.org/api/option"
)

const buffered = "buffered bytes"

// resumeWriter resumes an upload whose last bytes are still buffered in its
// session object, and counts the requests that write to GCS.
func resumeWriter(t *testing.T) (w storagedriver.FileWriter, writes *atomic.Int32) {
	t.Helper()
	writes = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			writes.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"bucket":"test","name":"upload"}`)
		case strings.HasPrefix(r.URL.Path, "/storage/v1/b/test/o/") && r.URL.Query().Get("alt") != "media":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"bucket":"test","name":"upload","contentType":"`+uploadSessionContentType+`",`+
				`"metadata":{"Session-URI":"https://example.com/session","Offset":"262144"}}`)
		default:
			w.Header().Set("Content-Type", uploadSessionContentType)
			_, _ = io.WriteString(w, buffered)
		}
	}))
	t.Cleanup(server.Close)
	client, err := storage.NewClient(t.Context(), option.WithEndpoint(server.URL+"/storage/v1/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })

	d := &driver{bucket: client.Bucket("test"), client: server.Client(), chunkSize: minChunkSize}
	w, err = d.Writer(t.Context(), "/upload", true)
	if err != nil {
		t.Fatal(err)
	}
	return w, writes
}

// Closing a resumed writer that was not written to must leave the upload
// session alone. A status request does this, and would otherwise put back the
// state it read over that of a PATCH accepted in the meantime.
func TestCloseResumedWriterWithoutWrites(t *testing.T) {
	w, writes := resumeWriter(t)
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if n := writes.Load(); n != 0 {
		t.Errorf("Close sent %d write requests", n)
	}
	if want := int64(minChunkSize + len(buffered)); w.Size() != want {
		t.Errorf("Size: got %d, want %d", w.Size(), want)
	}
}

// Bytes too few for a chunk are only stored by Close.
func TestCloseResumedWriterStoresBufferedWrites(t *testing.T) {
	w, writes := resumeWriter(t)
	if _, err := w.Write([]byte("more")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if writes.Load() == 0 {
		t.Error("Close did not store the bytes written")
	}
}
