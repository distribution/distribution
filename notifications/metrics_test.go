package notifications

import (
	"encoding/json"
	"expvar"
	"maps"
	"net/http"
	"testing"
	"time"
)

func TestMetricsExpvar(t *testing.T) {
	endpointsVar := expvar.Get("registry").(*expvar.Map).Get("notifications").(*expvar.Map).Get("endpoints")

	endpoints.mu.Lock()
	previous := endpoints.registered
	endpoints.registered = nil
	endpoints.mu.Unlock()
	t.Cleanup(func() {
		endpoints.mu.Lock()
		endpoints.registered = previous
		endpoints.mu.Unlock()
	})

	if endpointsVar.String() != "null" {
		t.Fatal("expected null for an empty endpoint list")
	}

	endpoint := NewEndpoint("test-webhook", "https://example.com/url-secret", EndpointConfig{
		Headers: http.Header{
			"Authorization":   {"Bearer header-secret"},
			"X-Webhook-Token": {"custom-secret"},
		},
		Timeout:   2 * time.Second,
		Backoff:   3 * time.Second,
		Threshold: 4,
	})
	defer endpoint.Close()
	endpoint.metrics.httpStatusListener().success(http.StatusAccepted, Event{})

	var stats []map[string]any
	if err := json.Unmarshal([]byte(endpointsVar.String()), &stats); err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 {
		t.Fatalf("expected one endpoint, got %d", len(stats))
	}
	got := stats[0]
	want := map[string]any{
		"name":       endpoint.Name(),
		"Timeout":    float64(endpoint.Timeout),
		"Threshold":  float64(endpoint.Threshold),
		"Backoff":    float64(endpoint.Backoff),
		"MaxRetries": float64(endpoint.MaxRetries),
	}
	metrics, ok := got["Metrics"].(map[string]any)
	if !ok || metrics["Successes"] != float64(1) {
		t.Error("missing successful delivery in endpoint metrics")
	}
	delete(got, "Metrics")
	if !maps.Equal(got, want) {
		t.Error("expected only name, timeout, threshold, backoff and maxretries alongside metrics")
	}
}
