package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/config"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

// manageKeys runs "gateway keys ...". Results go to out, so that scripts can
// read them, and everything else goes to messages.
func manageKeys(cfg config.Config, args []string, out, messages io.Writer) error {
	path := cfg.Auth.KeysFile
	if path == "" {
		return errors.New("auth.keys_file is not set in the configuration")
	}
	keys, err := apikey.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	switch command {
	case "create":
		return createKey(cfg, keys, args, out, messages)
	case "list":
		return listKeys(keys, out)
	case "revoke":
		return revokeKey(path, keys, args, messages)
	default:
		return errors.New("use: gateway keys create|list|revoke")
	}
}

func createKey(cfg config.Config, keys []apikey.Key, args []string, out, messages io.Writer) error {
	flags := flag.NewFlagSet("keys create", flag.ContinueOnError)
	flags.SetOutput(messages)
	name := flags.String("name", "", "who the key is for, such as mobile-app (required)")
	routes := flags.String("routes", "", `comma-separated route prefixes, or "*" for all (required)`)
	days := flags.Int("days", 0, "days until the key expires (0 means never)")
	capacity := flags.Int("capacity", 0, "largest burst of requests (default: the configured rate_limit)")
	refill := flags.Float64("refill", 0, "sustained requests per second (default: the configured rate_limit)")
	budgetTokens := flags.Int64("budget-tokens", 0, "AI tokens allowed per period (0 means no limit)")
	budgetUSD := flags.Float64("budget-usd", 0, "US dollars of AI use allowed per period (0 means no limit)")
	budgetPeriod := flags.String("budget-period", "month", "how often the budget starts again: day or month")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	allowed, err := parseRoutes(cfg, *routes)
	if err != nil {
		return err
	}
	key := apikey.Key{Name: *name, Routes: allowed}
	if *days < 0 || *days > 36500 {
		return errors.New("-days must be between 0 and 36500")
	}
	if *days > 0 {
		expires := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, *days)
		key.ExpiresAt = &expires
	}
	if *capacity != 0 || *refill != 0 {
		if *capacity == 0 || *refill == 0 {
			return errors.New("-capacity and -refill must be used together")
		}
		key.RateLimit = &ratelimit.Limit{Capacity: *capacity, RefillPerSecond: *refill}
	}

	if *budgetTokens != 0 || *budgetUSD != 0 {
		key.Budget = &budget.Limit{Tokens: *budgetTokens, USD: *budgetUSD, Period: budget.Period(*budgetPeriod)}
	}

	key, secret := apikey.Generate(key)
	if err := key.Validate(); err != nil {
		return err
	}
	if err := apikey.WriteFile(cfg.Auth.KeysFile, append(keys, key)); err != nil {
		return err
	}
	fmt.Fprintln(out, secret)
	fmt.Fprintf(messages, "Created key %s for %s. Copy it now, because it cannot be shown again.\n", key.ID, key.Name)
	return nil
}

func parseRoutes(cfg config.Config, list string) ([]string, error) {
	if list == "" {
		return nil, errors.New(`-routes is required, for example -routes /api/v1/users or -routes "*"`)
	}
	if list == apikey.AllRoutes {
		return []string{apikey.AllRoutes}, nil
	}
	var routes []string
	for item := range strings.SplitSeq(list, ",") {
		prefix := strings.TrimSpace(item)
		if !slices.Contains(cfg.Prefixes(), prefix) {
			return nil, fmt.Errorf("no route with prefix %q in the configuration", prefix)
		}
		routes = append(routes, prefix)
	}
	return routes, nil
}

func listKeys(keys []apikey.Key, out io.Writer) error {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tNAME\tROUTES\tLIMIT\tAI BUDGET\tEXPIRES")
	for _, k := range keys {
		limit, allowance, expires := "default", "default", "never"
		if k.RateLimit != nil {
			limit = fmt.Sprintf("%d burst, %g/s", k.RateLimit.Capacity, k.RateLimit.RefillPerSecond)
		}
		if k.Budget != nil {
			allowance = describeBudget(*k.Budget)
		}
		if k.ExpiresAt != nil {
			expires = k.ExpiresAt.Format(time.DateOnly)
		}
		if k.Expired() {
			expires += " (expired)"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, strings.Join(k.Routes, ","), limit, allowance, expires)
	}
	return table.Flush()
}

func describeBudget(b budget.Limit) string {
	var parts []string
	if b.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tokens", b.Tokens))
	}
	if b.USD > 0 {
		parts = append(parts, fmt.Sprintf("$%.2f", b.USD))
	}
	return strings.Join(parts, " and ") + " per " + string(b.Period)
}

func revokeKey(path string, keys []apikey.Key, args []string, messages io.Writer) error {
	if len(args) != 1 {
		return errors.New("use: gateway keys revoke ID")
	}
	remaining := slices.DeleteFunc(slices.Clone(keys), func(k apikey.Key) bool { return k.ID == args[0] })
	if len(remaining) == len(keys) {
		return fmt.Errorf("no key with id %q", args[0])
	}
	if err := apikey.WriteFile(path, remaining); err != nil {
		return err
	}
	fmt.Fprintf(messages, "Revoked key %s. Running gateways refuse it within %s.\n", args[0], reloadInterval)
	return nil
}
