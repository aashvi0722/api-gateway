package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/metrics"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

type options struct {
	capacity int
	timeout  time.Duration
	cooldown time.Duration
	limiter  ratelimit.Limiter
	trusted  []netip.Prefix
	keys     *apikey.Store // Nil makes the route public.
	log      io.Writer
}

// start runs a gateway that sends /api to backend.
func start(t *testing.T, backend http.Handler, o options) (*httptest.Server, *Gateway) {
	t.Helper()
	upstream := httptest.NewServer(backend)
	t.Cleanup(upstream.Close)
	target, _ := url.Parse(upstream.URL)

	if o.capacity == 0 {
		o.capacity = 1000
	}
	if o.timeout == 0 {
		o.timeout = 5 * time.Second
	}
	if o.cooldown == 0 {
		o.cooldown = time.Minute
	}
	if o.limiter == nil {
		o.limiter = ratelimit.NewMemory()
	}
	if o.log == nil {
		o.log = io.Discard
	}
	retries := 1
	g := New(config.Config{
		Server:         config.Server{MaxBodyBytes: 1024, TrustedProxies: o.trusted},
		RateLimit:      ratelimit.Limit{Capacity: o.capacity, RefillPerSecond: 0.001},
		CircuitBreaker: config.CircuitBreaker{MaxFailures: 3, Cooldown: o.cooldown},
		Routes:         []config.Route{{Prefix: "/api", URLs: []*url.URL{target}, Retries: &retries, Timeout: o.timeout, Public: o.keys == nil}},
	}, o.keys, o.limiter, nil, metrics.NewGateway(), slog.New(slog.NewJSONHandler(o.log, nil)))
	server := httptest.NewServer(g)
	t.Cleanup(server.Close)
	return server, g
}

func do(t *testing.T, method, url string, body io.Reader, headers ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(data)
}

func wantStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d", resp.StatusCode, want)
	}
}

func status(code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
}

func TestProxiesRequestUnchanged(t *testing.T) {
	server, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.RequestURI(), body)
	}), options{})
	resp, body := do(t, "POST", server.URL+"/api/users/7?x=1", strings.NewReader("hi"))
	wantStatus(t, resp, http.StatusCreated)
	if body != "POST /api/users/7?x=1 hi" {
		t.Fatalf("backend saw %q", body)
	}
}

func TestRouting(t *testing.T) {
	server, _ := start(t, status(200), options{})
	for path, want := range map[string]int{
		"/api":              200,
		"/api/":             200,
		"/api/users/7":      200,
		"/api/v1..2":        200,
		"/api-admin":        404,
		"/other":            404,
		"/api/../admin":     400,
		"/api/%2e%2e/admin": 400,
		"/api/..%2fadmin":   400,
		"/api/..%5cadmin":   400,
		"/healthz":          200,
		"/readyz":           200,
	} {
		// http.NewRequest keeps these paths exactly as written.
		resp, _ := do(t, "GET", server.URL+path, nil)
		if resp.StatusCode != want {
			t.Errorf("%s: status = %d, want %d", path, resp.StatusCode, want)
		}
	}
}

func TestMostSpecificRouteWins(t *testing.T) {
	routes := []*route{{prefix: "/"}, {prefix: "/api"}, {prefix: "/api/v1/users"}, {prefix: "/api/v1"}}
	sortRoutes(routes)
	for path, want := range map[string]string{
		"/api/v1/users/7": "/api/v1/users",
		"/api/v1/orders":  "/api/v1",
		"/api/v2":         "/api",
		"/apix":           "/",
	} {
		if got := matchRoute(routes, path).prefix; got != want {
			t.Errorf("%s matched %s, want %s", path, got, want)
		}
	}
}

func TestRateLimitCannotBeDodged(t *testing.T) {
	server, _ := start(t, status(200), options{capacity: 3})
	allowed := 0
	var last *http.Response
	for i := range 10 {
		last, _ = do(t, "GET", server.URL+"/api", nil,
			"X-User-ID", fmt.Sprint(i), "X-Forwarded-For", fmt.Sprintf("1.1.1.%d", i))
		if last.StatusCode == 200 {
			allowed++
		}
	}
	if allowed != 3 {
		t.Fatalf("%d allowed, want 3 whatever the headers say", allowed)
	}
	wantStatus(t, last, http.StatusTooManyRequests)
	if last.Header.Get("Retry-After") == "" || last.Header.Get("X-RateLimit-Limit") != "3" {
		t.Errorf("rate limit headers are missing: %v", last.Header)
	}
}

