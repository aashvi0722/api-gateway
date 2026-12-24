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

	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

type Config struct {
	Server Server `yaml:"server"`
	Auth   Auth   `yaml:"auth"`
	Redis  Redis  `yaml:"redis"`
	// RateLimit applies to each client address on public routes, and to each
	// API key that has no limit of its own.
	RateLimit      ratelimit.Limit `yaml:"rate_limit"`
	CircuitBreaker CircuitBreaker  `yaml:"circuit_breaker"`
	Routes         []Route         `yaml:"routes"`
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
	TLS               TLS            `yaml:"tls"`
}

// TLS turns on HTTPS when both files are set.
type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

func (t TLS) Enabled() bool { return t.CertFile != "" }

type Auth struct {
	// KeysFile is managed with the "gateway keys" command.
	KeysFile string `yaml:"keys_file"`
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

type CircuitBreaker struct {
	MaxFailures int           `yaml:"max_failures"`
	Cooldown    time.Duration `yaml:"cooldown"`
}

type Route struct {
	Prefix  string        `yaml:"prefix"`
	Target  string        `yaml:"target"`
	Timeout time.Duration `yaml:"timeout"`
	// Public routes can be used without an API key.
	Public bool `yaml:"public"`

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
		RateLimit:      ratelimit.Limit{Capacity: 10, RefillPerSecond: 2},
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
	check((c.Server.TLS.CertFile == "") == (c.Server.TLS.KeyFile == ""),
		"server.tls needs both cert_file and key_file")
	check(c.Server.MaxBodyBytes > 0, "server.max_body_bytes must be greater than zero")
	check(c.Redis.OnFailure == "local" || c.Redis.OnFailure == "deny",
		"redis.on_failure must be local or deny, not %q", c.Redis.OnFailure)
	if err := c.RateLimit.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("rate_limit: %w", err))
	}
	check(c.CircuitBreaker.MaxFailures >= 1, "circuit_breaker.max_failures must be at least 1")

	check(len(c.Routes) > 0, "at least one route is required")
	seen := make(map[string]bool)
	for i := range c.Routes {
		route := &c.Routes[i]
		if err := route.normalize(); err != nil {
			errs = append(errs, fmt.Errorf("routes[%d]: %w", i, err))
			continue
		}
		check(route.Public || c.Auth.KeysFile != "",
			"routes[%d]: %q needs auth.keys_file, or public: true to allow everyone", i, route.Prefix)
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
