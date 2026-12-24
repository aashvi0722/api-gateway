// Package apikey creates, stores and checks API keys. Only hashes are stored,
// so a leaked key file cannot be used to call the gateway.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aashvi0722/api-gateway/internal/budget"
	"github.com/aashvi0722/api-gateway/internal/ratelimit"
)

const (
	// Prefix starts every key, which lets secret scanners recognise leaked ones.
	Prefix = "gw_"
	// AllRoutes in Key.Routes grants access to every route.
	AllRoutes = "*"

	idLength = 12
)

// Key describes an API key without revealing it.
type Key struct {
	ID        string           `yaml:"id"`
	Name      string           `yaml:"name"`
	Hash      string           `yaml:"hash"`
	Routes    []string         `yaml:"routes"`
	RateLimit *ratelimit.Limit `yaml:"rate_limit,omitempty"`
	Budget    *budget.Limit    `yaml:"budget,omitempty"`
	CreatedAt time.Time        `yaml:"created_at"`
	ExpiresAt *time.Time       `yaml:"expires_at,omitempty"`
}

// Generate fills in the ID, hash and creation time of k, and returns the full
// key. The full key cannot be recovered later.
func Generate(k Key) (Key, string) {
	k.ID = strings.ToLower(rand.Text()[:idLength])
	// rand.Text holds at least 128 random bits. That cannot be guessed, so a
	// fast hash is enough: slow password hashes exist to protect weak secrets.
	secret := Prefix + k.ID + "_" + rand.Text()
	k.Hash = hash(secret)
	k.CreatedAt = time.Now().UTC().Truncate(time.Second)
	return k, secret
}

// CanAccess reports whether the key may use the route with this prefix.
func (k Key) CanAccess(route string) bool {
	return slices.Contains(k.Routes, AllRoutes) || slices.Contains(k.Routes, route)
}

// Expired reports whether the key is no longer valid.
func (k Key) Expired() bool {
	return k.ExpiresAt != nil && !time.Now().Before(*k.ExpiresAt)
}

func (k Key) matches(secret string) bool {
	return subtle.ConstantTimeCompare([]byte(k.Hash), []byte(hash(secret))) == 1
}

var (
	validID   = regexp.MustCompile(`^[a-z2-7]{12}$`)
	validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	validHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate checks a key read from a file or built from user input.
func (k Key) Validate() error {
	switch {
	case !validName.MatchString(k.Name):
		return errors.New("name must be 1 to 64 letters, digits, dots, dashes or underscores")
	case !validID.MatchString(k.ID):
		return fmt.Errorf("key %q has an invalid id", k.Name)
	case !validHash.MatchString(k.Hash):
		return fmt.Errorf("key %q has an invalid hash", k.Name)
	case len(k.Routes) == 0:
		return fmt.Errorf("key %q has no routes", k.Name)
	}
	if k.RateLimit != nil {
		if err := k.RateLimit.Validate(); err != nil {
			return fmt.Errorf("key %q: rate_limit: %w", k.Name, err)
		}
	}
	if k.Budget != nil {
		if err := k.Budget.Validate(); err != nil {
			return fmt.Errorf("key %q: budget: %w", k.Name, err)
		}
	}
	return nil
}

func hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// idOf extracts the ID from a presented key, or returns "" if it is malformed.
func idOf(secret string) string {
	rest, ok := strings.CutPrefix(secret, Prefix)
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "_")
	if !ok {
		return ""
	}
	return id
}
