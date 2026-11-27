// Package keys implements the server-side ("service") secrets manager: each stack gets its own
// AES-256-GCM data key (DEK), stored wrapped by a master key (KEK). The Pulumi CLI never sees
// either key; it calls /encrypt and /decrypt with individual values.
package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// formatV1 is prepended to every ciphertext we produce so the format can evolve later.
const formatV1 byte = 1

// Keyring wraps/unwraps stack DEKs with the master key and encrypts values with a DEK.
type Keyring struct {
	master cipher.AEAD
}

// LoadMaster returns a keyring using the master key from env (base64, 32 bytes) or, if empty,
// from <dataDir>/master.key, generating that file on first use.
func LoadMaster(envKey, dataDir string) (*Keyring, error) {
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
	if len(raw) != 32 {
		return nil, fmt.Errorf("master key must be 32 bytes, got %d", len(raw))
	}
	aead, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}
	return &Keyring{master: aead}, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// NewWrappedDEK generates a fresh DEK for stackID and returns it wrapped by the master key.
func (k *Keyring) NewWrappedDEK(stackID string) ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	return seal(k.master, dek, []byte("dek:"+stackID))
}

// DEK unwraps a stack's data key and returns a cipher bound to that stack.
func (k *Keyring) DEK(stackID string, wrapped []byte) (*StackCipher, error) {
	dek, err := open(k.master, wrapped, []byte("dek:"+stackID))
	if err != nil {
		return nil, fmt.Errorf("unwrapping data key: %w", err)
	}
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}
	return &StackCipher{aead: aead, aad: []byte("value:" + stackID)}, nil
}

// StackCipher encrypts values for one stack. The stack ID (stable across renames) is used as
// additional authenticated data, so ciphertext copied to another stack does not decrypt.
type StackCipher struct {
	aead cipher.AEAD
	aad  []byte
}

func (c *StackCipher) Encrypt(plaintext []byte) ([]byte, error) {
	return seal(c.aead, plaintext, c.aad)
}
func (c *StackCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	return open(c.aead, ciphertext, c.aad)
}

func seal(aead cipher.AEAD, plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+aead.Overhead())
	out = append(out, formatV1)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plaintext, aad), nil
}

func open(aead cipher.AEAD, ciphertext, aad []byte) ([]byte, error) {
	ns := aead.NonceSize()
	if len(ciphertext) < 1+ns || ciphertext[0] != formatV1 {
		return nil, errors.New("malformed ciphertext")
	}
	return aead.Open(nil, ciphertext[1:1+ns], ciphertext[1+ns:], aad)
}
