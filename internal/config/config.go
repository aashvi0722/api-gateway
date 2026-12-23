// Package config loads and validates the gateway configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server         Server         `yaml:"server"`
	Redis          Redis          `yaml:"redis"`
	RateLimit      RateLimit      `yaml:"rate_limit"`
	CircuitBreaker CircuitBreaker `yaml:"circuit_breaker"`
	Routes         []Route        `yaml:"routes"`
}

type Server struct {
	Listen            string         `yaml:"listen"`
	ReadHeaderTimeout time.Duration  `yaml:"read_header_timeout"`
	ReadTimeout       time.Duration  `yaml:"read_timeout"`
	WriteTimeout      time.Duration  `yaml:"write_timeout"`
	IdleTimeout       time.Duration  `yaml:"idle_timeout"`
	ShutdownTimeout   time.Duration  `yaml:"shutdown_timeout"`
	DrainDelay        time.Duration  `yaml:"drain_delay"`
	MaxBodyBytes      int64          `yaml:"max_body_bytes"`
	TrustedProxies    []netip.Prefix `yaml:"trusted_proxies"`
}

// Redis is optional. Without an address, limits are kept in local memory.
type Redis struct {
	Addr      string        `yaml:"addr"`
	TLS       bool          `yaml:"tls"`
	Timeout   time.Duration `yaml:"timeout"`
	OnFailure string        `yaml:"on_failure"`
	// Username and Password come only from the environment, so that secrets
	// stay out of config files.
	Username string `yaml:"-"`
	Password string `yaml:"-"`
}

type RateLimit struct {
	Capacity        int     `yaml:"capacity"`
	RefillPerSecond float64 `yaml:"refill_per_second"`
}

type CircuitBreaker struct {
	MaxFailures int           `yaml:"max_failures"`
	Cooldown    time.Duration `yaml:"cooldown"`
}

type Route struct {
	Prefix  string        `yaml:"prefix"`
	Target  string        `yaml:"target"`
	Timeout time.Duration `yaml:"timeout"`

	// URL is Target after parsing.
	URL *url.URL `yaml:"-"`
}

const defaultRouteTimeout = 15 * time.Second

func defaults() Config {
	return Config{
		Server: Server{
			Listen:            ":8080",
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      60 * time.Second,
			IdleTimeout:       120 * time.Second,
			ShutdownTimeout:   20 * time.Second,
			MaxBodyBytes:      10 << 20,
		},
		Redis:          Redis{Timeout: 100 * time.Millisecond, OnFailure: "local"},
		RateLimit:      RateLimit{Capacity: 10, RefillPerSecond: 2},
		CircuitBreaker: CircuitBreaker{MaxFailures: 3, Cooldown: 10 * time.Second},
	}
}

// Load reads the file at path, applies environment overrides and validates the
// result. getenv is normally os.Getenv.
func Load(path string, getenv func(string) string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	cfg := defaults()
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true) // A misspelled setting must not be silently ignored.
	if err := decoder.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	if listen := getenv("GATEWAY_LISTEN"); listen != "" {
		cfg.Server.Listen = listen
	}
	if addr := getenv("REDIS_ADDR"); addr != "" {
		cfg.Redis.Addr = addr
	}
	cfg.Redis.Username = getenv("REDIS_USERNAME")
	cfg.Redis.Password = getenv("REDIS_PASSWORD")

	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

// validate reports every problem at once, and fills in the parsed route URLs.
func (c *Config) validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}

	check(c.Server.Listen != "", "server.listen is required")
	for _, d := range []struct {
		name  string
		value time.Duration
	}{
		{"server.read_header_timeout", c.Server.ReadHeaderTimeout},
		{"server.read_timeout", c.Server.ReadTimeout},
		{"server.write_timeout", c.Server.WriteTimeout},
		{"server.idle_timeout", c.Server.IdleTimeout},
		{"server.shutdown_timeout", c.Server.ShutdownTimeout},
		{"redis.timeout", c.Redis.Timeout},
		{"circuit_breaker.cooldown", c.CircuitBreaker.Cooldown},
	} {
		check(d.value > 0, "%s must be greater than zero", d.name)
	}
	check(c.Server.DrainDelay >= 0, "server.drain_delay must not be negative")
	check(c.Server.MaxBodyBytes > 0, "server.max_body_bytes must be greater than zero")
	check(c.Redis.OnFailure == "local" || c.Redis.OnFailure == "deny",
		"redis.on_failure must be local or deny, not %q", c.Redis.OnFailure)
	check(c.RateLimit.Capacity >= 1 && c.RateLimit.Capacity <= 1e6,
		"rate_limit.capacity must be between 1 and 1000000")
	check(c.RateLimit.RefillPerSecond >= 0.001 && c.RateLimit.RefillPerSecond <= 1e6,
		"rate_limit.refill_per_second must be between 0.001 and 1000000")
	check(c.CircuitBreaker.MaxFailures >= 1, "circuit_breaker.max_failures must be at least 1")

	check(len(c.Routes) > 0, "at least one route is required")
	seen := make(map[string]bool)
	for i := range c.Routes {
		route := &c.Routes[i]
		if err := route.normalize(); err != nil {
			errs = append(errs, fmt.Errorf("routes[%d]: %w", i, err))
			continue
		}
		check(!seen[route.Prefix], "routes[%d]: duplicate prefix %q", i, route.Prefix)
		// Otherwise the server would cut the connection before the route's own
		// timeout could produce a proper response.
		check(route.Timeout < min(c.Server.ReadTimeout, c.Server.WriteTimeout),
			"routes[%d]: timeout must be shorter than server.read_timeout and server.write_timeout", i)
		seen[route.Prefix] = true
	}
	return errors.Join(errs...)
}

var validPrefix = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)+$`)

func (r *Route) normalize() error {
	if r.Prefix != "/" {
		r.Prefix = strings.TrimSuffix(r.Prefix, "/")
		if !validPrefix.MatchString(r.Prefix) {
			return fmt.Errorf("prefix %q must look like /api/v1/users", r.Prefix)
		}
	}
	target, err := url.Parse(r.Target)
	if err != nil {
		// The parse error can repeat credentials written in the URL.
		return fmt.Errorf("target for %q is not a valid URL", r.Prefix)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return fmt.Errorf("target for %q must be an http or https URL with a host", r.Prefix)
	}
	if target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return fmt.Errorf("target for %q must not contain credentials, a query or a fragment", r.Prefix)
	}
	r.URL = target

	if r.Timeout == 0 {
		r.Timeout = defaultRouteTimeout
	}
	if r.Timeout < 0 {
		return fmt.Errorf("timeout for %q must be greater than zero", r.Prefix)
	}
	return nil
}
