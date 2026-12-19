package notifications

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/distribution/distribution/v3/manifest/schema2"
	events "github.com/docker/go-events"
)

// TestHTTPSink mocks out an http endpoint and notifies it under a couple of
// conditions, ensuring correct behavior.
func TestHTTPSink(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected %s request to redirect target", r.Method)
	}))
	defer target.Close()

	serverHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			t.Errorf("unexpected request method: %v", r.Method)
			return
		}

		// Extract the content type and make sure it matches
		contentType := r.Header.Get("Content-Type")
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			t.Errorf("error parsing media type: %v, contenttype=%q", err, contentType)
			return
		}

		if mediaType != EventsMediaType {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			t.Errorf("incorrect media type: %q != %q", mediaType, EventsMediaType)
			return
		}

		var envelope Envelope
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&envelope); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			t.Errorf("error decoding request body: %v", err)
			return
		}

		if r.Header.Get("Authorization") != "Bearer header-secret" {
			t.Error("missing authorization header on notification")
		}
		switch r.URL.Path {
		case "/disconnect":
			panic(http.ErrAbortHandler)
		case "/redirect":
			w.Header().Set("Location", target.URL)
		case "/relative-redirect":
			w.Header().Set("Location", "/target")
		case "/target":
			t.Error("followed a same-origin redirect")
			return
		case "/invalid-redirect":
			// The nested redirect error can contain the target URL.
			w.Header().Set("Location", "/target-secret/%zz")
			w.WriteHeader(http.StatusFound)
			return
		}
		status, err := strconv.Atoi(r.URL.Query().Get("status"))
		if err != nil {
			t.Errorf("invalid test status: %v", err)
			return
		}
		w.WriteHeader(status)
	})
	server := httptest.NewTLSServer(serverHandler)
	defer server.Close()

	cfg := EndpointConfig{Headers: http.Header{"Authorization": {"Bearer header-secret"}}}
	cfg.defaults()
	// The default transport must reject the untrusted test certificate.
	sink := newHTTPSink("test-webhook", server.URL, cfg)
	if err := sink.Write(Event{}); err == nil || !strings.Contains(err.Error(), "x509") {
		t.Fatal("expected a certificate verification error")
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}

	// Use the transport that trusts the test certificate for the remaining cases.
	cfg.Transport = server.Client().Transport.(*http.Transport)
	metrics := newSafeMetrics("")
	sink = newHTTPSink("test-webhook", server.URL, cfg, metrics.httpStatusListener())
	expectedMetrics := EndpointMetrics{Statuses: make(map[string]int)}

	for _, tc := range []struct {
		event      events.Event
		path       string
		statusCode int  // zero if the client fails before returning a response
		permanent  bool // true if the failure must not be retried
	}{
		{statusCode: http.StatusOK, event: createTestEvent("push", "library/test", schema2.MediaTypeManifest)},
		{statusCode: http.StatusOK, event: createTestEvent("push", "library/test", layerMediaType)},
		{statusCode: http.StatusTemporaryRedirect},
		{statusCode: http.StatusMovedPermanently, path: "/redirect"},
		{statusCode: http.StatusFound, path: "/redirect"},
		{statusCode: http.StatusSeeOther, path: "/redirect"},
		{statusCode: http.StatusTemporaryRedirect, path: "/redirect"},
		{statusCode: http.StatusPermanentRedirect, path: "/redirect"},
		{statusCode: http.StatusTemporaryRedirect, path: "/relative-redirect"},
		{statusCode: http.StatusBadRequest, path: "/path-secret", permanent: true},
		{statusCode: http.StatusServiceUnavailable},
		{path: "/invalid-redirect"},
		{path: "/disconnect"},
	} {
		switch {
		case tc.statusCode == 0:
			expectedMetrics.Errors++
		case tc.statusCode >= 400:
			expectedMetrics.Failures++
		default:
			expectedMetrics.Successes++
		}

		if tc.statusCode > 0 {
			expectedMetrics.Statuses[fmt.Sprintf("%d %s", tc.statusCode, http.StatusText(tc.statusCode))]++
		}

		sink.url = fmt.Sprintf("%s%s?status=%d&key=query-secret", server.URL, tc.path, tc.statusCode)
		err := sink.Write(tc.event)
		wantErr := tc.statusCode == 0 || tc.statusCode >= 400
		if (err != nil) != wantErr {
			t.Fatalf("status %d: got error %v, want error %t", tc.statusCode, err, wantErr)
		}
		if err != nil {
			message := err.Error()
			if !strings.Contains(message, "test-webhook") {
				t.Error("missing endpoint name in delivery error")
			}
			if tc.statusCode != 0 && !strings.Contains(message, strconv.Itoa(tc.statusCode)) {
				t.Error("missing HTTP status code in delivery error")
			}
			for _, secret := range []string{"path-secret", "query-secret", "target-secret", "header-secret"} {
				if strings.Contains(message, secret) {
					t.Errorf("delivery error contains %s", secret)
				}
			}
			if errors.Is(err, errPermanent) != tc.permanent {
				t.Fatalf("status %d: unexpected permanent failure marker: %v (permanent=%v)", tc.statusCode, err, tc.permanent)
			}
		}

		if !reflect.DeepEqual(metrics.EndpointMetrics, expectedMetrics) {
			t.Fatalf("metrics not as expected: %#v != %#v", metrics.EndpointMetrics, expectedMetrics)
		}
	}

	if err := sink.Close(); err != nil {
		t.Fatalf("unexpected error closing http sink: %v", err)
	}

	// double close returns error
	if err := sink.Close(); err == nil {
		t.Fatalf("second close should have returned error: %v", err)
	}
}

func createTestEvent(action, repo, typ string) Event {
	event := createEvent(action)

	event.Target.MediaType = typ
	event.Target.Repository = repo

	return *event
}
