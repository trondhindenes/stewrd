// Package keys implements server-side secret encryption (ADR 0003). Each stack's secrets are
// encrypted with that stack's own AES-256-GCM data key. Data keys are stored wrapped by the
// installation's master key, which comes from a key provider: a local file, a key service such as
// Google Cloud KMS (which never reveals the master key), or a secret store such as Google Secret
// Manager. The CLI never sees any of these keys; it calls /encrypt and /decrypt per value.
package keys

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
)

// Provider wraps and unwraps data keys with a master key. aad binds a wrapped key to its stack.
type Provider interface {
	// ID identifies the provider and master key, and is recorded with every key it wraps, so
	// the right provider can be found to unwrap it later (even after the active one changes).
	ID() string
	Wrap(ctx context.Context, dek, aad []byte) ([]byte, error)
	Unwrap(ctx context.Context, wrapped, aad []byte) ([]byte, error)
}

// Keyring wraps new data keys with the active provider, and unwraps existing ones with whichever
// configured provider wrapped them.
type Keyring struct {
	active Provider
	byID   map[string]Provider
}

// NewKeyring returns a keyring that wraps new keys with active. others stay available for
// unwrapping keys they wrapped earlier (e.g. while moving from a local file to Cloud KMS).
func NewKeyring(active Provider, others ...Provider) *Keyring {
	k := &Keyring{active: active, byID: map[string]Provider{}}
	for _, p := range append([]Provider{active}, others...) {
		if p != nil {
			k.byID[p.ID()] = p
		}
	}
	return k
}

// Active is the provider that wraps new data keys.
func (k *Keyring) Active() Provider { return k.active }

// IsLocal reports whether the active provider keeps the master key in a local file.
func (k *Keyring) IsLocal() bool { return strings.HasPrefix(k.active.ID(), localPrefix) }

func dekAAD(stackID string) []byte { return []byte("dek:" + stackID) }

// NewWrappedDEK generates a data key for stackID and returns it wrapped by the active provider,
// with that provider's ID.
func (k *Keyring) NewWrappedDEK(ctx context.Context, stackID string) (wrapped []byte, providerID string, err error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, "", err
	}
	w, err := k.active.Wrap(ctx, dek, dekAAD(stackID))
	if err != nil {
		return nil, "", fmt.Errorf("wrapping data key with %s: %w", k.active.ID(), err)
	}
	return w, k.active.ID(), nil
}

func (k *Keyring) provider(providerID string) (Provider, error) {
	if providerID == "" {
		// Keys stored before providers were recorded were wrapped by the local master key file.
		for id, p := range k.byID {
			if strings.HasPrefix(id, localPrefix) {
				return p, nil
			}
		}
		return nil, errors.New("this data key was wrapped by the local master key file, which isn't configured")
	}
	p, ok := k.byID[providerID]
	if !ok {
		return nil, fmt.Errorf("this data key was wrapped by key provider %q, which isn't configured "+
			"(add it to STEWRD_PREVIOUS_KEY_PROVIDERS)", providerID)
	}
	return p, nil
}

func (k *Keyring) unwrap(ctx context.Context, stackID, providerID string, wrapped []byte) ([]byte, error) {
	p, err := k.provider(providerID)
	if err != nil {
		return nil, err
	}
	dek, err := p.Unwrap(ctx, wrapped, dekAAD(stackID))
	if err != nil {
		return nil, fmt.Errorf("unwrapping data key with %s: %w", p.ID(), err)
	}
	return dek, nil
}

// DEK unwraps a stack's data key and returns a cipher bound to that stack.
func (k *Keyring) DEK(ctx context.Context, stackID, providerID string, wrapped []byte) (*StackCipher, error) {
	dek, err := k.unwrap(ctx, stackID, providerID, wrapped)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}
	return &StackCipher{aead: aead, aad: []byte("value:" + stackID)}, nil
}

// Rewrap re-wraps a stack's data key with the active provider. The data key itself is unchanged,
// so existing ciphertexts stay valid. changed is false if it was already wrapped by the active
// provider.
func (k *Keyring) Rewrap(ctx context.Context, stackID, providerID string, wrapped []byte,
) (newWrapped []byte, newProviderID string, changed bool, err error) {
	if providerID == k.active.ID() {
		return wrapped, providerID, false, nil
	}
	dek, err := k.unwrap(ctx, stackID, providerID, wrapped)
	if err != nil {
		return nil, "", false, err
	}
	w, err := k.active.Wrap(ctx, dek, dekAAD(stackID))
	if err != nil {
		return nil, "", false, fmt.Errorf("wrapping data key with %s: %w", k.active.ID(), err)
	}
	return w, k.active.ID(), true, nil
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

// formatV1 is prepended to every ciphertext we produce so the format can evolve later.
const formatV1 byte = 1

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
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
