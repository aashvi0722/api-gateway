// Command gateway runs the API gateway.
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

	"github.com/aashvi0722/api-gateway/internal/breaker"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/gateway"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

const maxHeaderBytes = 64 << 10

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	flags := flag.NewFlagSet("gateway", flag.ContinueOnError)
	configPath := flags.String("config", "configs/gateway.yaml", "path to the configuration file")
	validate := flags.Bool("validate", false, "check the configuration and exit")
	healthcheck := flags.Bool("healthcheck", false, "check a running gateway and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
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
		return checkHealth(ctx, cfg.Server.Listen)
	}

	log := slog.New(slog.NewJSONHandler(out, nil))
	limiter, closeLimiter := newLimiter(ctx, cfg, log)
	defer closeLimiter()
	return serve(ctx, cfg.Server, gateway.New(cfg, limiter, log), log)
}

// newLimiter uses Redis when it is configured and local memory otherwise.
func newLimiter(ctx context.Context, cfg config.Config, log *slog.Logger) (ratelimit.Limiter, func()) {
	limit := ratelimit.Limit{
		Capacity:        cfg.RateLimit.Capacity,
		RefillPerSecond: cfg.RateLimit.RefillPerSecond,
	}
	local := ratelimit.NewMemory(limit)
	if cfg.Redis.Addr == "" {
		log.Warn("redis is not configured, rate limits apply to this instance only")
		return local, func() {}
	}

	options := &redis.Options{
		Addr:                  cfg.Redis.Addr,
		Username:              cfg.Redis.Username,
		Password:              cfg.Redis.Password,
		ContextTimeoutEnabled: true,
		MaxRetries:            -1, // Failing over is faster than retrying.
		DialTimeout:           time.Second,
	}
	if cfg.Redis.TLS {
		options.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	client := redis.NewClient(options)

	pingCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		log.Warn("redis is not reachable yet", "on_failure", cfg.Redis.OnFailure, "error", err)
	}

	b := breaker.New(cfg.CircuitBreaker.MaxFailures, cfg.CircuitBreaker.Cooldown,
		func(from, to breaker.State) {
			log.Warn("redis circuit breaker changed state", "from", from, "to", to)
		})
	shared := ratelimit.NewRedis(client, limit, cfg.Redis.Timeout)
	policy := ratelimit.FailurePolicy(cfg.Redis.OnFailure)
	return ratelimit.NewFailover(shared, local, policy, b), func() { _ = client.Close() }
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
	log.Info("gateway started", "address", listener.Addr().String())

	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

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

// checkHealth lets a container without a shell or curl check itself.
func checkHealth(ctx context.Context, listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "localhost"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %s", resp.Status)
	}
	return nil
}
