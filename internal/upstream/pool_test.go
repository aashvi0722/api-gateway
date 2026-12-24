package upstream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/metrics"
)

// server is a backend that counts its requests and can be told how to behave.
type server struct {
	*httptest.Server
	calls   atomic.Int64
	handler atomic.Pointer[http.HandlerFunc]
}

func (s *server) behave(h http.HandlerFunc) { s.handler.Store(&h) }

func answer(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(code)
		_, _ = w.Write(append([]byte("got "), body...))
	}
}

func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func newServer(t *testing.T, h http.HandlerFunc) *server {
	t.Helper()
	s := &server{}
	s.behave(h)
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			s.calls.Add(1)
		}
		(*s.handler.Load())(w, r)
	}))
	s.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// deadAddress refuses connections.
func deadAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "http://" + l.Addr().String()
}

func newPool(t *testing.T, change func(*config.Route), urls ...string) *Pool {
	t.Helper()
	retries := 1
	rc := config.Route{Prefix: "/", Retries: &retries, Timeout: 2 * time.Second}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		rc.URLs = append(rc.URLs, u)
	}
	if change != nil {
		change(&rc)
	}
	cb := config.CircuitBreaker{MaxFailures: 3, Cooldown: time.Minute}
	return NewPool(rc, cb, metrics.NewGateway(), slog.New(slog.DiscardHandler))
}

// clientBody behaves like the body of a real server request: it cannot be
// replayed, or read once it is closed.
type clientBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *clientBody) Read(p []byte) (int, error) {
	if b.closed.Load() {
		return 0, http.ErrBodyReadAfterClose
	}
	return b.Reader.Read(p)
}

func (b *clientBody) Close() error {
	b.closed.Store(true)
	return nil
}

// send returns the status and body, or the error.
func send(t *testing.T, p *Pool, method, body string) (int, string, error) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = &clientBody{Reader: strings.NewReader(body)}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, "/path", reader)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.RoundTrip(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), nil
}

func TestSpreadsRequestsEvenly(t *testing.T) {
	a, b, c := newServer(t, answer(200)), newServer(t, answer(200)), newServer(t, answer(200))
	p := newPool(t, nil, a.URL, b.URL, c.URL)
	for range 30 {
		if code, _, err := send(t, p, "GET", ""); code != 200 {
			t.Fatal(code, err)
		}
	}
	for _, s := range []*server{a, b, c} {
		if n := s.calls.Load(); n != 10 {
			t.Errorf("a backend got %d of 30 requests, want 10", n)
		}
	}
}

func TestPrefersTheLeastBusyBackend(t *testing.T) {
	a, b := newServer(t, answer(200)), newServer(t, answer(200))
	p := newPool(t, nil, a.URL, b.URL)
	// A response that is still being read keeps its backend busy.
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "/", nil)
	open, err := p.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	busy, idle := a, b
	if b.calls.Load() == 1 {
		busy, idle = b, a
	}
	for range 10 {
		_, _, _ = send(t, p, "GET", "")
	}
	if busy.calls.Load() != 1 || idle.calls.Load() != 10 {
		t.Errorf("busy got %d, idle got %d, want 1 and 10", busy.calls.Load(), idle.calls.Load())
	}
	open.Body.Close()
	open.Body.Close() // Closing twice must not count twice.
	for _, backend := range p.backends {
		if n := backend.active.Load(); n != 0 {
			t.Errorf("%d requests still counted as active, want 0", n)
		}
	}
}

func TestRetryRules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bad        http.HandlerFunc // Nil means that nothing listens.
		method     string
		body       string
		wantStatus int // 0 means an error.
		wantCalls  int64
	}{
		{"refused connection, GET", nil, "GET", "", 200, 1},
		{"refused connection, POST with a body", nil, "POST", "data", 200, 1},
		{"dropped connection, GET", dropConnection, "GET", "", 200, 1},
		{"dropped connection, POST may have worked", dropConnection, "POST", "data", 0, 0},
		{"dropped connection, DELETE may have worked", dropConnection, "DELETE", "", 0, 0},
		{"503, GET", answer(503), "GET", "", 200, 1},
		{"503, POST may have worked", answer(503), "POST", "data", 503, 0},
		{"500 is an answer, not an outage", answer(500), "GET", "", 500, 0},
		{"404 is an answer", answer(404), "GET", "", 404, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good := newServer(t, answer(200))
			badURL := deadAddress(t)
			if tc.bad != nil {
				badURL = newServer(t, tc.bad).URL
			}
			p := newPool(t, nil, good.URL, badURL)
			p.next.Store(0) // The next request tries the second backend first.
			code, body, err := send(t, p, tc.method, tc.body)
			if code != tc.wantStatus || (err != nil) != (tc.wantStatus == 0) {
				t.Errorf("got %d, %v, want %d", code, err, tc.wantStatus)
			}
			if n := good.calls.Load(); n != tc.wantCalls {
				t.Errorf("the healthy backend got %d requests, want %d", n, tc.wantCalls)
			}
			if code == 200 && body != "got "+tc.body {
				t.Errorf("the request body was damaged by the retry: %q", body)
			}
		})
	}
}

