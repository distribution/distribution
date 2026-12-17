package notifications

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	events "github.com/docker/go-events"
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

// TestEndpointDropsPermanentFailures ensures that an endpoint responding with
// 405 does not block the queue forever. See distribution/distribution#5155.
func TestEndpointDropsPermanentFailures(t *testing.T) {
	const nevents = 10

	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer server.Close()

	metrics := newSafeMetrics("permanent")
	eq := newEventQueue(
		events.NewRetryingSink(
			newTestHTTPSink(server.URL, metrics),
			&retryStrategy{Breaker: events.NewBreaker(10, time.Second)},
		),
		metrics.eventQueueListener(),
	)
	defer func() {
		if err := eq.Close(); err != nil {
			t.Errorf("unexpected error closing event queue: %v", err)
		}
	}()

	for range nevents {
		if err := eq.Write(createTestEvent(EventActionPull, "library/test", "manifest")); err != nil {
			t.Fatalf("unexpected error writing event: %v", err)
		}
	}

	waitFor(t, func() bool {
		metrics.Lock()
		defer metrics.Unlock()
		return metrics.Pending == 0
	})

	if got := requests.Load(); got != nevents {
		t.Fatalf("unexpected number of requests: %d != %d", got, nevents)
	}
}

// TestEndpointDropsEventsAfterMaxRetries ensures that an endpoint that keeps
// failing with a retryable status drops events once their retry budget is
// exhausted, instead of retrying them forever.
func TestEndpointDropsEventsAfterMaxRetries(t *testing.T) {
	const (
		maxRetries = 2
		nevents    = 3
	)

	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	metrics := newSafeMetrics("retries")
	eq := newEventQueue(
		events.NewRetryingSink(
			newTestHTTPSink(server.URL, metrics),
			&retryStrategy{
				Breaker:    events.NewBreaker(10, time.Second),
				maxRetries: maxRetries,
			},
		),
		metrics.eventQueueListener(),
	)
	defer func() {
		if err := eq.Close(); err != nil {
			t.Errorf("unexpected error closing event queue: %v", err)
		}
	}()

	for range nevents {
		if err := eq.Write(createTestEvent(EventActionPull, "library/test", "manifest")); err != nil {
			t.Fatalf("unexpected error writing event: %v", err)
		}
	}

	waitFor(t, func() bool {
		metrics.Lock()
		defer metrics.Unlock()
		return metrics.Pending == 0
	})

	// Every event gets one initial attempt plus maxRetries retries before it is
	// dropped, so the queue must drain instead of blocking forever.
	if got, want := requests.Load(), int64(nevents*(maxRetries+1)); got != want {
		t.Fatalf("unexpected number of requests: %d != %d", got, want)
	}
}

func TestRetryStrategyMaxRetries(t *testing.T) {
	ev := createTestEvent(EventActionPull, "library/test", "manifest")
	errRetryable := errors.New("retryable failure")

	newStrategy := func() *retryStrategy {
		return &retryStrategy{
			Breaker:    events.NewBreaker(10, time.Second),
			maxRetries: 2,
		}
	}

	t.Run("drops the event once its retries are exhausted", func(t *testing.T) {
		rs := newStrategy()
		for attempt := 1; attempt <= 3; attempt++ {
			rs.Proceed(ev)
			if drop := rs.Failure(ev, errRetryable); drop != (attempt > 2) {
				t.Fatalf("attempt %d: unexpected drop: %v", attempt, drop)
			}
		}
	})

	t.Run("resets the retry budget after a success", func(t *testing.T) {
		rs := newStrategy()
		rs.Proceed(ev)
		if drop := rs.Failure(ev, errRetryable); drop {
			t.Fatal("unexpected drop after the first failure")
		}
		rs.Proceed(ev)
		rs.Success(ev)

		for attempt := 1; attempt <= 2; attempt++ {
			rs.Proceed(ev)
			if drop := rs.Failure(ev, errRetryable); drop {
				t.Fatalf("attempt %d: unexpected drop, the retry budget should have been reset", attempt)
			}
		}
	})

	t.Run("drops permanent failures without consuming the retry budget", func(t *testing.T) {
		rs := newStrategy()
		rs.Proceed(ev)
		if drop := rs.Failure(ev, fmt.Errorf("wrapped: %w", errPermanent)); !drop {
			t.Fatal("permanent failures must be dropped")
		}

		for attempt := 1; attempt <= 2; attempt++ {
			rs.Proceed(ev)
			if drop := rs.Failure(ev, errRetryable); drop {
				t.Fatalf("attempt %d: unexpected drop, the retry budget should have been reset", attempt)
			}
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}

// newTestHTTPSink returns an http sink for the given URL, using the default
// transport and a one second timeout.
func newTestHTTPSink(url string, metrics *safeMetrics) *httpSink {
	cfg := EndpointConfig{Timeout: time.Second}
	cfg.defaults()
	return newHTTPSink("test-webhook", url, cfg, metrics.httpStatusListener())
}
