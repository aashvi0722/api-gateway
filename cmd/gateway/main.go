// Command gateway runs the API gateway and manages its API keys.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/gateway"
	"github.com/aashvi0722/api-gateway/internal/metrics"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
	"github.com/aashvi0722/api-gateway/internal/reload"
)

const (
	maxHeaderBytes = 64 << 10
	reloadInterval = 5 * time.Second
)

// version is set when a release is built.
var version = "dev"

const usage = `Usage:
  gateway [flags]                    run the gateway
  gateway [flags] keys create|list|revoke

Flags:
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out, messages io.Writer) error {
	flags := flag.NewFlagSet("gateway", flag.ContinueOnError)
	configPath := flags.String("config", "configs/gateway.yaml", "path to the configuration file")
	validate := flags.Bool("validate", false, "check the configuration and exit")
	healthcheck := flags.Bool("healthcheck", false, "check a running gateway and exit")
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.SetOutput(messages)
	flags.Usage = func() {
		fmt.Fprint(messages, usage)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if *showVersion {
		fmt.Fprintln(out, version)
		return nil
	}
	cfg, err := config.Load(*configPath, getenv)
	if err != nil {
		return err
	}
	switch {
	case *validate:
		fmt.Fprintln(out, "configuration is valid")
		return nil
	case *healthcheck:
		return checkHealth(ctx, cfg.Server)
	case flags.Arg(0) == "keys":
		return manageKeys(cfg, flags.Args()[1:], out, messages)
	case flags.NArg() > 0:
		return fmt.Errorf("unknown command %q", flags.Arg(0))
	}

	log := slog.New(slog.NewJSONHandler(out, nil))
	keys, err := loadKeys(ctx, cfg.Auth.KeysFile, log)
	if err != nil {
		return err
	}

	m := metrics.NewGateway()
	client := connectRedis(ctx, cfg.Redis, log)
	if client != nil {
		defer client.Close()
	}
	g := gateway.New(cfg, keys, newLimiter(cfg, client, m, log), newLedger(cfg, client, log), m, log)
	g.CheckBackends(ctx)
	stopMetrics, err := serveMetrics(cfg.Metrics.Listen, m, log)
	if err != nil {
		return err
	}
	defer stopMetrics()
	return serve(ctx, cfg.Server, g, log)
}

// loadKeys reads the key file and keeps following its changes.
func loadKeys(ctx context.Context, path string, log *slog.Logger) (*apikey.Store, error) {
	keys := &apikey.Store{}
	if path == "" {
		return keys, nil
	}
	watcher := reload.NewWatcher(path)
	exists, err := keys.LoadInitial(path)
	if err != nil {
		return nil, err
	}
	if !exists {
		log.Warn("the key file does not exist yet, so only public routes can be used", "file", path)
	}
	go watcher.Run(ctx, reloadInterval, log, func() error { return keys.Load(path) })
	return keys, nil
}

// connectRedis returns nil when Redis is not configured.
func connectRedis(ctx context.Context, cfg config.Redis, log *slog.Logger) *redis.Client {
	if cfg.Addr == "" {
		return nil
	}
	options := &redis.Options{
		Addr:                  cfg.Addr,
		Username:              cfg.Username,
		Password:              cfg.Password,
		ContextTimeoutEnabled: true,
		MaxRetries:            -1, // Failing over is faster than retrying.
		DialTimeout:           time.Second,
	}
	if cfg.TLS {
		options.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	client := redis.NewClient(options)

	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		log.Warn("redis is not reachable yet", "on_failure", cfg.OnFailure, "error", err)
	}
	return client
}

// newLimiter uses Redis when it is configured and local memory otherwise.
func newLimiter(cfg config.Config, client *redis.Client, m *metrics.Gateway, log *slog.Logger) ratelimit.Limiter {
	local := ratelimit.NewMemory()
	if client == nil {
		log.Warn("redis is not configured, rate limits apply to this instance only")
		return local
	}
	b := breaker.New(cfg.CircuitBreaker.MaxFailures, cfg.CircuitBreaker.Cooldown,
		func(from, to breaker.State) {
			log.Warn("redis circuit breaker changed state", "from", from, "to", to)
		})
	shared := ratelimit.NewRedis(client, cfg.Redis.Timeout)
	policy := ratelimit.FailurePolicy(cfg.Redis.OnFailure)
	limiter := ratelimit.NewFailover(shared, local, policy, b)
	m.NewGauge("gateway_redis_up", "1 if rate limits are shared through Redis, otherwise 0.", nil,
		func(emit func(float64, ...string)) { emit(metrics.Bool(limiter.Shared())) })
	return limiter
}

// newLedger never falls back to local memory when Redis fails, because then each
// instance would allow the full budget again.
func newLedger(cfg config.Config, client *redis.Client, log *slog.Logger) *budget.Ledger {
	if client != nil {
		return budget.NewRedisLedger(client)
	}
	if cfg.AI != nil {
		log.Warn("redis is not configured, AI budgets start again whenever the gateway restarts")
	}
	return budget.NewMemoryLedger()
}

// serveMetrics starts a separate server, if an address is configured. It stays up
// while the gateway drains, so that the last requests are counted.
func serveMetrics(listen string, m *metrics.Gateway, log *slog.Logger) (stop func(), err error) {
	if listen == "" {
		return func() {}, nil
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("metrics: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m)
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Error("the metrics server stopped", "error", err)
		}
	}()
	log.Info("metrics started", "address", listener.Addr().String())
	return func() { _ = server.Close() }, nil
}

// serve runs until ctx is cancelled, then lets active requests finish.
func serve(ctx context.Context, cfg config.Server, g *gateway.Gateway, log *slog.Logger) error {
	server := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	if cfg.TLS.Enabled() {
		certificate, err := loadCertificate(ctx, cfg.TLS, log)
		if err != nil {
			return errors.Join(err, listener.Close())
		}
		server.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: certificate.get,
		}
	} else if len(cfg.TrustedProxies) == 0 {
		log.Warn("HTTPS is off, so API keys can be read on the network. " +
			"Set server.tls, or put a proxy with HTTPS in front and set server.trusted_proxies")
	}
	log.Info("gateway started", "version", version, "address", listener.Addr().String(), "https", cfg.TLS.Enabled())

	failed := make(chan error, 1)
	go func() {
		if cfg.TLS.Enabled() {
			failed <- server.ServeTLS(listener, "", "")
		} else {
			failed <- server.Serve(listener)
		}
	}()

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
	g.StartDraining()
	time.Sleep(cfg.DrainDelay) // Load balancers notice /readyz failing.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("gateway stopped")
	return nil
}
