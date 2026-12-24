package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aashvi0722/api-gateway/internal/apikey"
)

func noEnv(string) string { return "" }

func writeConfig(t *testing.T) (configPath, keysPath string) {
	t.Helper()
	dir := t.TempDir()
	configPath, keysPath = filepath.Join(dir, "gateway.yaml"), filepath.Join(dir, "keys.yaml")
	content := "auth: {keys_file: '" + keysPath + "'}\nroutes: [{prefix: /api, target: 'http://localhost:1'}]\n"
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, keysPath
}

func TestKeyLifecycle(t *testing.T) {
	configPath, keysPath := writeConfig(t)
	command := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		args = append([]string{"-config", configPath, "keys"}, args...)
		if err := run(context.Background(), args, noEnv, &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return strings.TrimSpace(out.String())
	}
	valid := func(secret string) bool {
		store := &apikey.Store{}
		if err := store.Load(keysPath); err != nil {
			t.Fatal(err)
		}
		_, ok := store.Authenticate(secret)
		return ok
	}

	first := command("create", "-name", "app", "-routes", "/api", "-days", "30", "-capacity", "5", "-refill", "0.5",
		"-budget-tokens", "5000", "-budget-usd", "2.5", "-budget-period", "day")
	second := command("create", "-name", "app", "-routes", "*")
	if !valid(first) || !valid(second) {
		t.Fatal("a new key does not work")
	}
	list := command("list")
	if !strings.Contains(list, "5 burst, 0.5/s") || !strings.Contains(list, "5000 tokens and $2.50 per day") || strings.Contains(list, first) {
		t.Errorf("unexpected list:\n%s", list)
	}
	command("revoke", strings.Split(first, "_")[1])
	if valid(first) || !valid(second) {
		t.Fatal("revoking must remove exactly one key")
	}
}

func TestVersionNeedsNoConfig(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-config", "missing", "-version"}, noEnv, &out, io.Discard); err != nil || out.String() != "dev\n" {
		t.Errorf("got %q, %v", out.String(), err)
	}
}

func TestKeyCommandsRejectMistakes(t *testing.T) {
	configPath, keysPath := writeConfig(t)
	for name, args := range map[string][]string{
		"no command":        {},
		"no name":           {"create", "-routes", "*"},
		"unsafe name":       {"create", "-name", "a\nb", "-routes", "*"},
		"no routes":         {"create", "-name", "a"},
		"unknown route":     {"create", "-name", "a", "-routes", "/typo"},
		"half a limit":      {"create", "-name", "a", "-routes", "*", "-capacity", "5"},
		"negative days":     {"create", "-name", "a", "-routes", "*", "-days", "-1"},
		"bad budget period": {"create", "-name", "a", "-routes", "*", "-budget-usd", "1", "-budget-period", "week"},
		"negative budget":   {"create", "-name", "a", "-routes", "*", "-budget-usd", "-1"},
		"stray argument":    {"create", "-name", "a", "-routes", "*", "extra"},
		"revoke unknown id": {"revoke", "nope"},
	} {
		args = append([]string{"-config", configPath, "keys"}, args...)
		if run(context.Background(), args, noEnv, io.Discard, io.Discard) == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := os.Stat(keysPath); err == nil {
		t.Error("a refused command wrote the key file")
	}
}
