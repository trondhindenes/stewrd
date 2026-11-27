package keys_test

import (
	"bytes"
	"context"
	"testing"

	"stewrd/internal/keys"
	"stewrd/internal/keys/keystest"
)

// Every Provider must pass this contract.
func runContract(t *testing.T, p keys.Provider) {
	ctx := context.Background()
	dek := bytes.Repeat([]byte{7}, 32)

	t.Run("wrap and unwrap round-trip", func(t *testing.T) {
		w, err := p.Wrap(ctx, dek, []byte("dek:stack-a"))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(w, dek) {
			t.Fatal("wrapped key contains the plaintext key")
		}
		got, err := p.Unwrap(ctx, w, []byte("dek:stack-a"))
		if err != nil || !bytes.Equal(got, dek) {
			t.Fatalf("unwrap: %x %v", got, err)
		}
	})
	t.Run("a wrapped key is bound to its stack", func(t *testing.T) {
		w, _ := p.Wrap(ctx, dek, []byte("dek:stack-a"))
		if _, err := p.Unwrap(ctx, w, []byte("dek:stack-b")); err == nil {
			t.Fatal("stack-a's key unwrapped as stack-b")
		}
	})
	t.Run("tampering is detected", func(t *testing.T) {
		w, _ := p.Wrap(ctx, dek, []byte("dek:stack-a"))
		w[len(w)-1] ^= 1
		if _, err := p.Unwrap(ctx, w, []byte("dek:stack-a")); err == nil {
			t.Fatal("tampered key unwrapped")
		}
	})
	t.Run("has a stable ID", func(t *testing.T) {
		if p.ID() == "" {
			t.Fatal("empty provider ID")
		}
	})
}

