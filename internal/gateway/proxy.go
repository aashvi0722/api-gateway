package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/config"
)

// statusClientClosed is the conventional log status for a client that left
// before the response. The client never sees it.
const statusClientClosed = 499

const (
	dialTimeout            = 3 * time.Second
	maxIdlePerBackend      = 128
	maxResponseHeaderBytes = 1 << 20
)

// identityHeaders are ones backends tend to trust. Clients must not be able to
// set them.
var identityHeaders = []string{"X-User-ID", "X-Real-IP", clientHeader}

func newProxy(rc config.Route, b *breaker.Breaker, log *slog.Logger) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			info := infoFrom(pr.In)
			pr.SetURL(rc.URL)
			removeAPIKey(pr.Out.Header)
			for _, name := range identityHeaders {
				pr.Out.Header.Del(name)
			}
			for name := range pr.Out.Header {
				// Many frameworks read X_User_ID as X-User-ID, which would get
				// around the checks above. nginx drops these as well.
				if strings.Contains(name, "_") {
					delete(pr.Out.Header, name)
				}
			}
			if info.key.Name != "" {
				pr.Out.Header.Set(clientHeader, info.key.Name)
			}
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-For", info.client.String())
			pr.Out.Header.Set("X-Forwarded-Proto", info.proto)
			pr.Out.Header.Set("X-Request-ID", info.id)
		},
		Transport: &protectedTransport{breaker: b, next: newTransport(rc.Timeout)},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("X-Request-ID") // The gateway has already set its own.
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			status, code, message := classify(err)
			if status >= 500 && !errors.Is(err, breaker.ErrOpen) {
				log.Warn("backend request failed", "request_id", infoFrom(r).id, "route", rc.Prefix, "error", err)
			}
			writeError(w, r, status, code, message)
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

func newTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           maxIdlePerBackend,
		MaxIdleConnsPerHost:    maxIdlePerBackend,
		IdleConnTimeout:        90 * time.Second,
		TLSHandshakeTimeout:    dialTimeout,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		DisableCompression:     true, // Pass responses through unchanged.
	}
}

// protectedTransport reports every backend call to a circuit breaker.
type protectedTransport struct {
	breaker *breaker.Breaker
	next    http.RoundTripper
}

// clientBodyError marks a failure to read the request from the client.
type clientBodyError struct{ error }

func (e clientBodyError) Unwrap() error { return e.error }

func (t *protectedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	done, err := t.breaker.Acquire()
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, err
	}
	outcome := breaker.Ignored // Stands if the transport panics.
	defer func() { done(outcome) }()

	var body *trackedBody
	if r.Body != nil && r.Body != http.NoBody {
		body = &trackedBody{ReadCloser: r.Body}
		r = r.Clone(r.Context())
		r.Body = body
	}
	resp, err := t.next.RoundTrip(r)
	switch {
	case err == nil:
		outcome = responseOutcome(resp.StatusCode)
	case body != nil && body.failure.Load() != nil:
		// Without this, clients could open the breaker for everyone by
		// sending broken or oversized uploads.
		err = clientBodyError{*body.failure.Load()}
	case r.Context().Err() != nil:
		// The client went away.
	default:
		outcome = breaker.Failure
	}
	return resp, err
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

// trackedBody remembers whether reading from the client failed. The transport
// reads the body on another goroutine, hence the atomic.
type trackedBody struct {
	io.ReadCloser
	failure atomic.Pointer[error]
}

func (b *trackedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, http.ErrBodyReadAfterClose) {
		b.failure.CompareAndSwap(nil, &err)
	}
	return n, err
}

// classify maps a proxy error to a response that reveals nothing internal.
func classify(err error) (status int, code, message string) {
	var tooLarge *http.MaxBytesError
	var badBody clientBodyError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return statusClientClosed, "client_closed", "The client closed the request."
	case errors.Is(err, breaker.ErrOpen):
		return http.StatusServiceUnavailable, "backend_unavailable", "The service is temporarily unavailable."
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large."
	case errors.As(err, &badBody):
		return http.StatusBadRequest, "invalid_body", "The request body could not be read."
	case errors.As(err, &netErr) && netErr.Timeout():
		return http.StatusGatewayTimeout, "backend_timeout", "The service took too long to respond."
	default:
		return http.StatusBadGateway, "backend_error", "The service could not be reached."
	}
}
