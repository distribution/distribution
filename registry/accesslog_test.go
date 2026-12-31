package registry

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	gorhandlers "github.com/gorilla/handlers"
)

var logTimestamp = regexp.MustCompile(`\[[^]]*\]`)

// TestAccessLogMatchesGorilla compares accessLogHandler with
// CombinedLoggingHandler on the Write path, where Gorilla counts correctly.
func TestAccessLogMatchesGorilla(t *testing.T) {
	for _, tc := range []struct {
		name, target, referer, userAgent, remoteAddr string
		status                                       int
	}{
		{"plain", "/v2/", "", "docker/28.0", "192.0.2.1:1234", http.StatusOK},
		{"status", "/v2/x/blobs/sha256:00", "", "", "192.0.2.1:1234", http.StatusNotFound},
		{"userinfo", "http://alice@example.com/v2/", "", "", "192.0.2.1:1234", http.StatusOK},
		{"ipv6", "/v2/", "", "", "[2001:db8::1]:443", http.StatusOK},
		{"no port", "/v2/", "", "", "192.0.2.1", http.StatusOK},
		{"ASCII escaping", "/v2/", `a"b`, `c\d`, "192.0.2.1:1234", http.StatusOK},
		{"escaping", "/v2/%22", "a\"b\\c\td\x7fe\x01\xff", "ü   \U0001F600 \x7f\\x7f", "192.0.2.1:1234", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("hello"))
			})
			logLine := func(wrap func(io.Writer, http.Handler) http.Handler) string {
				req := httptest.NewRequest(http.MethodGet, tc.target, nil)
				req.RemoteAddr = tc.remoteAddr
				req.Header.Set("Referer", tc.referer)
				req.Header.Set("User-Agent", tc.userAgent)
				var out bytes.Buffer
				wrap(&out, h).ServeHTTP(httptest.NewRecorder(), req)
				// The handlers take their own timestamps.
				return logTimestamp.ReplaceAllString(out.String(), "[ts]")
			}
			got, want := logLine(func(out io.Writer, h http.Handler) http.Handler {
				return accessLogHandler(out, h, false)
			}), logLine(gorhandlers.CombinedLoggingHandler)
			if want == "" || got != want {
				t.Errorf("log line mismatch\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestAccessLogLimitsRequestFields(t *testing.T) {
	// The byte limit falls inside a multibyte character.
	prefix := strings.Repeat("a", 252)
	value := prefix + "ü-end"
	req := httptest.NewRequest(http.MethodGet, "/v2/", nil)
	req.Header.Set("Referer", value)
	req.Header.Set("User-Agent", value)
	req.RequestURI = "/" + value
	var out bytes.Buffer
	accessLogHandler(&out, http.NotFoundHandler(), false).ServeHTTP(httptest.NewRecorder(), req)
	if strings.Count(out.String(), prefix+"...") != 3 {
		t.Errorf("unexpected access log: %q", out.String())
	}
}

func TestAccessLogEscapesUsername(t *testing.T) {
	for _, tc := range []struct {
		name, userinfo, want string
	}{
		{name: "control characters", userinfo: "a%0D%0A%1B%09b", want: `a\r\n\x1b\tb`},
		{name: "space", userinfo: "a%20b", want: `a\x20b`},
		{name: "literal escape", userinfo: "a%5Cx20b", want: `a\\x20b`},
		{name: "empty", userinfo: "", want: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := "http://" + tc.userinfo + "@example.com/v2/"
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.RemoteAddr = "192.0.2.1:1234"
			var out bytes.Buffer
			h := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
			accessLogHandler(&out, h, false).ServeHTTP(httptest.NewRecorder(), req)

			got := logTimestamp.ReplaceAllString(out.String(), "[ts]")
			want := `192.0.2.1 - ` + tc.want + ` [ts] "GET ` + target + ` HTTP/1.1" 200 0 "" ""` + "\n"
			if got != want {
				t.Errorf("log line mismatch\n got: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestAccessLogRemovesMultipartFiles(t *testing.T) {
	const body = "--test\r\n" +
		`Content-Disposition: form-data; name="file"; filename="blob"` + "\r\n\r\nx\r\n--test--\r\n"
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	// Middleware passes a request copy. Only the copy gets the parsed form.
	copied := req.WithContext(t.Context())
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Force the one-byte upload onto disk.
		if err := r.ParseMultipartForm(0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.MultipartForm.RemoveAll() })
	})
	accessLogHandler(io.Discard, h, false).ServeHTTP(httptest.NewRecorder(), copied)
	f, _, err := copied.FormFile("file")
	if err == nil {
		f.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("opening temporary file after handler returned: got %v, want file removed", err)
	}
}

// readerFromRecorder records whether ReadFrom reached the underlying writer.
type readerFromRecorder struct {
	*httptest.ResponseRecorder
	readFromCalls int
}

func (r *readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.readFromCalls++
	return io.Copy(r.ResponseRecorder, src)
}

// TestAccessLogCountsReadFrom checks that bytes copied through io.ReaderFrom
// are logged and that ReadFrom is still delegated to the wrapped writer.
func TestAccessLogCountsReadFrom(t *testing.T) {
	const body = "0123456789"
	for _, tc := range []struct {
		name, prefix, body          string
		readErr                     error
		afterCopyStatus, wantStatus int
	}{
		{name: "read-from", body: body, wantStatus: http.StatusOK},
		{name: "mixed", prefix: "pre-", body: body, wantStatus: http.StatusOK},
		{name: "partial-error", body: body, readErr: io.ErrUnexpectedEOF, afterCopyStatus: http.StatusInternalServerError, wantStatus: http.StatusOK},
		{name: "error-before-bytes", readErr: io.ErrUnexpectedEOF, afterCopyStatus: http.StatusInternalServerError, wantStatus: http.StatusInternalServerError},
		{name: "empty", afterCopyStatus: http.StatusNoContent, wantStatus: http.StatusNoContent},
		{name: "empty-after-write", prefix: "pre-", afterCopyStatus: http.StatusInternalServerError, wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.prefix != "" {
					_, _ = w.Write([]byte(tc.prefix))
				}
				var src io.Reader = strings.NewReader(tc.body)
				if tc.readErr != nil {
					src = io.MultiReader(src, iotest.ErrReader(tc.readErr))
				}
				// Hide WriteTo so io.Copy uses the writer's ReadFrom, as for *os.File.
				n, err := io.Copy(w, struct{ io.Reader }{src})
				if n != int64(len(tc.body)) || !errors.Is(err, tc.readErr) {
					t.Errorf("copy = %d, %v; want %d, %v", n, err, len(tc.body), tc.readErr)
				}
				if tc.afterCopyStatus != 0 {
					w.WriteHeader(tc.afterCopyStatus)
				}
			})
			var out bytes.Buffer
			rec := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
			accessLogHandler(&out, h, false).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/", nil))

			if rec.readFromCalls != 1 {
				t.Errorf("ReadFrom calls = %d, want 1", rec.readFromCalls)
			}
			wantBody := tc.prefix + tc.body
			if rec.Code != tc.wantStatus || rec.Body.String() != wantBody {
				t.Errorf("response = %d %q, want %d %q", rec.Code, rec.Body.String(), tc.wantStatus, wantBody)
			}
			want := fmt.Sprintf(`" %d %d "`, tc.wantStatus, len(wantBody))
			if !strings.Contains(out.String(), want) {
				t.Errorf("log line does not contain %q: %q", want, out.String())
			}
		})
	}
}

