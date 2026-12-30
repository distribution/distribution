package notifications

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/manifest/schema2"
	events "github.com/docker/go-events"
	"go.opentelemetry.io/otel/propagation"
)

func TestEndpointFormatting(t *testing.T) {
	endpoint := &Endpoint{
		name: "test-webhook",
		url:  "https://example.com/webhook/url-secret",
		EndpointConfig: EndpointConfig{
			Headers: http.Header{"Authorization": {"Bearer header-secret"}},
		},
	}

	if got, want := fmt.Sprint(endpoint), "endpoint{test-webhook}"; got != want {
		t.Errorf("formatted endpoint = %q, want %q", got, want)
	}

	data, err := json.Marshal(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), `"endpoint{test-webhook}"`; got != want {
		t.Errorf("endpoint JSON = %s, want %s", got, want)
	}
}

// TestEndpointBaggage ensures that the baggage of an event is only sent to
// endpoints that opt in, when the same event is written to several endpoints.
func TestEndpointBaggage(t *testing.T) {
	endpoints.mu.Lock()
	previous := endpoints.registered
	endpoints.mu.Unlock()
	t.Cleanup(func() {
		endpoints.mu.Lock()
		endpoints.registered = previous
		endpoints.mu.Unlock()
	})

	const (
		traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		baggage     = "userId=alice"
	)

	type received struct {
		path   string
		header http.Header
	}
	requests := make(chan received, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- received{path: r.URL.Path, header: r.Header.Clone()}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	sink := events.NewBroadcaster(
		NewEndpoint("default", server.URL+"/default", EndpointConfig{}),
		NewEndpoint("baggage", server.URL+"/baggage", EndpointConfig{PropagateBaggage: true}),
	)
	defer sink.Close()

	event := createTestEvent("push", "library/test", schema2.MediaTypeManifest)
	event.traceContext = propagation.MapCarrier{
		"traceparent": traceparent,
		"baggage":     baggage,
	}
	if err := sink.Write(event); err != nil {
		t.Fatalf("unexpected error writing event: %v", err)
	}

	expected := map[string]string{
		"/default": "",
		"/baggage": baggage,
	}
	for range expected {
		var req received
		select {
		case req = <-requests:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for notification")
		}

		if got := req.header.Get("Traceparent"); got != traceparent {
			t.Errorf("unexpected traceparent header sent to %s: %q != %q", req.path, got, traceparent)
		}
		if got := req.header.Get("Baggage"); got != expected[req.path] {
			t.Errorf("unexpected baggage header sent to %s: %q != %q", req.path, got, expected[req.path])
		}
	}
}
