package ai

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"time"

	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/config"
)

// target is one provider's version of a model.
type target struct {
	provider    config.AIProvider
	model       string
	inputPrice  float64
	outputPrice float64
	breaker     *breaker.Breaker
}

// usage is the number of tokens a request took.
type usage struct {
	input, output int64
}

// amount is what the usage counts for in a budget. A price in dollars per
// million tokens is the same number in thousands of billionths per token.
func (t *target) amount(u usage) budget.Amount {
	nano := float64(u.input)*t.inputPrice*1000 + float64(u.output)*t.outputPrice*1000
	return budget.Amount{Tokens: u.input + u.output, NanoUSD: int64(math.Ceil(nano))}
}

func newTransport() *http.Transport {
	return &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
}

var (
	errNoProvider = errors.New("no provider could answer")
	errTimeout    = errors.New("the provider took too long")
	errClientGone = errors.New("the client closed the request")
)

// ask sends the request to the targets in order, until one of them accepts it.
// When the error is errTimeout or errClientGone, the target may have done, and
// charged for, some work.
func (h *Handler) ask(ctx context.Context, client context.Context, m *model, req *chatRequest, log *slog.Logger) (*target, *http.Response, error) {
	for i, t := range m.targets {
		report, err := t.breaker.Acquire()
		if err != nil {
			continue
		}
		resp, err := h.send(ctx, t, req)
		switch {
		case client.Err() != nil:
			report(breaker.Ignored)
			if err == nil {
				resp.Body.Close()
			}
			return t, nil, errClientGone
		case ctx.Err() != nil:
			report(breaker.Failure)
			if err == nil {
				resp.Body.Close()
			}
			return t, nil, errTimeout
		case err == nil && !providerFailed(resp.StatusCode):
			report(breaker.Success)
			h.metrics.AIRequests.Inc(m.name, t.provider.Name, "success")
			return t, resp, nil
		}

		report(breaker.Failure)
		h.metrics.AIRequests.Inc(m.name, t.provider.Name, "failure")
		attrs := []any{"provider", t.provider.Name, "provider_model", t.model, "more_targets", len(m.targets) - 1 - i}
		if err != nil {
			log.Warn("AI provider failed", append(attrs, "error", err)...)
			continue
		}
		// The body is not logged or passed on, because providers may repeat a
		// part of the API key in it.
		resp.Body.Close()
		log.Warn("AI provider failed", append(attrs, "status", resp.StatusCode)...)
	}
	return nil, nil, errNoProvider
}

// providerFailed separates problems of the provider, or of the gateway's account
// there, from mistakes in the client's request. Another provider can only help
// with the first kind.
func providerFailed(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return false
	default:
		return status != http.StatusOK
	}
}

func (h *Handler) send(ctx context.Context, t *target, req *chatRequest) (*http.Response, error) {
	body, err := req.encode(t)
	if err != nil {
		return nil, err
	}
	url := t.provider.URL.JoinPath("chat", "completions").String()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Nothing from the client's headers is passed on.
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("User-Agent", "api-gateway")
	if t.provider.APIKey != "" {
		out.Header.Set("Authorization", "Bearer "+t.provider.APIKey)
	}
	// Using the transport directly means that redirects are never followed, so
	// the provider's key cannot be sent anywhere else.
	return h.transport.RoundTrip(out)
}
