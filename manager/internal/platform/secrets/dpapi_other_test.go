//go:build !windows

package secrets

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLocalFileProtectorRoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	p1 := NewMachineProtector(dir)

	// Unprotect must not create a key file when absent.
	if _, err := p1.Unprotect(ctx, append(append([]byte{}, machineCipherPrefix...), make([]byte, 32)...)); err == nil {
		t.Fatal("Unprotect succeeded without a key file")
	}
	keyPath := filepath.Join(dir, machineKeyFileName)
	if _, err := os.Lstat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("Unprotect created key file: err=%v", err)
	}

	want := []byte("lower-opc-secret-password")
	ciphertext, err := p1.Protect(ctx, want)
	if err != nil {
		t.Fatalf("Protect: %v", err)
	}
	if bytes.Equal(ciphertext, want) {
		t.Fatal("Protect returned plaintext")
	}
	info, err := os.Lstat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key permissions = %04o, want 0600", info.Mode().Perm())
	}

	// A fresh protector instance reading the same directory decrypts cleanly.
	p2 := NewMachineProtector(dir)
	got, err := p2.Unprotect(ctx, ciphertext)
	if err != nil {
		t.Fatalf("Unprotect: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("round trip = %q, want %q", got, want)
	}

	// Empty plaintext must round-trip without returning nil or aliasing input.
	emptyCipher, err := p2.Protect(ctx, []byte{})
	if err != nil {
		t.Fatalf("Protect(empty): %v", err)
	}
	emptyPlain, err := p2.Unprotect(ctx, emptyCipher)
	if err != nil || emptyPlain == nil || len(emptyPlain) != 0 {
		t.Fatalf("Unprotect(empty) = %#v, %v", emptyPlain, err)
	}

	// Tampered ciphertext must fail authentication.
	tampered := append([]byte(nil), ciphertext...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := p2.Unprotect(ctx, tampered); err == nil {
		t.Fatal("Unprotect accepted tampered ciphertext")
	}

	// Overly permissive key file must be rejected.
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	p3 := NewMachineProtector(dir)
	if _, err := p3.Unprotect(ctx, ciphertext); err == nil {
		t.Fatal("Unprotect accepted 0644 key file")
	}
}
