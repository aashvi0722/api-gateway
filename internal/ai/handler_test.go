package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/metrics"
)

const providerKey = "sk-provider-secret"

// provider is a fake AI provider that remembers the last request.
type provider struct {
	*httptest.Server
	calls atomic.Int64
	mu    sync.Mutex
	last  *http.Request
	body  map[string]any
}

func newProvider(t *testing.T, h http.HandlerFunc) *provider {
	t.Helper()
	p := &provider{}
	p.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		p.mu.Lock()
		p.last, p.body = r, nil
		_ = json.NewDecoder(r.Body).Decode(&p.body)
		p.mu.Unlock()
		h(w, r)
	}))
	p.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	p.Start()
	t.Cleanup(p.Close)
	return p
}

func answerWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "provider=1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const goodAnswer = `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`

func events(lines ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, line := range lines {
			fmt.Fprintf(w, "data: %s\n\n", line)
			_ = http.NewResponseController(w).Flush()
		}
	}
}

const (
	textEvent  = `{"choices":[{"delta":{"content":"hello"}}],"usage":null}`
	usageEvent = `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
)

// fixture is a gateway in front of some providers. The prices are 1 and 10
// dollars per million tokens.
type fixture struct {
	*httptest.Server
	handler *Handler
	ledger  *budget.Ledger
	metrics *metrics.Gateway
	log     *bytes.Buffer
	key     apikey.Key
	done    chan struct{} // Receives a value after every request.
}

func newFixture(t *testing.T, limit budget.Limit, providers ...*provider) *fixture {
	t.Helper()
	cfg := config.AI{Prefix: "/v1", DefaultBudget: limit, MaxOutputTokens: 100, Timeout: 2 * time.Second}
	m := config.AIModel{Name: "chat"}
	for i, p := range providers {
		u, _ := url.Parse(p.URL + "/v1")
		field := "max_tokens"
		if i == 1 {
			field = "max_completion_tokens"
		}
		name := fmt.Sprintf("p%d", i)
		cfg.Providers = append(cfg.Providers, config.AIProvider{Name: name, URL: u, APIKey: providerKey, OutputLimitField: field})
		in, out := 1.0, 10.0
		m.Targets = append(m.Targets, config.AITarget{Provider: name, Model: "real-" + name, InputPrice: &in, OutputPrice: &out})
	}
	cfg.Models = []config.AIModel{m}

	f := &fixture{
		ledger: budget.NewMemoryLedger(), metrics: metrics.NewGateway(), log: &bytes.Buffer{},
		key: apikey.Key{ID: "k", Name: "app"}, done: make(chan struct{}, 1000),
	}
	f.handler = New(cfg, config.CircuitBreaker{MaxFailures: 3, Cooldown: time.Minute}, &apikey.Store{}, f.ledger, f.metrics,
		slog.New(slog.NewJSONHandler(f.log, nil)))
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { f.done <- struct{}{} }()
		f.handler.Serve(w, r, f.key, "request-1")
	}))
	t.Cleanup(f.Close)
	return f
}

var plenty = budget.Limit{Tokens: 1e6, Period: budget.Day}

func (f *fixture) ask(t *testing.T, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", f.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw_client_key")
	req.Header.Set("OpenAI-Organization", "someone-else")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	<-f.done
	return resp, string(data)
}

func (f *fixture) used(t *testing.T) budget.Amount {
	t.Helper()
	used, _, err := f.ledger.Used(context.Background(), f.key.ID, budget.Day)
	if err != nil {
		t.Fatal(err)
	}
	return used
}

const question = `{"model":"chat","messages":[{"role":"user","content":"my private question"}]}`

func TestAnswersAndCharges(t *testing.T) {
	p := newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, plenty, p)
	resp, body := f.ask(t, question)
	if resp.StatusCode != 200 || body != goodAnswer || resp.Header.Get("X-Gateway-Provider") != "p0" {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Error("provider headers were passed on")
	}
	if p.last.URL.Path != "/v1/chat/completions" || p.last.Header.Get("Authorization") != "Bearer "+providerKey {
		t.Errorf("provider got %s with %q", p.last.URL.Path, p.last.Header.Get("Authorization"))
	}
	if p.last.Header.Get("OpenAI-Organization") != "" {
		t.Error("a client header reached the provider")
	}
	if p.body["model"] != "real-p0" || p.body["max_tokens"] != 100.0 {
		t.Errorf("provider got %v", p.body)
	}
	// 7 input tokens at $1 and 3 output tokens at $10 per million are $0.000037.
	if got := f.used(t); got != (budget.Amount{Tokens: 10, NanoUSD: 37_000}) {
		t.Errorf("charged %+v", got)
	}
	if strings.Contains(f.log.String(), "private") || strings.Contains(f.log.String(), providerKey) {
		t.Error("the log contains the question or the provider's key")
	}
	rec := httptest.NewRecorder()
	f.metrics.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	for _, want := range []string{
		`gateway_ai_tokens_total{client="app",model="chat",provider="p0",kind="output"} 3`,
		`gateway_ai_cost_usd_total{client="app",model="chat",provider="p0"} 3.7e-05`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing metric %s", want)
		}
	}
}

func TestStreaming(t *testing.T) {
	for _, tc := range []struct {
		name, options string
		wantReport    bool
	}{
		{"the report is hidden from clients that did not ask", ``, false},
		{"the report is passed on when asked for", `,"stream_options":{"include_usage":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProvider(t, events(textEvent, textEvent, usageEvent, "[DONE]"))
			f := newFixture(t, plenty, p)
			resp, body := f.ask(t, `{"model":"chat","stream":true,"messages":[{"role":"user","content":"x"}]`+tc.options+`}`)
			want := "data: " + textEvent + "\n\ndata: " + textEvent + "\n\n"
			if tc.wantReport {
				want += "data: " + usageEvent + "\n\n"
			}
			want += "data: [DONE]\n\n"
			if body != want || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				t.Errorf("got %q, want %q", body, want)
			}
			if got := f.used(t); got.Tokens != 10 {
				t.Errorf("charged %+v, want what the provider reported", got)
			}
			if options, _ := p.body["stream_options"].(map[string]any); options["include_usage"] != true {
				t.Error("the provider was not asked to report usage")
			}
		})
	}
}