// TestAccessLogStatusMatchesClient checks, against a net/http server, that the
// access log shows the status that the client received. It also checks that
// flushing before WriteHeader commits a 200 response.
func TestAccessLogStatusMatchesClient(t *testing.T) {
	// The pipe buffers each log line, so the handler's write does not wait for
	// the test, which reads the line after the response.
	logReader, logWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer logReader.Close()
	defer logWriter.Close()
	srv := httptest.NewServer(accessLogHandler(logWriter, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("flush") {
		case "flusher":
			w.(http.Flusher).Flush()
		case "controller":
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
		}
		status, _ := strconv.Atoi(r.URL.Path[1:])
		w.WriteHeader(status)
	}), false))
	defer srv.Close()

	logs := bufio.NewReader(logReader)
	paths := []string{"/503?flush=flusher", "/503?flush=controller"}
	for status := 100; status < 600; status++ {
		paths = append(paths, fmt.Sprintf("/%d", status))
	}
	for _, path := range paths {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Request.URL.Query().Has("flush") && resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: client received %d after flush, want 200", path, resp.StatusCode)
		}
		line, err := logs.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		var logged int
		_, afterRequest, _ := strings.Cut(line, `HTTP/1.1" `)
		_, _ = fmt.Sscan(afterRequest, &logged)
		if logged != resp.StatusCode {
			t.Errorf("GET %s: access log shows status %d, client received %d", path, logged, resp.StatusCode)
		}
	}
}
