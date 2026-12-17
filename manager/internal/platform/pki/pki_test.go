package pki

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"testing"
)

func TestEnsureCreatesReusablePair(t *testing.T) {
	dir := t.TempDir()
	pair, err := Ensure(dir, "manager.local")
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	certificatePEM, err := os.ReadFile(pair.CertificatePath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	block, _ := pem.Decode(certificatePEM)
	if block == nil {
		t.Fatal("certificate PEM could not be decoded")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("ParseCertificate() error = %v", err)
	}
	if len(certificate.URIs) != 1 || certificate.URIs[0].String() != ApplicationURI {
		t.Fatalf("certificate URIs = %v", certificate.URIs)
	}
	if certificate.KeyUsage&x509.KeyUsageContentCommitment == 0 {
		t.Fatalf("certificate KeyUsage = %v, missing KeyUsageContentCommitment", certificate.KeyUsage)
	}
	if len(certificate.DNSNames) < 1 {
		t.Fatal("certificate has no DNS names")
	}
	second, err := Ensure(dir, "different.local")
	if err != nil {
		t.Fatalf("second Ensure() error = %v", err)
	}
	if second != pair {
		t.Fatalf("second pair = %+v, want %+v", second, pair)
	}
}

func TestEnsureRejectsHalfPairCertOrKey(t *testing.T) {
	t.Run("certificate without private key", func(t *testing.T) {
		dir := t.TempDir()
		pair, err := Ensure(dir, "manager.local")
		if err != nil {
			t.Fatalf("initial Ensure() error = %v", err)
		}
		if err := os.Remove(pair.PrivateKeyPath); err != nil {
			t.Fatalf("Remove(key) error = %v", err)
		}
		if _, err := Ensure(dir, "manager.local"); err == nil {
			t.Fatal("Ensure() unexpectedly succeeded with only certificate present")
		}
		if _, err := os.Stat(pair.PrivateKeyPath); !os.IsNotExist(err) {
			t.Fatalf("Ensure() unexpectedly regenerated missing key: err=%v", err)
		}
	})

	t.Run("private key without certificate", func(t *testing.T) {
		dir := t.TempDir()
		pair, err := Ensure(dir, "manager.local")
		if err != nil {
			t.Fatalf("initial Ensure() error = %v", err)
		}
		if err := os.Remove(pair.CertificatePath); err != nil {
			t.Fatalf("Remove(cert) error = %v", err)
		}
		if _, err := Ensure(dir, "manager.local"); err == nil {
			t.Fatal("Ensure() unexpectedly succeeded with only private key present")
		}
		if _, err := os.Stat(pair.CertificatePath); !os.IsNotExist(err) {
			t.Fatalf("Ensure() unexpectedly regenerated missing certificate: err=%v", err)
		}
	})
}
