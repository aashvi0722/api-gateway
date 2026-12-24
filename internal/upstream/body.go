package upstream

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
)

// ClientBodyError means that the request could not be read from the client.
type ClientBodyError struct{ Err error }

func (e ClientBodyError) Error() string { return "read request body: " + e.Err.Error() }
func (e ClientBodyError) Unwrap() error { return e.Err }

// trackedBody watches the request body on its way to a backend. The transport
// uses it from another goroutine, hence the atomics. A nil trackedBody means
// that the request has no body.
type trackedBody struct {
	body    io.ReadCloser
	started atomic.Bool
	failure atomic.Pointer[error]
}

func trackBody(body io.ReadCloser) *trackedBody {
	if body == nil || body == http.NoBody {
		return nil
	}
	return &trackedBody{body: body}
}

func (b *trackedBody) Read(p []byte) (int, error) {
	b.started.Store(true)
	n, err := b.body.Read(p)
	if err != nil && err != io.EOF && !errors.Is(err, http.ErrBodyReadAfterClose) {
		b.failure.CompareAndSwap(nil, &err)
	}
	return n, err
}

// Close leaves an unread body open, because the transport closes the body even
// when it could not connect, and another backend may still need it. The proxy
// closes the original body in the end.
func (b *trackedBody) Close() error {
	if !b.started.Load() {
		return nil
	}
	return b.body.Close()
}

// failed returns the error that stopped reading from the client, if any.
func (b *trackedBody) failed() error {
	if b == nil {
		return nil
	}
	if err := b.failure.Load(); err != nil {
		return *err
	}
	return nil
}
