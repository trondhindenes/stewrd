package keys

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const localPrefix = "local:"

// masterKeyProvider wraps data keys with a 32-byte master key held in memory. It backs both the
// local key file and secret-store providers (which only differ in where the key comes from).
type masterKeyProvider struct {
	id   string
	aead cipher.AEAD
}

func newMasterKeyProvider(idPrefix string, key []byte) (*masterKeyProvider, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("master key must be 32 bytes, got %d", len(key))
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	// The ID includes a fingerprint, so keys wrapped by a different master key are recognised.
	fp := sha256.Sum256(append([]byte("stewrd-master-key-id:"), key...))
	return &masterKeyProvider{id: idPrefix + hex.EncodeToString(fp[:6]), aead: aead}, nil
}

func (p *masterKeyProvider) ID() string { return p.id }

func (p *masterKeyProvider) Wrap(_ context.Context, dek, aad []byte) ([]byte, error) {
	return seal(p.aead, dek, aad)
}

func (p *masterKeyProvider) Unwrap(_ context.Context, wrapped, aad []byte) ([]byte, error) {
	return open(p.aead, wrapped, aad)
}

// LoadLocal returns the local-file key provider. The master key comes from envKey (base64, 32
// bytes) if set, otherwise from <dataDir>/master.key, which is generated on first use.
func LoadLocal(envKey, dataDir string) (Provider, error) {
	var raw []byte
	if envKey != "" {
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(envKey))
		if err != nil {
			return nil, fmt.Errorf("decoding master key: %w", err)
		}
		raw = k
	} else {
		path := filepath.Join(dataDir, "master.key")
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
			if err != nil {
				return nil, fmt.Errorf("decoding %s: %w", path, err)
			}
			raw = k
		case errors.Is(err, os.ErrNotExist):
			raw = make([]byte, 32)
			if _, err := rand.Read(raw); err != nil {
				return nil, err
			}
			enc := base64.StdEncoding.EncodeToString(raw) + "\n"
			if err := os.WriteFile(path, []byte(enc), 0o600); err != nil {
				return nil, fmt.Errorf("writing %s: %w", path, err)
			}
		default:
			return nil, err
		}
	}
	return newMasterKeyProvider(localPrefix, raw)
}

// LocalKeyExists reports whether a local master key is available without generating one.
func LocalKeyExists(envKey, dataDir string) bool {
	if envKey != "" {
		return true
	}
	_, err := os.Stat(filepath.Join(dataDir, "master.key"))
	return err == nil
}

// LoadLocalFile loads a master key file (base64, 32 bytes), e.g. a retired one, without
// generating anything.
func LoadLocalFile(path string) (Provider, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	return newMasterKeyProvider(localPrefix, k)
}
