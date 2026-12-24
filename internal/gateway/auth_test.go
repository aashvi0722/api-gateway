package gateway

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

// issue returns a store that holds the given keys, and their secrets.
func issue(t *testing.T, keys ...apikey.Key) (*apikey.Store, []string) {
	t.Helper()
	var secrets []string
	for i := range keys {
		var secret string
		keys[i], secret = apikey.Generate(keys[i])
		secrets = append(secrets, secret)
	}
	path := filepath.Join(t.TempDir(), "keys.yaml")
	if err := apikey.WriteFile(path, keys); err != nil {
		t.Fatal(err)
	}
	store := &apikey.Store{}
	if err := store.Load(path); err != nil {
		t.Fatal(err)
	}
	return store, secrets
}

func TestProtectedRouteNeedsValidKey(t *testing.T) {
	store, secrets := issue(t,
		apikey.Key{Name: "good", Routes: []string{"/api"}},
		apikey.Key{Name: "elsewhere", Routes: []string{"/other"}})
	calls := 0
	server, _ := start(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }), options{keys: store})

	for _, tc := range []struct {
		name    string
		headers []string
		status  int
		code    string
	}{
		{"no key", nil, 401, "missing_api_key"},
		{"key for the backend only", []string{"Authorization", "Bearer sk-123"}, 401, "missing_api_key"},
		{"wrong key", []string{"X-API-Key", "gw_x_y"}, 401, "invalid_api_key"},
		{"wrong route", []string{"X-API-Key", secrets[1]}, 403, "route_forbidden"},
	} {
		resp, body := do(t, "GET", server.URL+"/api", nil, tc.headers...)
		if resp.StatusCode != tc.status || !strings.Contains(body, tc.code) {
			t.Errorf("%s: got %d %s, want %d %s", tc.name, resp.StatusCode, body, tc.status, tc.code)
		}
	}
	resp, _ := do(t, "GET", server.URL+"/api?api_key="+secrets[0], nil)
	wantStatus(t, resp, 401) // Keys in URLs are never accepted.
	if calls != 0 {
		t.Fatalf("%d refused requests reached the backend", calls)
	}
	for _, headers := range [][]string{
		{"X-API-Key", secrets[0]},
		{"Authorization", "Bearer " + secrets[0]},
		{"Authorization", "bearer " + secrets[0]},
	} {
		resp, _ := do(t, "GET", server.URL+"/api", nil, headers...)
		wantStatus(t, resp, 200)
	}
}

func TestBackendSeesClientNameButNotTheKey(t *testing.T) {
	store, secrets := issue(t, apikey.Key{Name: "mobile-app", Routes: []string{"*"}})
	seen := make(chan http.Header, 1)
	backend := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen <- r.Header })
	protected, _ := start(t, backend, options{keys: store})
	public, _ := start(t, backend, options{})

	for _, tc := range []struct {
		name, url string
		headers   []string
		client    string
		forwarded string // The Authorization header the backend should get.
	}{
		{"bearer", protected.URL, []string{"Authorization", "Bearer " + secrets[0]}, "mobile-app", ""},
		{"header, with a token for the backend", protected.URL,
			[]string{"X-API-Key", secrets[0], "Authorization", "Bearer backend-token"}, "mobile-app", "Bearer backend-token"},
		{"forged name", protected.URL,
			[]string{"X-API-Key", secrets[0], "X-Gateway-Client", "admin"}, "mobile-app", ""},
		{"key sent to a public route", public.URL, []string{"Authorization", "Bearer " + secrets[0]}, "", ""},
		{"second authorization value", public.URL,
			[]string{"Authorization", "Basic abc", "Authorization", "Bearer " + secrets[0]}, "", ""},
	} {
		resp, _ := do(t, "GET", tc.url+"/api", nil, tc.headers...)
		wantStatus(t, resp, 200)
		h := <-seen
		if strings.Contains(fmt.Sprint(h), secrets[0]) {
			t.Errorf("%s: the API key reached the backend", tc.name)
		}
		if got := h.Values("X-Gateway-Client"); strings.Join(got, ",") != tc.client {
			t.Errorf("%s: client = %v, want %q", tc.name, got, tc.client)
		}
		if got := h.Get("Authorization"); got != tc.forwarded {
			t.Errorf("%s: Authorization = %q, want %q", tc.name, got, tc.forwarded)
		}
	}
}

func TestEachKeyHasItsOwnLimit(t *testing.T) {
	store, secrets := issue(t,
		apikey.Key{Name: "small", Routes: []string{"*"}, RateLimit: &ratelimit.Limit{Capacity: 1, RefillPerSecond: 0.001}},
		apikey.Key{Name: "default", Routes: []string{"*"}})
	server, _ := start(t, status(200), options{keys: store, capacity: 3})
	for i, want := range map[int]int{0: 1, 1: 3} {
		allowed := 0
		for range 10 {
			if resp, _ := do(t, "GET", server.URL+"/api", nil, "X-API-Key", secrets[i]); resp.StatusCode == 200 {
				allowed++
			}
		}
		if allowed != want {
			t.Errorf("key %d: %d allowed, want %d", i, allowed, want)
		}
	}
}

func TestGuessingKeysIsRateLimitedWithoutHurtingRealOnes(t *testing.T) {
	store, secrets := issue(t, apikey.Key{Name: "real", Routes: []string{"*"}})
	server, _ := start(t, status(200), options{keys: store, capacity: 3})
	var last *http.Response
	for i := range 6 {
		last, _ = do(t, "GET", server.URL+"/api", nil, "X-API-Key", fmt.Sprintf("gw_guess_%d", i))
	}
	wantStatus(t, last, http.StatusTooManyRequests)
	resp, _ := do(t, "GET", server.URL+"/api", nil, "X-API-Key", secrets[0])
	wantStatus(t, resp, 200) // Same address, valid key.
}

func TestLogNamesTheClientButNotTheKey(t *testing.T) {
	store, secrets := issue(t, apikey.Key{Name: "mobile-app", Routes: []string{"*"}})
	var log bytes.Buffer
	server, _ := start(t, status(200), options{keys: store, log: &log})
	do(t, "GET", server.URL+"/api", nil, "X-API-Key", secrets[0])
	server.Close() // Waits for the log lines.
	if !strings.Contains(log.String(), `"client":"mobile-app"`) {
		t.Errorf("the client name is missing from the log: %s", log.String())
	}
	if strings.Contains(log.String(), secrets[0]) {
		t.Error("the API key was logged")
	}
}