func TestClientsBehindTrustedProxyAreLimitedSeparately(t *testing.T) {
	server, _ := start(t, status(200), options{
		capacity: 1, trusted: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	})
	for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		resp, _ := do(t, "GET", server.URL+"/api", nil, "X-Forwarded-For", ip)
		wantStatus(t, resp, 200)
	}
}

func TestSpoofedHeadersNeverReachBackend(t *testing.T) {
	seen := make(chan http.Header, 1)
	server, _ := start(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen <- r.Header }), options{})
	do(t, "GET", server.URL+"/api", nil,
		"X-User-ID", "admin", "X-Real-IP", "6.6.6.6", "X-Forwarded-For", "6.6.6.6",
		"X_User_ID", "admin", "X-Gateway-Client", "admin",
		"X-Forwarded-Proto", "https", "Connection", "X-Forwarded-For")
	h := <-seen
	for name := range h {
		if n := strings.ReplaceAll(strings.ToLower(name), "_", "-"); n == "x-user-id" || n == "x-real-ip" || n == "x-gateway-client" {
			t.Errorf("identity header %s got through", name)
		}
	}
	if got := h.Values("X-Forwarded-For"); len(got) != 1 || got[0] != "127.0.0.1" {
		t.Errorf("X-Forwarded-For = %v, want the real address", got)
	}
	if h.Get("X-Forwarded-Proto") != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want http", h.Get("X-Forwarded-Proto"))
	}
}

func TestLimiterOutageWithDenyPolicy(t *testing.T) {
	server, _ := start(t, status(200), options{limiter: brokenLimiter{}})
	resp, _ := do(t, "GET", server.URL+"/api", nil)
	wantStatus(t, resp, http.StatusServiceUnavailable)
}

type brokenLimiter struct{}

func (brokenLimiter) Allow(context.Context, string, ratelimit.Limit) (ratelimit.Decision, error) {
	return ratelimit.Decision{}, ratelimit.ErrUnavailable
}

func TestBreakerOpensAndRecovers(t *testing.T) {
	var healthy atomic.Bool
	var calls atomic.Int64
	server, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}), options{cooldown: 100 * time.Millisecond})

	for range 10 {
		resp, _ := do(t, "GET", server.URL+"/api", nil)
		wantStatus(t, resp, http.StatusServiceUnavailable)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("backend called %d times, want 3 before the breaker opened", n)
	}
	healthy.Store(true)
	time.Sleep(150 * time.Millisecond)
	for range 5 {
		resp, _ := do(t, "GET", server.URL+"/api", nil)
		wantStatus(t, resp, 200)
	}
}

func TestDeadBackendHidesInternalAddress(t *testing.T) {
	server, _ := start(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}), options{})
	resp, body := do(t, "GET", server.URL+"/api", nil)
	wantStatus(t, resp, http.StatusBadGateway)
	var e struct {
		Error struct {
			Code      string
			RequestID string `json:"request_id"`
		}
	}
	if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error.Code != "backend_error" || e.Error.RequestID == "" {
		t.Fatalf("unexpected body %q", body)
	}
	if strings.Contains(body, "127.0.0.1") {
		t.Fatal("the backend address leaked")
	}
}

func TestSlowBackendTimesOut(t *testing.T) {
	server, _ := start(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}), options{timeout: 50 * time.Millisecond})
	resp, _ := do(t, "GET", server.URL+"/api", nil)
	wantStatus(t, resp, http.StatusGatewayTimeout)
}

func TestBadClientsCannotOpenTheBreaker(t *testing.T) {
	server, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		if r.Method == "PUT" { // Never answers.
			<-r.Context().Done()
		}
	}), options{})

	for range 5 { // Too large, with the size declared and then hidden.
		resp, _ := do(t, "POST", server.URL+"/api", bytes.NewReader(make([]byte, 5000)))
		wantStatus(t, resp, http.StatusRequestEntityTooLarge)
		resp, _ = do(t, "POST", server.URL+"/api", io.MultiReader(bytes.NewReader(make([]byte, 5000))))
		wantStatus(t, resp, http.StatusRequestEntityTooLarge)
	}
	for range 5 { // Gives up waiting.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "PUT", server.URL+"/api", nil)
		if _, err := http.DefaultClient.Do(req); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a client timeout", err)
		}
		cancel()
	}
	for range 5 { // Promises more body than it sends.
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(conn, "POST /api HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\npartial")
		conn.Close()
	}
	time.Sleep(100 * time.Millisecond)
	resp, _ := do(t, "GET", server.URL+"/api", nil)
	wantStatus(t, resp, 200)
}