func TestLocalFileProvider(t *testing.T) {
	p, err := keys.LoadLocal("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runContract(t, p)
}

func TestFakeProvider(t *testing.T) {
	runContract(t, keystest.NewFake("fake-kms"))
}

func TestLocalKeyFilePersists(t *testing.T) {
	dir := t.TempDir()
	p1, _ := keys.LoadLocal("", dir)
	w, _ := p1.Wrap(context.Background(), []byte("0123456789abcdef0123456789abcdef"), []byte("dek:s"))
	p2, err := keys.LoadLocal("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if p1.ID() != p2.ID() {
		t.Fatalf("ID changed on reload: %s vs %s", p1.ID(), p2.ID())
	}
	if _, err := p2.Unwrap(context.Background(), w, []byte("dek:s")); err != nil {
		t.Fatalf("reloaded key can't unwrap: %v", err)
	}
}

func TestStackCiphersAreBoundToTheirStack(t *testing.T) {
	ctx := context.Background()
	kr := keys.NewKeyring(keystest.NewFake("k"))
	wa, pa, _ := kr.NewWrappedDEK(ctx, "stack-a")
	wb, pb, _ := kr.NewWrappedDEK(ctx, "stack-b")
	a, err := kr.DEK(ctx, "stack-a", pa, wa)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := kr.DEK(ctx, "stack-b", pb, wb)
	ct, _ := a.Encrypt([]byte("hunter2"))
	if pt, err := a.Decrypt(ct); err != nil || string(pt) != "hunter2" {
		t.Fatalf("round trip: %q %v", pt, err)
	}
	if _, err := b.Decrypt(ct); err == nil {
		t.Fatal("stack-a's secret decrypted under stack-b")
	}
}

func TestKeysWrappedByAnOldProviderStayReadable(t *testing.T) {
	ctx := context.Background()
	oldP, newP := keystest.NewFake("old"), keystest.NewFake("new")

	before := keys.NewKeyring(oldP)
	w, pid, _ := before.NewWrappedDEK(ctx, "s")
	c1, _ := before.DEK(ctx, "s", pid, w)
	ct, _ := c1.Encrypt([]byte("hunter2"))

	after := keys.NewKeyring(newP, oldP) // new provider active, old still configured
	c2, err := after.DEK(ctx, "s", pid, w)
	if err != nil {
		t.Fatalf("old key under new keyring: %v", err)
	}
	if pt, err := c2.Decrypt(ct); err != nil || string(pt) != "hunter2" {
		t.Fatalf("decrypt: %q %v", pt, err)
	}
	if _, id, _ := after.NewWrappedDEK(ctx, "t"); id != "new" {
		t.Fatalf("new stacks wrapped by %q, want the active provider", id)
	}

	// Rewrapping moves the key to the active provider; the old one is then no longer needed.
	w2, id2, changed, err := after.Rewrap(ctx, "s", pid, w)
	if err != nil || !changed || id2 != "new" {
		t.Fatalf("rewrap: changed=%v id=%q err=%v", changed, id2, err)
	}
	onlyNew := keys.NewKeyring(newP)
	c3, err := onlyNew.DEK(ctx, "s", id2, w2)
	if err != nil {
		t.Fatal(err)
	}
	if pt, _ := c3.Decrypt(ct); string(pt) != "hunter2" {
		t.Fatal("secret unreadable after rewrap")
	}
	if _, _, changed, _ := onlyNew.Rewrap(ctx, "s", id2, w2); changed {
		t.Fatal("rewrap of an already-current key reported a change")
	}
}

func TestUnknownProviderIsAnError(t *testing.T) {
	kr := keys.NewKeyring(keystest.NewFake("a"))
	if _, err := kr.DEK(context.Background(), "s", "gcpkms:projects/x", []byte{1, 2, 3}); err == nil {
		t.Fatal("unwrapping with an unconfigured provider succeeded")
	}
}

func wrapped(t *testing.T, kr *keys.Keyring, stack string, version uint32) keys.StackKey {
	t.Helper()
	w, p, err := kr.NewWrappedDEK(context.Background(), stack)
	if err != nil {
		t.Fatal(err)
	}
	return keys.StackKey{Version: version, Provider: p, Wrapped: w}
}

func TestRotatedStacksStillDecryptOldSecrets(t *testing.T) {
	ctx := context.Background()
	kr := keys.NewKeyring(keystest.NewFake("k"))
	v0 := wrapped(t, kr, "s", 0)
	before, err := kr.Cipher(ctx, "s", []keys.StackKey{v0})
	if err != nil {
		t.Fatal(err)
	}
	old, _ := before.Encrypt([]byte("old secret"))

	v1 := wrapped(t, kr, "s", 1)
	after, err := kr.Cipher(ctx, "s", []keys.StackKey{v0, v1})
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := after.Decrypt(old); err != nil || string(pt) != "old secret" {
		t.Fatalf("old ciphertext after rotation: %q %v", pt, err)
	}
	fresh, _ := after.Encrypt([]byte("new secret"))
	if after.KeyVersion(fresh) != 1 || after.KeyVersion(old) != 0 {
		t.Fatalf("key versions: new %d, old %d", after.KeyVersion(fresh), after.KeyVersion(old))
	}
	// Without the old key version, the old secret is unreadable, and the new one still works.
	onlyNew, _ := kr.Cipher(ctx, "s", []keys.StackKey{v1})
	if _, err := onlyNew.Decrypt(old); err == nil {
		t.Fatal("old ciphertext decrypted without its key version")
	}
	if pt, err := onlyNew.Decrypt(fresh); err != nil || string(pt) != "new secret" {
		t.Fatalf("new ciphertext: %q %v", pt, err)
	}
}

func TestVersionedCiphertextsAreBoundToTheirStack(t *testing.T) {
	ctx := context.Background()
	kr := keys.NewKeyring(keystest.NewFake("k"))
	a, _ := kr.Cipher(ctx, "a", []keys.StackKey{wrapped(t, kr, "a", 0), wrapped(t, kr, "a", 1)})
	b, _ := kr.Cipher(ctx, "b", []keys.StackKey{wrapped(t, kr, "b", 0), wrapped(t, kr, "b", 1)})
	ct, _ := a.Encrypt([]byte("x"))
	if _, err := b.Decrypt(ct); err == nil {
		t.Fatal("stack a's v1 ciphertext decrypted under stack b")
	}
}
