package apikey

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

type keyFile struct {
	Keys []Key `yaml:"keys"`
}

// ReadFile reads and validates a key file.
func ReadFile(path string) ([]Key, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read keys: %w", err)
	}
	var file keyFile
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse keys: %w", err)
	}
	seen := make(map[string]bool, len(file.Keys))
	for _, k := range file.Keys {
		if err := k.Validate(); err != nil {
			return nil, fmt.Errorf("invalid keys: %w", err)
		}
		if seen[k.ID] {
			return nil, fmt.Errorf("invalid keys: duplicate id %q", k.ID)
		}
		seen[k.ID] = true
	}
	return file.Keys, nil
}

// WriteFile replaces the key file in one step, so that a running gateway never
// sees half of it.
func WriteFile(path string, keys []Key) error {
	data, err := yaml.Marshal(keyFile{Keys: keys})
	if err != nil {
		return fmt.Errorf("encode keys: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("write keys: %w", err)
	}
	temp, err := os.CreateTemp(dir, ".keys-*")
	if err != nil {
		return fmt.Errorf("write keys: %w", err)
	}
	defer os.Remove(temp.Name()) // Does nothing once the file is renamed.

	_, err = temp.Write(data)
	// The gateway often runs as another user. The file holds only hashes of
	// random secrets, so letting others read it is safe.
	err = errors.Join(err, temp.Chmod(0o644), temp.Sync(), temp.Close())
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("write keys: %w", err)
	}
	return nil
}
