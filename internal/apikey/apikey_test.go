package apikey

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

func newStore(t *testing.T, keys ...Key) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.yaml")
	if err := WriteFile(path, keys); err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	if err := s.Load(path); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAuthenticate(t *testing.T) {
	future, past := time.Now().Add(time.Hour), time.Now().Add(-time.Second)
	valid, secret := Generate(Key{Name: "a", Routes: []string{"/api"}, ExpiresAt: &future})
	expired, expiredSecret := Generate(Key{Name: "b", Routes: []string{"/api"}, ExpiresAt: &past})
	_, unknown := Generate(Key{Name: "c", Routes: []string{"/api"}})
	s := newStore(t, valid, expired)

	if got, ok := s.Authenticate(secret); !ok || got.Name != "a" {
		t.Fatalf("valid key refused: %+v %v", got, ok)
	}
	for name, bad := range map[string]string{
		"empty":           "",
		"prefix only":     "gw_",
		"id only":         Prefix + valid.ID,
		"id and no rest":  Prefix + valid.ID + "_",
		"wrong secret":    Prefix + valid.ID + "_WRONG",
		"the stored hash": Prefix + valid.ID + "_" + valid.Hash,
		"truncated":       secret[:len(secret)-1],
		"extended":        secret + "A",
		"other case":      strings.ToLower(secret),
		"unknown":         unknown,
		"expired":         expiredSecret,
	} {
		if _, ok := s.Authenticate(bad); ok {
			t.Errorf("%s key was accepted", name)
		}
	}
	if _, ok := new(Store).Authenticate(secret); ok {
		t.Error("a store without keys accepted one")
	}
}

func TestGeneratedKeysAreUniqueAndNotStored(t *testing.T) {
	k, secret := Generate(Key{Name: "a", Routes: []string{"*"}})
	_, other := Generate(Key{Name: "a", Routes: []string{"*"}})
	if secret == other {
		t.Fatal("two generated keys are the same")
	}
	path := filepath.Join(t.TempDir(), "sub", "keys.yaml")
	if err := WriteFile(path, []Key{k}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if private := strings.TrimPrefix(secret, Prefix+k.ID+"_"); strings.Contains(string(data), private) {
		t.Fatal("the key itself was written to the file")
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".keys-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files were left behind: %v", leftovers)
	}
}

func TestCanAccess(t *testing.T) {
	k := Key{Routes: []string{"/api/users"}}
	if !k.CanAccess("/api/users") || k.CanAccess("/api/orders") || k.CanAccess("/api") {
		t.Error("a key must open exactly the routes it lists")
	}
	if !(Key{Routes: []string{AllRoutes}}).CanAccess("/anything") {
		t.Error("a key for all routes was refused")
	}
}

func TestBrokenFileKeepsPreviousKeys(t *testing.T) {
	k, secret := Generate(Key{Name: "a", Routes: []string{"*"}})
	s := newStore(t, k)
	path := filepath.Join(t.TempDir(), "keys.yaml")
	bad := k
	bad.RateLimit = &ratelimit.Limit{Capacity: -1, RefillPerSecond: 1}
	for name, write := range map[string]func() error{
		"not yaml":      func() error { return os.WriteFile(path, []byte("keys: ["), 0o600) },
		"unknown field": func() error { return os.WriteFile(path, []byte("kyes: []"), 0o600) },
		"duplicate id":  func() error { return WriteFile(path, []Key{k, k}) },
		"no routes":     func() error { return WriteFile(path, []Key{{ID: k.ID, Name: "a", Hash: k.Hash}}) },
		"bad limit":     func() error { return WriteFile(path, []Key{bad}) },
		"missing":       func() error { return os.Remove(path) },
	} {
		if name != "missing" {
			if err := write(); err != nil {
				t.Fatal(err)
			}
		} else {
			_ = write()
		}
		if s.Load(path) == nil {
			t.Errorf("%s: the file was accepted", name)
		}
		if _, ok := s.Authenticate(secret); !ok {
			t.Fatalf("%s: working keys were lost", name)
		}
	}
}

func TestLoadInitial(t *testing.T) {
	s := &Store{}
	if exists, err := s.LoadInitial(filepath.Join(t.TempDir(), "none")); exists || err != nil {
		t.Fatalf("missing file: exists = %v, err = %v", exists, err)
	}
	path := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(path, []byte("nonsense"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadInitial(path); err == nil {
		t.Fatal("a broken file was accepted at startup")
	}
}
