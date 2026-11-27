// Package keystest provides a fake key provider for tests.
package keystest

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"sync/atomic"
)

// Fake is an in-memory stand-in for a remote key service. Its master key never leaves it, like
// Cloud KMS, and it can be switched into an outage.
type Fake struct {
	id        string
	aead      cipher.AEAD
	down      atomic.Bool
	calls     atomic.Int64
	failAfter atomic.Int64 // >0: fail once calls exceed this
}

// ErrUnavailable is returned while the fake is down.
var ErrUnavailable = errors.New("fake key service unavailable")

func NewFake(id string) *Fake {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	return &Fake{id: id, aead: aead}
}

func (f *Fake) ID() string { return f.id }

// SetDown simulates an outage.
func (f *Fake) SetDown(down bool) { f.down.Store(down) }

// FailAfter makes the fake fail every request after the first n from now (0 turns it off).
func (f *Fake) FailAfter(n int64) {
	if n <= 0 {
		f.failAfter.Store(0)
		return
	}
	f.failAfter.Store(f.calls.Load() + n)
}

func (f *Fake) failing() bool {
	n := f.failAfter.Load()
	return f.down.Load() || (n > 0 && f.calls.Load() > n)
}

// Calls is how many wrap/unwrap requests the fake has received.
func (f *Fake) Calls() int64 { return f.calls.Load() }

func (f *Fake) Wrap(_ context.Context, dek, aad []byte) ([]byte, error) {
	f.calls.Add(1)
	if f.failing() {
		return nil, ErrUnavailable
	}
	nonce := make([]byte, f.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return f.aead.Seal(nonce, nonce, dek, aad), nil
}

func (f *Fake) Unwrap(_ context.Context, wrapped, aad []byte) ([]byte, error) {
	f.calls.Add(1)
	if f.failing() {
		return nil, ErrUnavailable
	}
	ns := f.aead.NonceSize()
	if len(wrapped) < ns {
		return nil, errors.New("malformed")
	}
	return f.aead.Open(nil, wrapped[:ns], wrapped[ns:], aad)
}
