// Package ai offers an OpenAI-compatible API in front of one or more AI providers.
// It keeps the providers' keys secret, enforces budgets, records costs, and
// switches to another provider when one fails.
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/metrics"
	"github.com/aashvi0722/api-gateway/internal/respond"
)

const (
	// maxAnswerBytes is the longest answer accepted that is not a stream.
	maxAnswerBytes = 16 << 20
	// writeGrace is the time to send the last bytes after a provider timeout.
	writeGrace = 30 * time.Second
)

// Handler answers requests below the configured prefix.
type Handler struct {
	prefix        string
	models        []*model
	defaultBudget budget.Limit
	maxOutput     int64
	timeout       time.Duration
	transport     http.RoundTripper
	ledger        *budget.Ledger
	metrics       *metrics.Gateway
	log           *slog.Logger
}

type model struct {
	name    string
	targets []*target
}

// New returns a handler for a validated configuration.
func New(cfg config.AI, cb config.CircuitBreaker, keys *apikey.Store, ledger *budget.Ledger, m *metrics.Gateway, log *slog.Logger) *Handler {
	h := &Handler{
		prefix:        cfg.Prefix,
		defaultBudget: cfg.DefaultBudget,
		maxOutput:     cfg.MaxOutputTokens,
		timeout:       cfg.Timeout,
		transport:     newTransport(),
		ledger:        ledger,
		metrics:       m,
		log:           log,
	}
	for _, mc := range cfg.Models {
		mod := &model{name: mc.Name}
		for _, tc := range mc.Targets {
			t := &target{
				provider:    cfg.Provider(tc.Provider),
				model:       tc.Model,
				inputPrice:  *tc.InputPrice,
				outputPrice: *tc.OutputPrice,
			}
			t.breaker = breaker.New(cb.MaxFailures, cb.Cooldown, func(from, to breaker.State) {
				log.Warn("AI circuit breaker changed state", "model", mc.Name, "provider", tc.Provider, "from", from, "to", to)
			})
			mod.targets = append(mod.targets, t)
			for _, result := range []string{"success", "failure"} {
				m.AIRequests.Add(0, mc.Name, tc.Provider, result)
			}
		}
		h.models = append(h.models, mod)
	}
	// Prometheus ignores the first value of a new series, so a key's first request
	// would be missing if its series did not start at 0.
	m.BeforeScrape(func() {
		for _, key := range keys.Keys() {
			if key.CanAccess(cfg.Prefix) {
				h.showZero(key.Name)
			}
		}
	})
	return h
}

func (h *Handler) showZero(client string) {
	for _, m := range h.models {
		for _, t := range m.targets {
			h.metrics.AITokens.Add(0, client, m.name, t.provider.Name, "input")
			h.metrics.AITokens.Add(0, client, m.name, t.provider.Name, "output")
			h.metrics.AICost.Add(0, client, m.name, t.provider.Name)
		}
	}
}

// Serve answers one request that has already been authenticated.
func (h *Handler) Serve(w http.ResponseWriter, r *http.Request, key apikey.Key, requestID string) {
	c := &call{Handler: h, w: w, r: r, key: key, requestID: requestID, limit: h.defaultBudget}
	if key.Budget != nil {
		c.limit = *key.Budget
	}
	endpoints := map[string]struct {
		method string
		serve  func()
	}{
		"/chat/completions": {http.MethodPost, c.chat},
		"/models":           {http.MethodGet, c.listModels},
		"/usage":            {http.MethodGet, c.showUsage},
	}
	endpoint, ok := endpoints[strings.TrimPrefix(r.URL.Path, h.prefix)]
	switch {
	case !ok:
		c.fail(http.StatusNotFound, "unknown_endpoint", "This gateway offers /chat/completions, /models and /usage.")
	case r.Method != endpoint.method:
		w.Header().Set("Allow", endpoint.method)
		c.fail(http.StatusMethodNotAllowed, "method_not_allowed", "Use "+endpoint.method+" here.")
	default:
		endpoint.serve()
	}
}