func TestRetryLimits(t *testing.T) {
	a, b, c := newServer(t, answer(503)), newServer(t, answer(503)), newServer(t, answer(503))
	total := func() int64 { return a.calls.Load() + b.calls.Load() + c.calls.Load() }

	p := newPool(t, nil, a.URL, b.URL, c.URL)
	if code, body, _ := send(t, p, "GET", ""); code != 503 || body != "got " || total() != 2 {
		t.Errorf("got %d %q after %d calls, want the backend's 503 after 2", code, body, total())
	}
	before := total()
	p = newPool(t, func(rc *config.Route) { *rc.Retries = 0 }, a.URL, b.URL, c.URL)
	if _, _, _ = send(t, p, "GET", ""); total()-before != 1 {
		t.Errorf("%d calls with retries off, want 1", total()-before)
	}
	before = total()
	p = newPool(t, func(rc *config.Route) { *rc.Retries = 5 }, a.URL, b.URL, c.URL)
	if _, _, _ = send(t, p, "GET", ""); total()-before != 3 {
		t.Errorf("%d calls with 5 retries, want one per backend", total()-before)
	}
}

func TestTimeoutIsNotRetried(t *testing.T) {
	slow := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	a, b := newServer(t, slow), newServer(t, slow)
	p := newPool(t, func(rc *config.Route) { rc.Timeout = 50 * time.Millisecond }, a.URL, b.URL)
	_, _, err := send(t, p, "GET", "")
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if n := a.calls.Load() + b.calls.Load(); n != 1 {
		t.Errorf("%d backends were tried, want 1", n)
	}
}

func TestBreakerIsPerBackend(t *testing.T) {
	good, bad := newServer(t, answer(200)), newServer(t, answer(503))
	p := newPool(t, nil, good.URL, bad.URL)
	for range 40 {
		if code, _, err := send(t, p, "GET", ""); code != 200 {
			t.Fatalf("a client noticed the broken backend: %d %v", code, err)
		}
	}
	if n := bad.calls.Load(); n != 3 {
		t.Errorf("the broken backend got %d requests, want 3 before its breaker opened", n)
	}
	up := map[string]bool{}
	p.Status(func(name string, available bool) { up[name] = available })
	if !up[good.Listener.Addr().String()] || up[bad.Listener.Addr().String()] {
		t.Errorf("status = %v", up)
	}
}

func TestAllBackendsDown(t *testing.T) {
	bad := newServer(t, answer(503))
	p := newPool(t, nil, bad.URL)
	for range 3 {
		_, _, _ = send(t, p, "GET", "")
	}
	if _, _, err := send(t, p, "GET", ""); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestHealthChecks(t *testing.T) {
	good, flaky := newServer(t, answer(200)), newServer(t, answer(500))
	p := newPool(t, func(rc *config.Route) {
		rc.HealthCheck = config.HealthCheck{Path: "/healthz", Interval: 20 * time.Millisecond, Timeout: 20 * time.Millisecond}
	}, good.URL, flaky.URL)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.CheckHealth(ctx)

	waitFor := func(healthy bool) {
		t.Helper()
		for range 200 {
			if p.backends[1].healthy.Load() == healthy {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the backend never became healthy = %v", healthy)
	}
	waitFor(false)
	for range 10 {
		if code, _, err := send(t, p, "GET", ""); code != 200 {
			t.Fatal(code, err)
		}
	}
	if n := flaky.calls.Load(); n != 0 {
		t.Errorf("an unhealthy backend got %d requests", n)
	}
	flaky.behave(answer(200))
	waitFor(true)
	for range 10 {
		_, _, _ = send(t, p, "GET", "")
	}
	if flaky.calls.Load() == 0 {
		t.Error("a recovered backend got no requests")
	}
	flaky.behave(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, good.URL+"/healthz", http.StatusFound)
	})
	waitFor(false) // A redirect to a healthy server proves nothing.
}

func TestKeepsBasePathAndQuery(t *testing.T) {
	var got string
	s := newServer(t, func(_ http.ResponseWriter, r *http.Request) { got = r.URL.RequestURI() + " " + r.Host })
	p := newPool(t, nil, s.URL+"/base")
	req, _ := http.NewRequestWithContext(t.Context(), "GET", "/a%2Fb?x=1", nil)
	req.Host = "public.example"
	resp, err := p.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if want := "/base/a%2Fb?x=1 " + s.Listener.Addr().String(); got != want {
		t.Errorf("backend saw %q, want %q", got, want)
	}
}
