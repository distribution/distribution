package notifications

import (
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	events "github.com/docker/go-events"
	"go.opentelemetry.io/otel/propagation"

	"github.com/sirupsen/logrus"
)

func TestEventQueue(t *testing.T) {
	const nevents = 1000
	var ts testSink
	metrics := newSafeMetrics("")
	eq := newEventQueue(
		// delayed sync simulates destination slower than channel comms
		&delayedSink{
			Sink:  &ts,
			delay: time.Millisecond * 1,
		}, metrics.eventQueueListener())

	var wg sync.WaitGroup
	var event events.Event
	for i := 1; i <= nevents; i++ {
		event = createTestEvent("push", "library/test", "blob")
		wg.Add(1)
		go func(event events.Event) {
			if err := eq.Write(event); err != nil {
				t.Errorf("error writing event block: %v", err)
			}
			wg.Done()
		}(event)
	}

	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	checkClose(t, eq)

	ts.mu.Lock()
	defer ts.mu.Unlock()
	metrics.Lock()
	defer metrics.Unlock()

	if ts.count != nevents {
		t.Fatalf("events did not make it to the sink: %d != %d", ts.count, 1000)
	}

	if !ts.closed {
		t.Fatal("sink should have been closed")
	}

	if metrics.Events != nevents {
		t.Fatalf("unexpected ingress count: %d != %d", metrics.Events, nevents)
	}

	if metrics.Pending != 0 {
		t.Fatalf("unexpected egress count: %d != %d", metrics.Pending, 0)
	}
}

func TestIgnoredSink(t *testing.T) {
	blob := createTestEvent("push", "library/test", "blob")
	manifest := createTestEvent("pull", "library/test", "manifest")

	type testcase struct {
		ignoreMediaTypes []string
		ignoreActions    []string
		expected         events.Event
	}

	tests := []testcase{
		{expected: blob},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"other"}, expected: blob},
		{ignoreMediaTypes: []string{"blob", "manifest"}, ignoreActions: []string{"other"}},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"pull"}, expected: blob},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"pull", "push"}},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"pull"}, expected: blob},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"push"}},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"mount", "delete"}, expected: blob},
	}

	for _, tc := range tests {
		ts := &testSink{}
		s := newIgnoredSink(ts, tc.ignoreMediaTypes, tc.ignoreActions)

		if err := s.Write(blob); err != nil {
			t.Fatalf("error writing event: %v", err)
		}

		ts.mu.Lock()
		if !reflect.DeepEqual(ts.event, tc.expected) {
			t.Fatalf("unexpected event: %#v != %#v", ts.event, tc.expected)
		}
		ts.mu.Unlock()
	}

	tests = []testcase{
		{expected: manifest},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"other"}, expected: manifest},
		{ignoreMediaTypes: []string{"blob"}, ignoreActions: []string{"other"}, expected: manifest},
		{ignoreMediaTypes: []string{"blob", "manifest"}, ignoreActions: []string{"other"}},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"push"}, expected: manifest},
		{ignoreMediaTypes: []string{"other"}, ignoreActions: []string{"pull", "push"}},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"push"}, expected: manifest},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"pull"}},
		{ignoreMediaTypes: []string{}, ignoreActions: []string{"mount", "delete"}, expected: manifest},
	}

	for _, tc := range tests {
		ts := &testSink{}
		s := newIgnoredSink(ts, tc.ignoreMediaTypes, tc.ignoreActions)

		if err := s.Write(manifest); err != nil {
			t.Fatalf("error writing event: %v", err)
		}

		ts.mu.Lock()
		if !reflect.DeepEqual(ts.event, tc.expected) {
			t.Fatalf("unexpected event: %#v != %#v", ts.event, tc.expected)
		}
		ts.mu.Unlock()
	}
}

// TestBaggageFilterSink ensures that the baggage is removed from the trace
// context of events written to endpoints that do not propagate it, without
// modifying the trace context shared with the events written to other
// endpoints.
func TestBaggageFilterSink(t *testing.T) {
	const (
		traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		tracestate  = "congo=t61rcWkgMzE"
		baggage     = "userId=alice"
	)

	for _, tc := range []struct {
		name             string
		traceContext     propagation.MapCarrier
		propagateBaggage bool
		expected         propagation.MapCarrier
	}{
		{
			name:         "baggage removed",
			traceContext: propagation.MapCarrier{"traceparent": traceparent, "tracestate": tracestate, "baggage": baggage},
			expected:     propagation.MapCarrier{"traceparent": traceparent, "tracestate": tracestate},
		},
		{
			name:             "baggage propagated",
			traceContext:     propagation.MapCarrier{"traceparent": traceparent, "tracestate": tracestate, "baggage": baggage},
			propagateBaggage: true,
			expected:         propagation.MapCarrier{"traceparent": traceparent, "tracestate": tracestate, "baggage": baggage},
		},
		{
			name:         "without baggage",
			traceContext: propagation.MapCarrier{"traceparent": traceparent},
			expected:     propagation.MapCarrier{"traceparent": traceparent},
		},
		{
			name:         "only baggage",
			traceContext: propagation.MapCarrier{"baggage": baggage},
		},
		{
			name: "no trace context",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := createTestEvent("push", "library/test", "blob")
			event.traceContext = tc.traceContext
			original := maps.Clone(tc.traceContext)

			ts := &testSink{}
			if err := newBaggageFilterSink(ts, tc.propagateBaggage).Write(event); err != nil {
				t.Fatalf("error writing event: %v", err)
			}

			ts.mu.Lock()
			defer ts.mu.Unlock()
			written := ts.event.(Event)
			if !reflect.DeepEqual(written.traceContext, tc.expected) {
				t.Fatalf("unexpected trace context: %v != %v", written.traceContext, tc.expected)
			}
			if !reflect.DeepEqual(event.traceContext, original) {
				t.Fatalf("trace context of the original event was modified: %v != %v", event.traceContext, original)
			}

			written.traceContext = event.traceContext
			if !reflect.DeepEqual(written, event) {
				t.Fatalf("unexpected event: %#v != %#v", written, event)
			}
		})
	}
}

type testSink struct {
	event  events.Event
	count  int
	mu     sync.Mutex
	closed bool
}

func (ts *testSink) Write(event events.Event) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.event = event
	ts.count++
	return nil
}

func (ts *testSink) Close() error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.closed = true

	logrus.Infof("closing testSink")
	return nil
}

type delayedSink struct {
	events.Sink
	delay time.Duration
}

func (ds *delayedSink) Write(event events.Event) error {
	time.Sleep(ds.delay)
	return ds.Sink.Write(event)
}

func checkClose(t *testing.T, sink events.Sink) {
	if err := sink.Close(); err != nil {
		t.Fatalf("unexpected error closing: %v", err)
	}

	// second close should not crash but should return an error.
	if err := sink.Close(); err == nil {
		t.Fatal("no error on double close")
	}

	// Write after closed should be an error
	if err := sink.Write(Event{}); err == nil {
		t.Fatal("write after closed did not have an error")
	} else if err != ErrSinkClosed {
		t.Fatal("error should be ErrSinkClosed")
	}
}
