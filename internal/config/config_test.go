package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const minimal = "routes: [{prefix: /api, target: 'http://localhost:1', public: true}]\n"

func load(t *testing.T, content string, env map[string]string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, func(name string) string { return env[name] })
}

func TestDefaultsAndEnvironment(t *testing.T) {
	cfg, err := load(t, minimal, map[string]string{"REDIS_ADDR": "redis:6379", "REDIS_PASSWORD": "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Listen != ":8080" || cfg.Routes[0].Timeout != 15*time.Second {
		t.Errorf("defaults were not applied: %+v", cfg)
	}
	if cfg.Redis.Addr != "redis:6379" || cfg.Redis.Password != "s3cret" {
		t.Error("environment overrides were not applied")
	}
}

func TestShippedConfigsAreValid(t *testing.T) {
	paths, _ := filepath.Glob("../../configs/*.yaml")
	if len(paths) == 0 {
		t.Fatal("no shipped configs found")
	}
	for _, path := range paths {
		if _, err := Load(path, func(string) string { return "set" }); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

const goodAI = "ai: {providers: [{name: p, base_url: 'http://x/v1'}], models: [{name: m, targets: [{provider: p, model: x, input_price: 0, output_price: 0}]}]}"

func TestRejectsBadConfig(t *testing.T) {
	for name, tc := range map[string]struct{ content, want string }{
		"empty file":           {"", "at least one route"},
		"misspelled setting":   {minimal + "rate_limits: {}", "rate_limits"},
		"zero capacity":        {minimal + "rate_limit: {capacity: 0}", "capacity"},
		"zero refill":          {minimal + "rate_limit: {refill_per_second: 0}", "refill_per_second"},
		"not a number":         {minimal + "rate_limit: {refill_per_second: .nan}", "refill_per_second"},
		"unknown policy":       {minimal + "redis: {on_failure: allow}", "on_failure"},
		"duplicate prefix":     {"routes: [{prefix: /a, target: 'http://x'}, {prefix: /a/, target: 'http://y'}]", "duplicate"},
		"relative prefix":      {"routes: [{prefix: a, target: 'http://x'}]", "prefix"},
		"dotted prefix":        {"routes: [{prefix: /a/.., target: 'http://x'}]", "prefix"},
		"no target":            {"routes: [{prefix: /a, public: true}]", "needs a target"},
		"both target kinds":    {"routes: [{prefix: /a, target: 'http://x', targets: ['http://y']}]", "not both"},
		"repeated target":      {"routes: [{prefix: /a, targets: ['http://x', 'http://x/']}]", "twice"},
		"too many retries":     {"routes: [{prefix: /a, target: 'http://x', retries: 9}]", "retries"},
		"check without path":   {"routes: [{prefix: /a, target: 'http://x', health_check: {interval: 1s}}]", "path is required"},
		"slow health check":    {"routes: [{prefix: /a, target: 'http://x', health_check: {path: /h, interval: 1s, timeout: 2s}}]", "no longer than"},
		"retries too long":     {"routes: [{prefix: /a, public: true, targets: ['http://x', 'http://y'], timeout: 26s}]", "31s"},
		"AI without keys file": {minimal + goodAI, "ai needs auth.keys_file"},
		"AI without prices":    {minimal + strings.Replace(goodAI, "output_price: 0", "", 1), "needs input_price and output_price"},
		"AI with bad price":    {minimal + strings.Replace(goodAI, "output_price: 0", "output_price: -1", 1), "negative"},
		"AI unknown provider":  {minimal + strings.Replace(goodAI, "provider: p", "provider: q", 1), "unknown provider"},
		"AI missing secret":    {minimal + strings.Replace(goodAI, "name: p,", "name: p, api_key_env: NOPE,", 1), "NOPE is not set"},
		"AI key in config":     {minimal + strings.Replace(goodAI, "name: p,", "name: p, api_key: sk-1,", 1), "api_key"},
		"AI prefix taken":      {minimal + strings.Replace(goodAI, "ai: {", "ai: {prefix: /api, ", 1), "also used by a route"},
		"AI bad budget":        {minimal + strings.Replace(goodAI, "ai: {", "ai: {default_budget: {tokens: 5, period: week}, ", 1), "day or month"},
		"missing scheme":       {"routes: [{prefix: /a, target: 'localhost:80'}]", "http or https"},
		"file target":          {"routes: [{prefix: /a, target: 'file:///etc/passwd'}]", "http or https"},
		"secret in target":     {"routes: [{prefix: /a, target: 'http://u:hunter2@x'}]", "credentials"},
		"no keys file":         {"routes: [{prefix: /a, target: 'http://x'}]", "public: true"},
		"half of TLS":          {minimal + "server: {tls: {cert_file: a.pem}}", "key_file"},
		"timeout too long":     {"routes: [{prefix: /a, target: 'http://x', timeout: 5m}]", "read_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tc.content, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatal("the error leaks a password")
			}
		})
	}
}
