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
