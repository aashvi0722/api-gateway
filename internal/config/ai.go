package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/aashvi0722/api-gateway/internal/budget"
)

// AI configures an OpenAI-compatible API that is answered by one or more providers.
type AI struct {
	Prefix    string       `yaml:"prefix"`
	Providers []AIProvider `yaml:"providers"`
	Models    []AIModel    `yaml:"models"`
	// DefaultBudget applies to API keys that have no budget of their own.
	DefaultBudget budget.Limit `yaml:"default_budget"`
	// MaxOutputTokens is the longest answer a request may ask for, and what it
	// gets if it does not say.
	MaxOutputTokens int64         `yaml:"max_output_tokens"`
	Timeout         time.Duration `yaml:"timeout"`
}

type AIProvider struct {
	Name    string `yaml:"name"`
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv names the environment variable that holds the provider's key, so
	// that the key itself stays out of config files.
	APIKeyEnv string `yaml:"api_key_env"`
	// OutputLimitField is what this provider calls the longest allowed answer.
	OutputLimitField string `yaml:"output_limit_field"`

	URL    *url.URL `yaml:"-"`
	APIKey string   `yaml:"-"`
}

// AIModel is a model name that clients can use. Its targets are tried in order.
type AIModel struct {
	Name    string     `yaml:"name"`
	Targets []AITarget `yaml:"targets"`
}

type AITarget struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// Prices are in US dollars per million tokens. They are pointers so that a
	// forgotten price is an error and not a free model.
	InputPrice  *float64 `yaml:"input_price"`
	OutputPrice *float64 `yaml:"output_price"`
}

// Provider returns the provider with this name. It exists in a validated config.
func (a *AI) Provider(name string) AIProvider {
	i := slices.IndexFunc(a.Providers, func(p AIProvider) bool { return p.Name == name })
	return a.Providers[i]
}

const (
	defaultAIPrefix        = "/v1"
	defaultMaxOutputTokens = 4096
	defaultAITimeout       = 5 * time.Minute
	maxAITimeout           = time.Hour
	defaultDailyTokens     = 100_000
	defaultLimitField      = "max_tokens"
)

func (a *AI) normalize(getenv func(string) string) error {
	if a.Prefix == "" {
		a.Prefix = defaultAIPrefix
	}
	if a.MaxOutputTokens == 0 {
		a.MaxOutputTokens = defaultMaxOutputTokens
	}
	if a.Timeout == 0 {
		a.Timeout = defaultAITimeout
	}
	if a.DefaultBudget == (budget.Limit{}) {
		a.DefaultBudget = budget.Limit{Tokens: defaultDailyTokens, Period: budget.Day}
	}

	var errs []error
	if !validPrefix.MatchString(a.Prefix) {
		errs = append(errs, fmt.Errorf("prefix %q must look like /v1", a.Prefix))
	}
	if a.MaxOutputTokens < 1 || a.MaxOutputTokens > 1e6 {
		errs = append(errs, errors.New("max_output_tokens must be between 1 and 1000000"))
	}
	if a.Timeout < 0 || a.Timeout > maxAITimeout {
		errs = append(errs, fmt.Errorf("timeout must be between 0 and %s", maxAITimeout))
	}
	if err := a.DefaultBudget.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("default_budget: %w", err))
	}

	providers := make(map[string]bool)
	for i := range a.Providers {
		p := &a.Providers[i]
		if p.Name == "" || providers[p.Name] {
			errs = append(errs, fmt.Errorf("providers[%d]: name %q is empty or repeated", i, p.Name))
			continue
		}
		providers[p.Name] = true
		if err := p.normalize(getenv); err != nil {
			errs = append(errs, fmt.Errorf("provider %q: %w", p.Name, err))
		}
	}

	if len(a.Models) == 0 {
		errs = append(errs, errors.New("at least one model is required"))
	}
	models := make(map[string]bool)
	for i, m := range a.Models {
		if m.Name == "" || models[m.Name] {
			errs = append(errs, fmt.Errorf("models[%d]: name %q is empty or repeated", i, m.Name))
			continue
		}
		models[m.Name] = true
		if len(m.Targets) == 0 {
			errs = append(errs, fmt.Errorf("model %q has no targets", m.Name))
		}
		for _, t := range m.Targets {
			if err := t.validate(providers); err != nil {
				errs = append(errs, fmt.Errorf("model %q: %w", m.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (p *AIProvider) normalize(getenv func(string) string) error {
	u, err := parseTarget(p.BaseURL)
	if err != nil {
		return fmt.Errorf("base_url %w", err)
	}
	p.URL = u
	if p.OutputLimitField == "" {
		p.OutputLimitField = defaultLimitField
	}
	if p.OutputLimitField != "max_tokens" && p.OutputLimitField != "max_completion_tokens" {
		return errors.New("output_limit_field must be max_tokens or max_completion_tokens")
	}
	if p.APIKeyEnv != "" {
		p.APIKey = strings.TrimSpace(getenv(p.APIKeyEnv))
		if p.APIKey == "" {
			return fmt.Errorf("the environment variable %s is not set", p.APIKeyEnv)
		}
	}
	return nil
}

func (t AITarget) validate(providers map[string]bool) error {
	switch {
	case !providers[t.Provider]:
		return fmt.Errorf("unknown provider %q", t.Provider)
	case t.Model == "":
		return errors.New("every target needs a model")
	case t.InputPrice == nil || t.OutputPrice == nil:
		return fmt.Errorf("target %q needs input_price and output_price, which are 0 for a free model", t.Model)
	}
	for _, price := range []float64{*t.InputPrice, *t.OutputPrice} {
		if !(price >= 0 && price <= 1e5) { // Written this way round to refuse NaN.
			return fmt.Errorf("target %q has a price that is negative or too high", t.Model)
		}
	}
	return nil
}