func TestStreamsResponses(t *testing.T) {
	release := make(chan struct{})
	server, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, "first")
		w.(http.Flusher).Flush()
		<-release
	}), options{})
	defer close(release)
	resp, err := http.Get(server.URL + "/api")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- s
	}()
	select {
	case got := <-line:
		if got != "first\n" {
			t.Fatalf("got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the response was buffered instead of streamed")
	}
}

func TestPanicBecomes500(t *testing.T) {
	server, _ := start(t, status(200), options{limiter: panickingLimiter{}})
	resp, body := do(t, "GET", server.URL+"/api", nil)
	wantStatus(t, resp, http.StatusInternalServerError)
	if strings.Contains(body, "secret detail") {
		t.Fatal("the panic message leaked")
	}
	resp, _ = do(t, "GET", server.URL+"/healthz", nil)
	wantStatus(t, resp, 200)
}

type panickingLimiter struct{}

func (panickingLimiter) Allow(context.Context, string, ratelimit.Limit) (ratelimit.Decision, error) {
	panic("secret detail")
}

func TestRequestIDAndLog(t *testing.T) {
	var log bytes.Buffer
	server, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "from-backend")
		fmt.Fprint(w, r.Header.Get("X-Request-ID"))
	}), options{log: &log})

	resp, body := do(t, "GET", server.URL+"/api?token=hunter2", nil, "X-Request-ID", "abcdef123456")
	if got := resp.Header.Values("X-Request-ID"); len(got) != 1 || got[0] != "abcdef123456" || body != got[0] {
		t.Errorf("request ID was not kept: header %v, backend saw %q", got, body)
	}
	resp, _ = do(t, "GET", server.URL+"/api", nil, "X-Request-ID", `bad"id with spaces`)
	if got := resp.Header.Get("X-Request-ID"); !validRequestID.MatchString(got) {
		t.Errorf("unsafe request ID %q was accepted", got)
	}
	server.Close() // Waits for the log lines.
	if strings.Contains(log.String(), "hunter2") {
		t.Error("the query string was logged")
	}
	if !strings.Contains(log.String(), `"status":200`) {
		t.Errorf("status is missing from the log: %s", log.String())
	}
}

func TestReadinessFailsWhileDraining(t *testing.T) {
	server, g := start(t, status(200), options{})
	g.StartDraining()
	resp, _ := do(t, "GET", server.URL+"/readyz", nil)
	wantStatus(t, resp, http.StatusServiceUnavailable)
	resp, _ = do(t, "GET", server.URL+"/healthz", nil)
	wantStatus(t, resp, 200)
}

func TestMetricsDescribeTraffic(t *testing.T) {
	server, g := start(t, status(200), options{capacity: 2})
	for range 3 {
		do(t, "GET", server.URL+"/api", nil)
	}
	do(t, "GET", server.URL+"/healthz", nil)
	do(t, "GET", server.URL+"/no-such-route-"+strings.Repeat("x", 50), nil)
	server.Close() // Waits until all requests have been counted.

	rec := httptest.NewRecorder()
	g.metrics.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{
		`gateway_requests_total{route="/api",client="",status="200"} 2`,
		`gateway_requests_total{route="/api",client="",status="429"} 1`,
		`gateway_request_duration_seconds_count{route="/api"} 3`,
		`gateway_requests_in_flight 0`,
		`,result="success"} 2`,
	} {
		if !strings.Contains(rec.Body.String(), want+"\n") {
			t.Errorf("missing %s in:\n%s", want, rec.Body)
		}
	}
	if strings.Contains(rec.Body.String(), "no-such-route") || strings.Contains(rec.Body.String(), `route=""`) {
		t.Error("requests outside any route were counted")
	}
}

func BenchmarkPipeline(b *testing.B) {
	upstream := httptest.NewServer(status(200))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	retries := 1
	g := New(config.Config{
		Server:         config.Server{MaxBodyBytes: 1024},
		RateLimit:      ratelimit.Limit{Capacity: 1e6, RefillPerSecond: 1e6},
		CircuitBreaker: config.CircuitBreaker{MaxFailures: 3, Cooldown: time.Second},
		Routes:         []config.Route{{Prefix: "/api", URLs: []*url.URL{target}, Retries: &retries, Timeout: time.Second, Public: true}},
	}, nil, ratelimit.NewMemory(), nil, metrics.NewGateway(), slog.New(slog.DiscardHandler))
	b.ReportAllocs()
	for b.Loop() {
		g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api", nil))
	}
}
