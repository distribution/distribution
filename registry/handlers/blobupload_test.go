package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
)

func BenchmarkBlobUploadPatch(b *testing.B) {
	output := logrus.StandardLogger().Out
	logrus.SetOutput(io.Discard)
	b.Cleanup(func() { logrus.SetOutput(output) })

	config := &configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{"rootdirectory": b.TempDir()},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Secret = "benchmark-upload-secret"
	app := NewApp(context.Background(), config)
	b.Cleanup(app.cancel)
	payload := []byte{1, 2, 3}

	b.ReportAllocs()
	b.ResetTimer()
	b.StopTimer()
	for range b.N {
		post := httptest.NewRecorder()
		app.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "http://registry/v2/bench/upload/blobs/uploads/", nil))
		if post.Code != http.StatusAccepted {
			b.Fatalf("POST: %d: %s", post.Code, post.Body.String())
		}

		req := httptest.NewRequest(http.MethodPatch, post.Header().Get("Location"), bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/octet-stream")
		patch := httptest.NewRecorder()
		b.StartTimer()
		app.ServeHTTP(patch, req)
		b.StopTimer()
		if patch.Code != http.StatusAccepted {
			b.Fatalf("PATCH: %d: %s", patch.Code, patch.Body.String())
		}

		cancel := httptest.NewRecorder()
		app.ServeHTTP(cancel, httptest.NewRequest(http.MethodDelete, patch.Header().Get("Location"), nil))
		if cancel.Code != http.StatusNoContent {
			b.Fatalf("DELETE: %d: %s", cancel.Code, cancel.Body.String())
		}
	}
}

func newUploadTestApp(t *testing.T, root string) *App {
	t.Helper()
	config := &configuration.Configuration{
		Storage: configuration.Storage{
			"filesystem": configuration.Parameters{"rootdirectory": root},
			"maintenance": configuration.Parameters{"uploadpurging": map[any]any{
				"enabled": false,
			}},
		},
	}
	config.HTTP.Secret = "upload-race-secret"
	app := NewApp(context.Background(), config)
	t.Cleanup(app.cancel)
	return app
}

func serveUpload(app *App, method, target string, body []byte) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	app.ServeHTTP(w, httptest.NewRequest(method, target, bytes.NewReader(body)))
	return w
}

// commitURL adds the digest to an upload location.
func commitURL(t *testing.T, location string, dgst digest.Digest) string {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("digest", dgst.String())
	u.RawQuery = q.Encode()
	return u.String()
}

// signalReader closes started when it is first read.
type signalReader struct {
	io.Reader
	once    sync.Once
	started chan struct{}
}

func (r *signalReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	return r.Reader.Read(p)
}

// holdPatch starts a PATCH and returns once the registry has resumed the
// upload and is waiting for the body. The returned function sends the body.
func holdPatch(app *App, location string) func(body []byte) *httptest.ResponseRecorder {
	pr, pw := io.Pipe()
	body := &signalReader{Reader: pr, started: make(chan struct{})}
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pr.Close()
		app.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, location, body))
	}()
	select {
	case <-body.started:
	case <-done: // rejected without reading the body
	}
	return func(p []byte) *httptest.ResponseRecorder {
		_, _ = pw.Write(p)
		pw.Close()
		<-done
		return w
	}
}

// Two PATCH requests sent with the same upload state both pass the offset
// check. Whatever they leave in the upload, it must not be published under a
// digest it does not have (GHSA-698c-72xm-mm4w).
func TestConcurrentPatchCannotForgeBlob(t *testing.T) {
	genuine := bytes.Repeat([]byte("genuine "), 8*1024)
	forgedPrefix := bytes.Repeat([]byte("forged! "), 2*1024)
	dgst := digest.FromBytes(genuine)

	for _, replicas := range []int{1, 2} {
		t.Run(map[int]string{1: "one instance", 2: "two replicas"}[replicas], func(t *testing.T) {
			root := t.TempDir()
			app := newUploadTestApp(t, root)
			other := app
			if replicas == 2 {
				other = newUploadTestApp(t, root)
			}

			location := serveUpload(app, http.MethodPost, "/v2/attacker/scratch/blobs/uploads/", nil).Header().Get("Location")
			first, second := holdPatch(app, location), holdPatch(other, location)
			patched := first(genuine)
			if patched.Code != http.StatusAccepted {
				t.Fatalf("first PATCH: %d: %s", patched.Code, patched.Body)
			}
			second(forgedPrefix)
			if w := serveUpload(app, http.MethodPut, commitURL(t, patched.Header().Get("Location"), dgst), nil); w.Code != http.StatusBadRequest {
				t.Errorf("committing forged content: got %d, want 400: %s", w.Code, w.Body)
			}

			location = serveUpload(app, http.MethodPost, "/v2/victim/app/blobs/uploads/", nil).Header().Get("Location")
			if w := serveUpload(app, http.MethodPut, commitURL(t, location, dgst), genuine); w.Code != http.StatusCreated {
				t.Fatalf("pushing the genuine blob: %d: %s", w.Code, w.Body)
			}
			w := serveUpload(app, http.MethodGet, "/v2/victim/app/blobs/"+dgst.String(), nil)
			if w.Code != http.StatusOK || digest.FromBytes(w.Body.Bytes()) != dgst {
				t.Fatalf("GET %s: %d with content %s", dgst, w.Code, digest.FromBytes(w.Body.Bytes()))
			}
		})
	}
}
