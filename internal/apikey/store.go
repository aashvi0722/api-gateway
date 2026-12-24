package apikey

import (
	"errors"
	"io/fs"
	"maps"
	"slices"
	"sync/atomic"
)

// Store checks presented keys against a key file. The zero value has no keys
// and refuses everything.
type Store struct {
	keys atomic.Pointer[map[string]Key]
}

// Load replaces all keys with the contents of the file. If that fails, the
// previous keys stay in use.
func (s *Store) Load(path string) error {
	keys, err := ReadFile(path)
	if err != nil {
		return err
	}
	byID := make(map[string]Key, len(keys))
	for _, k := range keys {
		byID[k.ID] = k
	}
	s.keys.Store(&byID)
	return nil
}

// LoadInitial is Load for startup, when the file may not have been created yet.
// It reports whether the file exists.
func (s *Store) LoadInitial(path string) (exists bool, err error) {
	if err := s.Load(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return true, err
	}
	return true, nil
}

// Authenticate returns the key that secret belongs to, if it is valid now.
func (s *Store) Authenticate(secret string) (Key, bool) {
	keys := s.keys.Load()
	if keys == nil {
		return Key{}, false
	}
	k, found := (*keys)[idOf(secret)]
	if !found || !k.matches(secret) || k.Expired() {
		return Key{}, false
	}
	return k, true
}

// Keys returns all loaded keys, in no particular order.
func (s *Store) Keys() []Key {
	if keys := s.keys.Load(); keys != nil {
		return slices.Collect(maps.Values(*keys))
	}
	return nil
}