func TestStreamArrivesWhileItIsWritten(t *testing.T) {
	release := make(chan struct{})
	p := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		events(textEvent)(w, r)
		<-release
	})
	f := newFixture(t, plenty, p)
	resp, err := http.Post(f.URL+"/v1/chat/completions", "", strings.NewReader(`{"model":"chat","stream":true,"messages":[{"content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buffer := make([]byte, len("data: "+textEvent))
	if _, err := io.ReadFull(resp.Body, buffer); err != nil || !strings.Contains(string(buffer), "hello") {
		t.Fatalf("got %q, %v before the stream ended", buffer, err)
	}
	close(release)
}

func TestSwitchesProvider(t *testing.T) {
	drop := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	leaky := `{"error":"wrong key ` + providerKey + `"}`
	for name, bad := range map[string]http.HandlerFunc{
		"connection lost": drop, "500": answerWith(500, "x"), "overloaded": answerWith(429, "x"),
		"wrong provider key": answerWith(401, leaky), "missing model": answerWith(404, "x"),
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://example.com", 307) },
	} {
		t.Run(name, func(t *testing.T) {
			first, second := newProvider(t, bad), newProvider(t, answerWith(200, goodAnswer))
			f := newFixture(t, plenty, first, second)
			for range 5 {
				resp, body := f.ask(t, question)
				if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "p1" {
					t.Fatalf("got %d %s from %s", resp.StatusCode, body, resp.Header.Get("X-Gateway-Provider"))
				}
			}
			if n := first.calls.Load(); n != 3 {
				t.Errorf("the broken provider was tried %d times, want 3 before it was skipped", n)
			}
			if second.body["max_completion_tokens"] != 100.0 || second.body["max_tokens"] != nil {
				t.Errorf("the second provider needs its own name for the limit: %v", second.body)
			}
			if got := f.used(t); got.Tokens != 50 {
				t.Errorf("charged %+v, want only the answers", got)
			}
			if strings.Contains(f.log.String(), providerKey) {
				t.Error("the provider's key was logged")
			}
		})
	}
}

func TestAllProvidersFail(t *testing.T) {
	leaky := answerWith(401, "wrong key "+providerKey)
	f := newFixture(t, plenty, newProvider(t, leaky), newProvider(t, leaky))
	resp, body := f.ask(t, question)
	if resp.StatusCode != 503 || !strings.Contains(body, "ai_unavailable") || strings.Contains(body, providerKey) {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if got := f.used(t); got != (budget.Amount{}) {
		t.Errorf("charged %+v for nothing", got)
	}
}

func TestClientMistakeIsReturnedAndFree(t *testing.T) {
	first, second := newProvider(t, answerWith(400, `{"error":"too long"}`)), newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, plenty, first, second)
	resp, body := f.ask(t, question)
	if resp.StatusCode != 400 || body != `{"error":"too long"}` || second.calls.Load() != 0 {
		t.Errorf("got %d %s, second provider called %d times", resp.StatusCode, body, second.calls.Load())
	}
	if got := f.used(t); got != (budget.Amount{}) {
		t.Errorf("charged %+v", got)
	}
}

func TestRefusesRequests(t *testing.T) {
	p := newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, plenty, p)
	message := `"messages":[{"role":"user","content":"x"}]`
	for name, tc := range map[string]struct {
		body   string
		status int
		want   string
	}{
		"not JSON":                  {`hello`, 400, "JSON object"},
		"null":                      {`null`, 400, "JSON object"},
		"no messages":               {`{"model":"chat"}`, 400, "messages"},
		"empty messages":            {`{"model":"chat","messages":[]}`, 400, "messages"},
		"unknown model":             {`{"model":"gpt-expensive",` + message + `}`, 404, "model_not_found"},
		"provider's own name":       {`{"model":"real-p0",` + message + `}`, 404, "model_not_found"},
		"wrong type":                {`{"model":5,` + message + `}`, 400, "wrong type"},
		"answer too long":           {`{"model":"chat","max_tokens":101,` + message + `}`, 400, "between 1 and 100"},
		"answer too long, new name": {`{"model":"chat","max_completion_tokens":101,` + message + `}`, 400, "between 1 and 100"},
		"negative limit":            {`{"model":"chat","max_tokens":-5,` + message + `}`, 400, "between 1 and 100"},
		"many answers":              {`{"model":"chat","n":50,` + message + `}`, 400, `n`},
		"pricier service":           {`{"model":"chat","service_tier":"priority",` + message + `}`, 400, "service_tier"},
		// Some providers ignore upper and lower case in field names.
		"disguised limit": {`{"model":"chat","MAX_TOKENS":99999,` + message + `}`, 400, "MAX_TOKENS"},
		"disguised model": {`{"model":"chat","Model":"gpt-expensive",` + message + `}`, 400, "Model"},
	} {
		if resp, body := f.ask(t, tc.body); resp.StatusCode != tc.status || !strings.Contains(body, tc.want) {
			t.Errorf("%s: got %d %s, want %d %s", name, resp.StatusCode, body, tc.status, tc.want)
		}
	}
	if p.calls.Load() != 0 {
		t.Error("a refused request reached the provider")
	}
	if got := f.used(t); got != (budget.Amount{}) {
		t.Errorf("charged %+v for refused requests", got)
	}
}

func TestBudgetStopsSpending(t *testing.T) {
	p := newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, budget.Limit{Tokens: 150, Period: budget.Day}, p)
	answered := 0
	var last *http.Response
	var body string
	for range 20 {
		if last, body = f.ask(t, question); last.StatusCode == 200 {
			answered++
		}
	}
	if used := f.used(t).Tokens; answered == 0 || used > 150 || used != int64(answered)*10 {
		t.Errorf("%d answers used %d of 150 tokens", answered, used)
	}
	if last.StatusCode != 429 || !strings.Contains(body, "budget_exceeded") || last.Header.Get("Retry-After") == "" {
		t.Errorf("got %d %s", last.StatusCode, body)
	}

	// The key's own budget replaces the default one.
	f.key.Budget = &budget.Limit{USD: 0.01, Period: budget.Day}
	if resp, body := f.ask(t, question); resp.StatusCode != 200 {
		t.Errorf("got %d %s with a larger budget", resp.StatusCode, body)
	}
}

func TestParallelRequestsShareOneBudget(t *testing.T) {
	arrived := make(chan struct{}, 100)
	release := make(chan struct{})
	p := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		answerWith(200, goodAnswer)(w, r)
	})
	f := newFixture(t, budget.Limit{Tokens: 300, Period: budget.Day}, p) // Room for 2 at a time.
	var refused atomic.Int64
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			resp, err := http.Post(f.URL+"/v1/chat/completions", "", strings.NewReader(question))
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == 429 {
					refused.Add(1)
				}
			}
		})
	}
	<-arrived
	<-arrived
	for range 200 {
		if refused.Load() == 28 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	wg.Wait()
	if p.calls.Load() != 2 || refused.Load() != 28 {
		t.Errorf("%d requests reached the provider and %d were refused, want 2 and 28", p.calls.Load(), refused.Load())
	}
}

func TestHangingUpEarlyIsNotFree(t *testing.T) {
	for name, stream := range map[string]bool{"before the answer": false, "during the stream": true} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if stream {
					events(textEvent)(w, r)
				}
				<-r.Context().Done()
			})
			f := newFixture(t, plenty, p)
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			body := fmt.Sprintf(`{"model":"chat","stream":%v,"max_tokens":60,"messages":[{"role":"user","content":"x"}]}`, stream)
			req, _ := http.NewRequestWithContext(ctx, "POST", f.URL+"/v1/chat/completions", strings.NewReader(body))
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, err = io.ReadAll(resp.Body)
				resp.Body.Close()
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v", err)
			}
			<-f.done
			if got := f.used(t); got.Tokens < 60 {
				t.Errorf("charged %+v, want at least the 60 tokens it could have cost", got)
			}
		})
	}
}

func TestProviderCutsStreamOff(t *testing.T) {
	p := newProvider(t, func(w http.ResponseWriter, r *http.Request) {
		events(textEvent)(w, r)
		panic(http.ErrAbortHandler)
	})
	f := newFixture(t, plenty, p)
	_, body := f.ask(t, `{"model":"chat","stream":true,"messages":[{"content":"x"}]}`)
	if !strings.Contains(body, "hello") || !strings.Contains(body, "ai_stream_interrupted") {
		t.Errorf("the client was not told: %q", body)
	}
}

func TestSlowProviderTimesOut(t *testing.T) {
	p := newProvider(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	spare := newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, plenty, p, spare)
	f.handler.timeout = 100 * time.Millisecond
	if resp, body := f.ask(t, question); resp.StatusCode != 504 || !strings.Contains(body, "ai_timeout") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if spare.calls.Load() != 0 {
		t.Error("the question was asked, and paid for, twice")
	}
}

func TestMissingReportIsEstimated(t *testing.T) {
	long := strings.Repeat("word ", 60)
	for name, h := range map[string]http.HandlerFunc{
		"plain":  answerWith(200, `{"choices":[{"message":{"content":"`+long+`"}}]}`),
		"stream": events(`{"choices":[{"delta":{"content":"`+long+`"}}]}`, "[DONE]"),
	} {
		f := newFixture(t, plenty, newProvider(t, h))
		f.ask(t, question)
		if got := f.used(t).Tokens; got < 100 {
			t.Errorf("%s: charged %d tokens for 60 words, want a careful estimate", name, got)
		}
	}
}

func TestInputGuessIsCareful(t *testing.T) {
	guess := func(content string) int64 {
		req, err := parseChat([]byte(`{"model":"m","messages":[{"role":"user","content":`+content+`}]}`), 10)
		if err != nil {
			t.Fatal(err)
		}
		return req.inputGuess
	}
	long := strings.Repeat("a", 90_000)
	if g := guess(`"https://` + long + `"`); g < 30_000 {
		t.Errorf("text that looks like a link was guessed at %d tokens", g)
	}
	if g := guess(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + long + `"}}]`); g < tokensPerFile || g > 2*tokensPerFile {
		t.Errorf("an image was guessed at %d tokens", g)
	}
}