// call is the state of one request.
type call struct {
	*Handler
	w         http.ResponseWriter
	r         *http.Request
	key       apikey.Key
	requestID string
	limit     budget.Limit
}

func (c *call) fail(status int, code, message string) {
	respond.Error(c.w, c.requestID, status, code, message)
}

func (c *call) chat() {
	body, err := io.ReadAll(c.r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.fail(http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large.")
		} else {
			c.fail(http.StatusBadRequest, "invalid_body", "The request body could not be read.")
		}
		return
	}
	c.allowTime()

	req, err := parseChat(body, c.maxOutput)
	if err != nil {
		c.fail(http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	m := c.findModel(req.model)
	if m == nil {
		c.fail(http.StatusNotFound, "model_not_found", "This model does not exist. See /models for the ones that do.")
		return
	}

	reservation, err := c.ledger.Reserve(c.r.Context(), c.key.ID, c.limit, m.mostExpensive(usage{req.inputGuess, req.maxOutput}))
	var exceeded *budget.ExceededError
	switch {
	case errors.As(err, &exceeded):
		c.w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(time.Until(exceeded.Resets).Seconds()))))
		c.fail(http.StatusTooManyRequests, "budget_exceeded", exceeded.Error())
		return
	case err != nil:
		// Without the ledger, spending could not be limited.
		c.log.Error("budget check failed", "request_id", c.requestID, "error", err)
		c.fail(http.StatusServiceUnavailable, "budget_unavailable", "The service is temporarily unavailable.")
		return
	}

	bill := c.answer(req, m)
	c.settle(reservation, m, bill)
}

// allowTime replaces the server's time limits, which are too short for AI answers.
func (c *call) allowTime() {
	control := http.NewResponseController(c.w)
	_ = control.SetReadDeadline(time.Time{}) // Not supported in some tests.
	_ = control.SetWriteDeadline(time.Now().Add(c.timeout + writeGrace))
}

func (h *Handler) findModel(name string) *model {
	for _, m := range h.models {
		if m.name == name {
			return m
		}
	}
	return nil
}

// mostExpensive returns the highest price that any target could ask for u.
func (m *model) mostExpensive(u usage) budget.Amount {
	var highest budget.Amount
	for _, t := range m.targets {
		a := t.amount(u)
		highest = budget.Amount{Tokens: a.Tokens, NanoUSD: max(highest.NanoUSD, a.NanoUSD)}
	}
	return highest
}

// bill says what a request must be charged. The target is nil if no provider did
// any work.
type bill struct {
	target    *target
	usage     usage
	estimated bool // The provider did not say how many tokens it used.
}

// answer gets an answer from a provider and passes it on to the client.
func (c *call) answer(req *chatRequest, m *model) bill {
	ctx, cancel := context.WithTimeout(c.r.Context(), c.timeout)
	defer cancel()
	t, resp, err := c.ask(ctx, c.r.Context(), m, req, c.log.With("request_id", c.requestID, "model", m.name))

	// If the work was cut short, its cost is unknown, and hidden reasoning can make
	// it much higher than what was sent. Charging the most it could be stops
	// clients from getting cheap answers by hanging up early.
	worst := bill{t, usage{req.inputGuess, req.maxOutput}, true}
	switch {
	case errors.Is(err, errNoProvider):
		c.fail(http.StatusServiceUnavailable, "ai_unavailable", "No AI provider can answer right now. Try again later.")
		return bill{}
	case errors.Is(err, errTimeout):
		c.fail(http.StatusGatewayTimeout, "ai_timeout", "The AI provider took too long to answer.")
		return worst
	case err != nil:
		return worst // The client is gone, so there is nobody to answer.
	}
	defer resp.Body.Close()

	c.w.Header().Set("X-Gateway-Provider", t.provider.Name)
	if resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return c.stream(req, t, resp, worst)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil || len(data) > maxAnswerBytes {
		c.fail(http.StatusBadGateway, "ai_error", "The AI provider's answer could not be read.")
		return worst
	}
	c.w.Header().Set("Content-Type", "application/json")
	c.w.Header().Set("Cache-Control", "no-store")
	c.w.Header().Set("X-Content-Type-Options", "nosniff")
	c.w.WriteHeader(resp.StatusCode)
	_, _ = c.w.Write(data)
	if resp.StatusCode != http.StatusOK {
		return bill{} // The provider refused the request.
	}

	var answer struct {
		Usage *usageReport `json:"usage"`
	}
	if json.Unmarshal(data, &answer) == nil && answer.Usage.valid() {
		return bill{target: t, usage: usage{answer.Usage.PromptTokens, answer.Usage.CompletionTokens}}
	}
	return bill{t, usage{req.inputGuess, int64(len(data)) / bytesPerToken}, true}
}

