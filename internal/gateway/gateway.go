// Package gateway is the HTTP pipeline every request passes through:
// request ID, logging, panic recovery, routing, API key check, rate limiting, then
// a proxy protected by a circuit breaker.
package gateway

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/clientip"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

// Gateway is an http.Handler.
type Gateway struct {
	handler      http.Handler
	routes       []*route
	keys         *apikey.Store
	limiter      ratelimit.Limiter
	defaultLimit ratelimit.Limit
	clients      *clientip.Resolver
	maxBodyBytes int64
	log          *slog.Logger
	draining     atomic.Bool
}

// New builds the pipeline from a validated configuration.
func New(cfg config.Config, keys *apikey.Store, limiter ratelimit.Limiter, log *slog.Logger) *Gateway {
	g := &Gateway{
		keys:         keys,
		limiter:      limiter,
		defaultLimit: cfg.RateLimit,
		clients:      clientip.NewResolver(cfg.Server.TrustedProxies),
		maxBodyBytes: cfg.Server.MaxBodyBytes,
		log:          log,
	}
	for _, rc := range cfg.Routes {
		b := breaker.New(cfg.CircuitBreaker.MaxFailures, cfg.CircuitBreaker.Cooldown,
			func(from, to breaker.State) {
				log.Warn("circuit breaker changed state", "route", rc.Prefix, "from", from, "to", to)
			})
		g.routes = append(g.routes, &route{prefix: rc.Prefix, public: rc.Public, handler: newProxy(rc, b, log)})
	}
	sortRoutes(g.routes)

	g.handler = g.observe(g.recoverPanics(http.HandlerFunc(g.dispatch)))
	return g
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.handler.ServeHTTP(w, r)
}

// StartDraining makes the readiness check fail, so that load balancers stop
// sending new traffic before shutdown.
func (g *Gateway) StartDraining() {
	g.draining.Store(true)
}

func (g *Gateway) dispatch(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		writeStatus(w, http.StatusOK, "ok")
		return
	case "/readyz":
		if g.draining.Load() {
			writeStatus(w, http.StatusServiceUnavailable, "draining")
			return
		}
		writeStatus(w, http.StatusOK, "ready")
		return
	}

	if hasDotSegment(r.URL.Path) {
		writeError(w, r, http.StatusBadRequest, "invalid_path", "The request path is not valid.")
		return
	}
	route := matchRoute(g.routes, r.URL.Path)
	if route == nil {
		writeError(w, r, http.StatusNotFound, "route_not_found", "No route matches this path.")
		return
	}
	infoFrom(r).route = route.prefix

	if !g.admit(w, r, route) {
		return
	}
	if r.ContentLength > g.maxBodyBytes {
		writeError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large.")
		return
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, g.maxBodyBytes)
	}
	route.handler.ServeHTTP(w, r)
}

// allow applies a rate limit and answers the request itself when it is over.
func (g *Gateway) allow(w http.ResponseWriter, r *http.Request, key string, limit ratelimit.Limit) bool {
	decision, err := g.limiter.Allow(r.Context(), key, limit)
	if err != nil {
		if !errors.Is(err, ratelimit.ErrUnavailable) {
			g.log.Error("rate limit check failed", "error", err)
		}
		writeError(w, r, http.StatusServiceUnavailable, "limiter_unavailable", "The service is temporarily unavailable.")
		return false
	}
	w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit.Capacity))
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(decision.Remaining))
	if !decision.Allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(decision.RetryAfter.Seconds()))))
		writeError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again later.")
		return false
	}
	return true
}

// requestInfo is filled in as a request moves through the pipeline.
type requestInfo struct {
	id     string
	client netip.Addr
	proto  string
	route  string
	key    apikey.Key // Empty on public routes.
	start  time.Time
}
