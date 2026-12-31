package registry

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/distribution/distribution/v3/internal/requestutil"
	"github.com/felixge/httpsnoop"
)

// accessLogHandler logs requests to out in Apache Combined Log Format, like
// gorilla/handlers.CombinedLoggingHandler. Gorilla counts response bytes only
// in Write and logs zero bytes for responses copied through io.ReaderFrom,
// which net/http uses for sendfile. httpsnoop.Wrap preserves ReadFrom while
// the hooks count bytes and track the first committed response status.
// With proxyHeaders set, the logged client address comes from the
// X-Forwarded-For or X-Real-Ip header. The request itself is left as is.
func accessLogHandler(out io.Writer, h http.Handler, proxyHeaders bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts, u, addr := time.Now(), *r.URL, r.RemoteAddr
		if proxyHeaders {
			addr = requestutil.RemoteAddr(r)
		}
		status, written := http.StatusOK, int64(0)
		var wroteHeader bool
		w = httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					next(code)
					// A 1xx status is interim: net/http sends it and another status
					// follows. The exception is 101 Switching Protocols, after which
					// net/http sends no further status. So 101 becomes the logged
					// status, and other 1xx statuses do not.
					if !wroteHeader && (code >= 200 || code == http.StatusSwitchingProtocols) {
						status, wroteHeader = code, true
					}
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(p []byte) (int, error) {
					n, err := next(p)
					written += int64(n)
					wroteHeader = true
					return n, err
				}
			},
			Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
				return func() {
					next()
					wroteHeader = true
				}
			},
			FlushError: func(next httpsnoop.FlushErrorFunc) httpsnoop.FlushErrorFunc {
				return func() error {
					err := next()
					// net/http commits the header before it flushes the buffer.
					wroteHeader = true
					return err
				}
			},
			ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(src io.Reader) (int64, error) {
					n, err := next(src)
					written += n
					// Copying bytes implies HTTP 200 if no status was set earlier.
					// With no bytes copied, headers may still be unwritten, allowing
					// the handler to send 204 or an error with a later WriteHeader call.
					wroteHeader = wroteHeader || n > 0
					return n, err
				}
			},
		})
		h.ServeHTTP(w, r)
		// Middleware may have copied the request, so net/http may never see this form.
		if form := r.MultipartForm; form != nil && form.RemoveAll() != nil {
			// Gorilla skips the log entry if cleanup fails.
			return
		}
		_, _ = io.WriteString(out, combinedLogLine(r, addr, u, ts, status, written))
	})
}

// combinedLogLine formats a request in Apache Combined Log Format. It is
// adapted from writeCombinedLog and buildCommonLogLine in logging.go of
// github.com/gorilla/handlers, BSD 3-Clause license:
// Copyright (c) 2023 The Gorilla Authors. All rights reserved.
// The license conditions and the disclaimer are in
// vendor/github.com/gorilla/handlers/LICENSE.
func combinedLogLine(req *http.Request, remoteAddr string, u url.URL, ts time.Time, status int, size int64) string {
	username := "-"
	if u.User != nil {
		if name := u.User.Username(); name != "" {
			// The decoded username is unquoted, so escape field separators too.
			username = strings.ReplaceAll(quoteLogField(name), " ", `\x20`)
		}
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	uri := req.RequestURI
	// CONNECT over HTTP/2 identifies the target with the authority field.
	if req.ProtoMajor == 2 && req.Method == http.MethodConnect {
		uri = req.Host
	}
	if uri == "" {
		uri = u.RequestURI()
	}
	return requestutil.TruncateLogField(host) + " - " + username + " [" + ts.Format("02/Jan/2006:15:04:05 -0700") +
		`] "` + requestutil.TruncateLogField(req.Method) + " " + quoteLogField(uri) + " " + req.Proto + `" ` +
		strconv.Itoa(status) + " " + strconv.FormatInt(size, 10) +
		` "` + quoteLogField(req.Referer()) + `" "` + quoteLogField(req.UserAgent()) + "\"\n"
}

// quoteLogField escapes s like Gorilla's appendQuoted. That matches
// strconv.Quote without the outer quotes, except that Gorilla escapes DEL as
// \u007f where strconv.Quote uses \x7f.
func quoteLogField(s string) string {
	s = requestutil.TruncateLogField(s)
	// Printable ASCII runs from space (' ') through tilde ('~'), inclusive.
	// Double quotes and backslashes are printable ASCII, but both need escaping
	// inside a quoted log field. If all characters are in range and none are
	// quotes or backslashes, return s directly to avoid allocating a quoted copy.
	if !strings.ContainsFunc(s, func(r rune) bool {
		return r < ' ' || r > '~' || r == '"' || r == '\\'
	}) {
		return s
	}
	parts := strings.Split(s, "\x7f")
	for i, p := range parts {
		q := strconv.Quote(p)
		parts[i] = q[1 : len(q)-1]
	}
	return strings.Join(parts, `\u007f`)
}