func (c *call) stream(req *chatRequest, t *target, resp *http.Response, worst bill) bill {
	c.w.Header().Set("Content-Type", "text/event-stream")
	c.w.Header().Set("Cache-Control", "no-store")
	c.w.WriteHeader(http.StatusOK)

	result, err := copyStream(c.w, http.NewResponseController(c.w).Flush, resp.Body, req.wantsUsage)
	if err != nil && c.r.Context().Err() == nil {
		// The status has been sent, so all that is left is to say it in the stream.
		c.log.Warn("AI stream was interrupted", "request_id", c.requestID, "provider", t.provider.Name, "error", err)
		_, _ = io.WriteString(c.w, `data: {"error":{"code":"ai_stream_interrupted","message":"The answer was cut off."}}`+"\n\n")
	}
	switch {
	case result.reported != nil:
		return bill{target: t, usage: usage{result.reported.PromptTokens, result.reported.CompletionTokens}}
	case err != nil:
		return worst
	default:
		return bill{t, usage{req.inputGuess, result.guess}, true}
	}
}

// settle corrects the reservation and records the cost.
func (c *call) settle(reservation *budget.Reservation, m *model, b bill) {
	var actual budget.Amount
	if b.target != nil {
		actual = b.target.amount(b.usage)
		provider := b.target.provider.Name
		c.metrics.AITokens.Add(float64(b.usage.input), c.key.Name, m.name, provider, "input")
		c.metrics.AITokens.Add(float64(b.usage.output), c.key.Name, m.name, provider, "output")
		c.metrics.AICost.Add(actual.USD(), c.key.Name, m.name, provider)
		// Neither the question nor the answer is ever logged.
		c.log.Info("AI request", "request_id", c.requestID, "client", c.key.Name, "model", m.name, "provider", provider,
			"input_tokens", b.usage.input, "output_tokens", b.usage.output, "cost_usd", actual.USD(), "estimated", b.estimated)
	}
	if err := reservation.Settle(c.r.Context(), actual); err != nil {
		c.log.Error("budget was not corrected, so the full reservation stays charged",
			"request_id", c.requestID, "client", c.key.Name, "error", err)
	}
}

func (c *call) listModels() {
	type entry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	list := []entry{}
	for _, m := range c.models {
		list = append(list, entry{ID: m.name, Object: "model", OwnedBy: "gateway"})
	}
	respond.JSON(c.w, http.StatusOK, map[string]any{"object": "list", "data": list})
}

// showUsage lets the owner of a key see how much of its budget is left.
func (c *call) showUsage() {
	used, resets, err := c.ledger.Used(c.r.Context(), c.key.ID, c.limit.Period)
	if err != nil {
		c.log.Error("budget lookup failed", "request_id", c.requestID, "error", err)
		c.fail(http.StatusServiceUnavailable, "budget_unavailable", "The service is temporarily unavailable.")
		return
	}
	type share struct {
		Used  float64  `json:"used"`
		Limit *float64 `json:"limit"` // Null means no limit.
	}
	orNull := func(limit float64) *float64 {
		if limit == 0 {
			return nil
		}
		return &limit
	}
	respond.JSON(c.w, http.StatusOK, map[string]any{
		"period":    c.limit.Period,
		"resets_at": resets,
		"tokens":    share{float64(used.Tokens), orNull(float64(c.limit.Tokens))},
		"usd":       share{used.USD(), orNull(c.limit.USD)},
	})
}
