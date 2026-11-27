package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCert(t *testing.T, dir, cn string, mod time.Time) (string, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{cn}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	cert, keyf := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	_ = os.WriteFile(keyf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	_ = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.Chtimes(cert, mod, mod)
	return cert, keyf
}

func TestRenewedCertificatesArePickedUpWithoutARestart(t *testing.T) {
	dir := t.TempDir()
	cert, key := writeCert(t, dir, "old.example", time.Now().Add(-time.Minute))
	cr, err := newCertReloader(cert, key, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	cn := func() string {
		c, err := cr.GetCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		leaf, _ := x509.ParseCertificate(c.Certificate[0])
		return leaf.Subject.CommonName
	}
	if cn() != "old.example" {
		t.Fatal("initial certificate")
	}
	writeCert(t, dir, "new.example", time.Now())
	cr.mu.Lock()
	cr.checked = time.Time{} // as if the check interval had passed
	cr.mu.Unlock()
	if got := cn(); got != "new.example" {
		t.Fatalf("after renewal: %s", got)
	}
}

func TestTrustedProxyList(t *testing.T) {
	ps, err := parsePrefixes("10.0.0.0/8, 192.168.1.7 ,fd00::/8")
	if err != nil || len(ps) != 3 || ps[1].Bits() != 32 {
		t.Fatalf("%v %v", ps, err)
	}
	if _, err := parsePrefixes("not-an-ip"); err == nil {
		t.Fatal("a bad entry was accepted")
	}
}
