package keys

import (
	"bytes"
	"testing"
)

func TestStackBoundEncryption(t *testing.T) {
	kr, err := LoadMaster("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wa, _ := kr.NewWrappedDEK("stack-a")
	wb, _ := kr.NewWrappedDEK("stack-b")
	a, err := kr.DEK("stack-a", wa)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := kr.DEK("stack-b", wb)

	ct, err := a.Encrypt([]byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := a.Decrypt(ct)
	if err != nil || !bytes.Equal(pt, []byte("hunter2")) {
		t.Fatalf("round trip: %q %v", pt, err)
	}
	if _, err := b.Decrypt(ct); err == nil {
		t.Fatal("ciphertext from stack-a decrypted under stack-b")
	}
	// A wrapped DEK is bound to its stack ID too.
	if _, err := kr.DEK("stack-b", wa); err == nil {
		t.Fatal("stack-a DEK unwrapped as stack-b")
	}
}

func TestMasterKeyPersists(t *testing.T) {
	dir := t.TempDir()
	k1, _ := LoadMaster("", dir)
	w, _ := k1.NewWrappedDEK("s")
	k2, err := LoadMaster("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k2.DEK("s", w); err != nil {
		t.Fatalf("reloaded master key can't unwrap: %v", err)
	}
}
