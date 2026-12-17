package notifications

import (
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/distribution/distribution/v3/configuration"
	events "github.com/docker/go-events"
)

// defaultMaxRetries is the default number of retries performed for an event
// before it is dropped. It keeps a permanently failing endpoint from blocking
// the notification queue and growing it without bounds.
const defaultMaxRetries = 10

// EndpointConfig covers the optional configuration parameters for an active
// endpoint.
type EndpointConfig struct {
	Headers           http.Header
	Timeout           time.Duration
	Threshold         int
	Backoff           time.Duration
	MaxRetries        int
	IgnoredMediaTypes []string
	Transport         *http.Transport `json:"-"`
	Ignore            configuration.Ignore
}

// defaults set any zero-valued fields to a reasonable default.
func (ec *EndpointConfig) defaults() {
	if ec.Timeout <= 0 {
		ec.Timeout = time.Second
	}

	if ec.Threshold <= 0 {
		ec.Threshold = 10
	}

	if ec.Backoff <= 0 {
		ec.Backoff = time.Second
	}

	if ec.MaxRetries <= 0 {
		ec.MaxRetries = defaultMaxRetries
	}

	if ec.Transport == nil {
		ec.Transport = http.DefaultTransport.(*http.Transport)
	}
}

// Endpoint is a reliable, queued, thread-safe sink that notify external http
// services when events are written. Writes are non-blocking and always
// succeed for callers but events may be queued internally.
type Endpoint struct {
	events.Sink
	url  string
	name string

	EndpointConfig

	metrics *safeMetrics
}

// NewEndpoint returns a running endpoint, ready to receive events.
func NewEndpoint(name, url string, config EndpointConfig) *Endpoint {
	var endpoint Endpoint
	endpoint.name = name
	endpoint.url = url
	endpoint.EndpointConfig = config
	endpoint.defaults()
	endpoint.metrics = newSafeMetrics(name)

	// Configures the inmemory queue, retry, http pipeline.
	endpoint.Sink = newHTTPSink(
		name,
		url,
		endpoint.EndpointConfig,
		endpoint.metrics.httpStatusListener(),
	)
	endpoint.Sink = events.NewRetryingSink(endpoint.Sink, &retryStrategy{
		Breaker:    events.NewBreaker(endpoint.Threshold, endpoint.Backoff),
		maxRetries: endpoint.MaxRetries,
	})
	endpoint.Sink = newEventQueue(endpoint.Sink, endpoint.metrics.eventQueueListener())
	mediaTypes := append(config.Ignore.MediaTypes, config.IgnoredMediaTypes...)
	endpoint.Sink = newIgnoredSink(endpoint.Sink, mediaTypes, config.Ignore.Actions)

	register(&endpoint)
	return &endpoint
}

// retryStrategy drops permanent failures and events that exhausted their retry
// budget, delegating the backoff decisions to Breaker.
type retryStrategy struct {
	*events.Breaker

	// maxRetries is the maximum number of retries allowed for a single event.
	// A non-positive value means events are retried until they succeed.
	maxRetries int

	mu       sync.Mutex
	attempts int // attempts made for the event currently being written
}

// Proceed records an attempt for the event currently being written and
// delegates the backoff decision to Breaker.
func (rs *retryStrategy) Proceed(event events.Event) time.Duration {
	rs.mu.Lock()
	rs.attempts++
	rs.mu.Unlock()

	return rs.Breaker.Proceed(event)
}

// Success resets the retry budget of the event and the breaker.
func (rs *retryStrategy) Success(event events.Event) {
	rs.reset()
	rs.Breaker.Success(event)
}

// Failure reports whether the event should be dropped. Permanent failures are
// never retried, and other failures are retried until the retry budget of the
// event is exhausted.
func (rs *retryStrategy) Failure(event events.Event, err error) bool {
	if errors.Is(err, errPermanent) {
		rs.reset()
		return true
	}

	rs.mu.Lock()
	attempts := rs.attempts
	rs.mu.Unlock()

	if rs.maxRetries > 0 && attempts > rs.maxRetries {
		rs.reset()
		return true
	}

	return rs.Breaker.Failure(event, err)
}

// reset clears the attempt counter of the event currently being written.
func (rs *retryStrategy) reset() {
	rs.mu.Lock()
	rs.attempts = 0
	rs.mu.Unlock()
}

// Name returns the name of the endpoint, generally used for debugging.
func (e *Endpoint) Name() string {
	return e.name
}

// String identifies the endpoint without exposing its URL or headers.
func (e *Endpoint) String() string {
	if e == nil {
		return "endpoint{<nil>}"
	}
	return "endpoint{" + e.name + "}"
}

// MarshalText lets encoders such as encoding/json use the same safe identifier.
func (e *Endpoint) MarshalText() ([]byte, error) {
	return []byte(e.String()), nil
}

// URL returns the url of the endpoint.
func (e *Endpoint) URL() string {
	return e.url
}

// ReadMetrics populates em with metrics from the endpoint.
func (e *Endpoint) ReadMetrics(em *EndpointMetrics) {
	e.metrics.Lock()
	defer e.metrics.Unlock()

	*em = e.metrics.EndpointMetrics
	// Map still need to copied in a threadsafe manner.
	em.Statuses = make(map[string]int)
	maps.Copy(em.Statuses, e.metrics.Statuses)
}
