// Package upstream sends requests to the backends of a route. It balances load,
// avoids backends that are failing, and retries when that is safe.
package upstream

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/metrics"
)

// ErrUnavailable means that no backend can take the request right now.
var ErrUnavailable = errors.New("no backend is available")

const (
	dialTimeout            = 3 * time.Second
	maxIdlePerBackend      = 128
	maxResponseHeaderBytes = 1 << 20
)

// Pool is an http.RoundTripper that spreads requests over the backends of a route.
type Pool struct {
	route     string
	backends  []*backend
	retries   int
	transport http.RoundTripper
	check     config.HealthCheck
	metrics   *metrics.Gateway
	log       *slog.Logger
	// next rotates which backend is preferred among equally busy ones.
	next atomic.Uint64
}

type backend struct {
	url     *url.URL
	name    string
	breaker *breaker.Breaker
	healthy atomic.Bool
	active  atomic.Int64
}

// NewPool returns a pool for a validated route. Backends count as healthy until
// a health check says otherwise.
func NewPool(rc config.Route, cb config.CircuitBreaker, m *metrics.Gateway, log *slog.Logger) *Pool {
	p := &Pool{
		route:     rc.Prefix,
		retries:   *rc.Retries,
		transport: newTransport(rc.Timeout),
		check:     rc.HealthCheck,
		metrics:   m,
		log:       log.With("route", rc.Prefix),
	}
	for _, u := range rc.URLs {
		b := &backend{url: u, name: u.Host}
		b.healthy.Store(true)
		b.breaker = breaker.New(cb.MaxFailures, cb.Cooldown, func(from, to breaker.State) {
			p.log.Warn("circuit breaker changed state", "backend", b.name, "from", from, "to", to)
		})
		p.backends = append(p.backends, b)
		for _, result := range outcomeNames {
			m.BackendRequests.Add(0, p.route, b.name, result)
		}
	}
	m.Retries.Add(0, p.route)
	return p
}

func newTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConnsPerHost:    maxIdlePerBackend,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    dialTimeout,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DisableCompression:     true, // Pass responses through unchanged.
	}
}

// Status calls emit with each backend's name and whether it is taking requests.
func (p *Pool) Status(emit func(backend string, available bool)) {
	for _, b := range p.backends {
		emit(b.name, b.healthy.Load() && b.breaker.State() != breaker.Open)
	}
}

// RoundTrip sends r to one backend and, if that is safe, to others when it fails.
func (p *Pool) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	body := trackBody(r.Body)
	used := make([]bool, len(p.backends))

	current := p.acquire(used)
	if current == nil {
		return nil, ErrUnavailable
	}
	for retries := p.retries; ; retries-- {
		resp, err := p.attempt(current, r, body)
		if retries == 0 || time.Since(start) >= config.RetryWindow || !canRetry(r, body, resp, err) {
			return resp, err
		}
		next := p.acquire(used)
		if next == nil {
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		p.metrics.Retries.Inc(p.route)
		current = next
	}
}

// lease is permission to send one request to a backend.
type lease struct {
	*backend
	report func(breaker.Outcome)
}

// acquire picks the least busy available backend that is not marked in used,
// and marks every backend it considered. It returns nil if there is none.
func (p *Pool) acquire(used []bool) *lease {
	n := len(p.backends)
	offset := int(p.next.Add(1) % uint64(n))
	for {
		best := -1
		var bestActive int64
		for i := range n {
			i = (offset + i) % n
			b := p.backends[i]
			if used[i] || !b.healthy.Load() {
				continue
			}
			if active := b.active.Load(); best < 0 || active < bestActive {
				best, bestActive = i, active
			}
		}
		if best < 0 {
			return nil
		}
		used[best] = true
		b := p.backends[best]
		if report, err := b.breaker.Acquire(); err == nil {
			b.active.Add(1)
			return &lease{b, report}
		}
	}
}

// attempt sends the request to one backend and reports how that went.
func (p *Pool) attempt(l *lease, r *http.Request, body *trackedBody) (*http.Response, error) {
	outcome := breaker.Ignored // Stands if the transport panics.
	release := sync.OnceFunc(func() { l.active.Add(-1) })
	streaming := false
	defer func() {
		l.report(outcome)
		p.metrics.BackendRequests.Inc(p.route, l.name, outcomeNames[outcome])
		if !streaming {
			release()
		}
	}()

	out := r.Clone(r.Context())
	(&httputil.ProxyRequest{In: r, Out: out}).SetURL(l.url)
	if body != nil {
		out.Body = body
	}
	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		switch {
		case body.failed() != nil:
			// Without this, clients could open the breaker for everyone by
			// sending broken or oversized uploads.
			return nil, ClientBodyError{body.failed()}
		case r.Context().Err() == nil:
			outcome = breaker.Failure
			p.log.Warn("backend request failed", "backend", l.name,
				"request_id", r.Header.Get("X-Request-ID"), "error", err)
		}
		return nil, err
	}

	outcome = responseOutcome(resp.StatusCode)
	// The backend stays busy until the response has been read. An upgraded
	// connection must keep its type, so it is not counted.
	if resp.StatusCode != http.StatusSwitchingProtocols {
		streaming = true
		resp.Body = &releasingBody{resp.Body, release}
	}
	return resp, nil
}

var outcomeNames = map[breaker.Outcome]string{
	breaker.Success: "success",
	breaker.Failure: "failure",
	breaker.Ignored: "ignored",
}

// responseOutcome treats only "the backend is not available" statuses as
// failures. A 500 is usually a bug in one endpoint, not an outage.
func responseOutcome(status int) breaker.Outcome {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return breaker.Failure
	default:
		return breaker.Success
	}
}

// canRetry reports whether sending the request again cannot repeat its effects.
func canRetry(r *http.Request, body *trackedBody, resp *http.Response, err error) bool {
	if r.Context().Err() != nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true // Nothing was sent, so this is safe for every method.
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		return false
	}
	if body != nil {
		return false // It has probably been read already.
	}
	if err != nil {
		var netErr net.Error
		return !(errors.As(err, &netErr) && netErr.Timeout()) // The client has waited enough.
	}
	return responseOutcome(resp.StatusCode) == breaker.Failure
}

type releasingBody struct {
	io.ReadCloser
	release func()
}

func (b *releasingBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}