func TestLedgerOutageStopsSpending(t *testing.T) {
	p := newProvider(t, answerWith(200, goodAnswer))
	f := newFixture(t, plenty, p)
	f.handler.ledger = budget.NewRedisLedger(brokenRedis())
	if resp, body := f.ask(t, question); resp.StatusCode != 503 || !strings.Contains(body, "budget_unavailable") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if p.calls.Load() != 0 {
		t.Error("money was spent without a working budget")
	}
}

func TestOtherEndpoints(t *testing.T) {
	f := newFixture(t, budget.Limit{Tokens: 500, Period: budget.Day}, newProvider(t, answerWith(200, goodAnswer)))
	f.ask(t, question)
	for _, tc := range []struct {
		method, path string
		status       int
		want         string
	}{
		{"GET", "/v1/models", 200, `"id":"chat"`},
		{"GET", "/v1/usage", 200, `"tokens":{"used":10,"limit":500}`},
		{"GET", "/v1/usage", 200, `"limit":null`},
		{"GET", "/v1/chat/completions", 405, "method_not_allowed"},
		{"POST", "/v1/images/generations", 404, "unknown_endpoint"},
		{"GET", "/v1", 404, "unknown_endpoint"},
	} {
		req, _ := http.NewRequest(tc.method, f.URL+tc.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != tc.status || !strings.Contains(string(data), tc.want) {
			t.Errorf("%s %s: got %d %s", tc.method, tc.path, resp.StatusCode, data)
		}
	}
}
