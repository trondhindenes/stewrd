// Package keys implements server-side secret encryption (ADR 0003). Each stack's secrets are
// encrypted with that stack's own AES-256-GCM data key. Data keys are stored wrapped by the
// installation's master key, which comes from a key provider: a local file, a key service such as
// Google Cloud KMS (which never reveals the master key), or a secret store such as Google Secret
// Manager. The CLI never sees any of these keys; it calls /encrypt and /decrypt per value.
package keys

import (
	"go.opentelemetry.io/otel/attribute"

	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"stewrd/internal/obs"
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
	w, err := wrapWith(ctx, k.active, dek, dekAAD(stackID))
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
	dek, err := unwrapWith(ctx, p, wrapped, dekAAD(stackID))
	if err != nil {
		return nil, fmt.Errorf("unwrapping data key with %s: %w", p.ID(), err)
	}
	return dek, nil
}

// StackKey is one version of a stack's data key, wrapped by Provider. Rotating a stack's data
// key adds a version; older versions are kept so existing ciphertexts stay readable.
type StackKey struct {
	Version  uint32
	Provider string
	Wrapped  []byte
}

// Cipher unwraps every version of a stack's data key and returns a cipher bound to the stack. It
// encrypts with the newest version and decrypts with whichever version a ciphertext names.
func (k *Keyring) Cipher(ctx context.Context, stackID string, versions []StackKey) (*StackCipher, error) {
	if len(versions) == 0 {
		return nil, errors.New("stack has no data key")
	}
	c := &StackCipher{stackID: stackID, versions: map[uint32]cipher.AEAD{}}
	for i, v := range versions {
		dek, err := k.unwrap(ctx, stackID, v.Provider, v.Wrapped)
		if err != nil {
			return nil, fmt.Errorf("data key version %d: %w", v.Version, err)
		}
		aead, err := newAEAD(dek)
		if err != nil {
			return nil, err
		}
		c.versions[v.Version] = aead
		if i == 0 || v.Version > c.current {
			c.current = v.Version
		}
	}
	return c, nil
}

// DEK returns a cipher for a stack with a single, never-rotated data key.
func (k *Keyring) DEK(ctx context.Context, stackID, providerID string, wrapped []byte) (*StackCipher, error) {
	return k.Cipher(ctx, stackID, []StackKey{{Version: 0, Provider: providerID, Wrapped: wrapped}})
}

// Rewrap re-wraps a stack's data key with the active provider. The data key itself is unchanged,
// so existing ciphertexts stay valid. changed is false if it was already wrapped by the active
// provider.
func (k *Keyring) Rewrap(ctx context.Context, stackID, providerID string, wrapped []byte,
) (newWrapped []byte, newProviderID string, changed bool, err error) {
	if providerID == k.active.ID() {
		return wrapped, providerID, false, nil
	}
	return k.RewrapAlways(ctx, stackID, providerID, wrapped)
}

// RewrapAlways re-wraps a stack's data key with the active provider even if that provider already
// wrapped it, e.g. to move it to a key service's newest key version after a rotation there.
func (k *Keyring) RewrapAlways(ctx context.Context, stackID, providerID string, wrapped []byte,
) (newWrapped []byte, newProviderID string, changed bool, err error) {
	dek, err := k.unwrap(ctx, stackID, providerID, wrapped)
	if err != nil {
		return nil, "", false, err
	}
	w, err := wrapWith(ctx, k.active, dek, dekAAD(stackID))
	if err != nil {
		return nil, "", false, fmt.Errorf("wrapping data key with %s: %w", k.active.ID(), err)
	}
	return w, k.active.ID(), true, nil
}

// StackCipher encrypts values for one stack. The stack ID (stable across renames) is part of the
// additional authenticated data, so ciphertext copied to another stack does not decrypt.
//
// Ciphertext formats:
//
//	v1: 0x01 | nonce | sealed           data key version 0; AAD "value:<stack>"
//	v2: 0x02 | version (4 bytes, BE) | nonce | sealed
//	                                    data key version ≥ 1; AAD "value:<stack>:v<version>"
type StackCipher struct {
	stackID  string
	current  uint32
	versions map[uint32]cipher.AEAD
}

func (c *StackCipher) aad(version uint32) []byte {
	if version == 0 {
		return []byte("value:" + c.stackID)
	}
	return []byte(fmt.Sprintf("value:%s:v%d", c.stackID, version))
}

// Encrypt encrypts with the stack's current data key version.
func (c *StackCipher) Encrypt(plaintext []byte) ([]byte, error) {
	aead := c.versions[c.current]
	if c.current == 0 {
		return seal(aead, plaintext, c.aad(0))
	}
	ct, err := seal(aead, plaintext, c.aad(c.current))
	if err != nil {
		return nil, err
	}
	// Re-frame "0x01 | nonce | sealed" as "0x02 | version | nonce | sealed".
	out := make([]byte, 0, len(ct)+4)
	out = append(out, formatV2)
	out = binary.BigEndian.AppendUint32(out, c.current)
	return append(out, ct[1:]...), nil
}

// Decrypt decrypts with the data key version the ciphertext was made with.
func (c *StackCipher) Decrypt(ciphertext []byte) ([]byte, error) {
	version := c.KeyVersion(ciphertext)
	aead, ok := c.versions[version]
	if !ok {
		return nil, fmt.Errorf("data key version %d isn't available for this stack", version)
	}
	if version == 0 {
		return open(aead, ciphertext, c.aad(0))
	}
	if len(ciphertext) < 5 {
		return nil, errors.New("malformed ciphertext")
	}
	return open(aead, append([]byte{formatV1}, ciphertext[5:]...), c.aad(version))
}

// KeyVersion reports which data key version a ciphertext was made with.
func (c *StackCipher) KeyVersion(ciphertext []byte) uint32 {
	if len(ciphertext) >= 5 && ciphertext[0] == formatV2 {
		return binary.BigEndian.Uint32(ciphertext[1:5])
	}
	return 0
}

// CurrentVersion is the data key version new ciphertexts use.
func (c *StackCipher) CurrentVersion() uint32 { return c.current }

// formatV1 and formatV2 are the first byte of every ciphertext (see StackCipher).
const (
	formatV1 byte = 1
	formatV2 byte = 2
)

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

// wrapWith and unwrapWith call a provider with a span and a metric (a provider may be a remote
// key service).
func wrapWith(ctx context.Context, p Provider, dek, aad []byte) ([]byte, error) {
	ctx, span := obs.Span(ctx, "keys.wrap", attribute.String("keys.provider", p.ID()))
	w, err := p.Wrap(ctx, dek, aad)
	obs.KeyCalls.WithLabelValues(p.ID(), "wrap", span.End(err)).Inc()
	return w, err
}

func unwrapWith(ctx context.Context, p Provider, wrapped, aad []byte) ([]byte, error) {
	ctx, span := obs.Span(ctx, "keys.unwrap", attribute.String("keys.provider", p.ID()))
	dek, err := p.Unwrap(ctx, wrapped, aad)
	obs.KeyCalls.WithLabelValues(p.ID(), "unwrap", span.End(err)).Inc()
	return dek, err
}
