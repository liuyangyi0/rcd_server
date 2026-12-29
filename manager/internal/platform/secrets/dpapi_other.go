//go:build !windows

package secrets

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	machineKeyFileName = ".machine-credentials.key"
	machineKeySize     = 32
)

var (
	machineEntropy      = []byte("RcdManager/credentials/v1")
	machineCipherPrefix = []byte("rcdm-gcm-v1:")
)

type localFileProtector struct {
	keyDir string
	mu     sync.Mutex
	key    []byte
}

// NewMachineProtector returns a local AES-256-GCM credential protector backed
// by a mode-0600 key file in keyDirs[0] (or RCD_MANAGER_DATA_DIR / user config
// directory when omitted).
func NewMachineProtector(keyDirs ...string) Protector {
	dir := ""
	if len(keyDirs) > 0 {
		dir = strings.TrimSpace(keyDirs[0])
	}
	return &localFileProtector{keyDir: dir}
}

func (p *localFileProtector) keyPath() (string, error) {
	dir := p.keyDir
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("RCD_MANAGER_DATA_DIR"))
	}
	if dir == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil || strings.TrimSpace(cfgDir) == "" {
			return "", errors.New("machine credential key directory is unavailable")
		}
		dir = filepath.Join(cfgDir, "rcd-manager")
	}
	return filepath.Join(dir, machineKeyFileName), nil
}

func (p *localFileProtector) loadOrCreateKey(create bool) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.key) == machineKeySize {
		out := make([]byte, machineKeySize)
		copy(out, p.key)
		return out, nil
	}
	path, err := p.keyPath()
	if err != nil {
		return nil, err
	}
	key, err := readMachineKey(path)
	if err == nil {
		p.key = append([]byte(nil), key...)
		return key, nil
	}
	if !create || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key, err = createMachineKey(path)
	if err != nil {
		return nil, err
	}
	p.key = append([]byte(nil), key...)
	return key, nil
}

func readMachineKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("machine credential key must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("machine credential key has unsafe permissions %04o; expected 0600", info.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("machine credential key failed permission verification")
	}
	raw, err := io.ReadAll(io.LimitReader(f, machineKeySize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) != machineKeySize {
		return nil, errors.New("machine credential key has invalid length")
	}
	return raw, nil
}

func createMachineKey(path string) ([]byte, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create machine credential key directory: %w", err)
	}
	key := make([]byte, machineKeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate machine credential key: %w", err)
	}
	var suffix [8]byte
	if _, err := io.ReadFull(rand.Reader, suffix[:]); err != nil {
		clear(key)
		return nil, fmt.Errorf("generate temp key suffix: %w", err)
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".machine-credentials.key.%s.tmp", hex.EncodeToString(suffix[:])))
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		clear(key)
		return nil, fmt.Errorf("create temp machine credential key: %w", err)
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		clear(key)
		return nil, fmt.Errorf("write machine credential key: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		clear(key)
		return nil, fmt.Errorf("sync machine credential key: %w", err)
	}
	if err := f.Close(); err != nil {
		clear(key)
		return nil, fmt.Errorf("close machine credential key: %w", err)
	}
	// os.Link atomically publishes the fully written 0600 key without replacing
	// an existing key if another process raced creation.
	if err := os.Link(tmpPath, path); err != nil {
		clear(key)
		if errors.Is(err, os.ErrExist) {
			return readMachineKey(path)
		}
		// Fallback for filesystems without hard links: exclusive 0600 creation.
		direct, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if openErr != nil {
			if errors.Is(openErr, os.ErrExist) {
				return readMachineKey(path)
			}
			return nil, fmt.Errorf("install machine credential key: %w", openErr)
		}
		fresh := make([]byte, machineKeySize)
		if _, randErr := io.ReadFull(rand.Reader, fresh); randErr != nil {
			_ = direct.Close()
			_ = os.Remove(path)
			return nil, randErr
		}
		if _, writeErr := direct.Write(fresh); writeErr != nil {
			_ = direct.Close()
			_ = os.Remove(path)
			clear(fresh)
			return nil, writeErr
		}
		if syncErr := direct.Sync(); syncErr != nil {
			_ = direct.Close()
			_ = os.Remove(path)
			clear(fresh)
			return nil, syncErr
		}
		if closeErr := direct.Close(); closeErr != nil {
			_ = os.Remove(path)
			clear(fresh)
			return nil, closeErr
		}
		syncDirectory(dir)
		return fresh, nil
	}
	_ = os.Remove(tmpPath)
	cleanupTmp = false
	syncDirectory(dir)
	return key, nil
}

func syncDirectory(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func (p *localFileProtector) Protect(_ context.Context, plaintext []byte) ([]byte, error) {
	key, err := p.loadOrCreateKey(true)
	if err != nil {
		return nil, fmt.Errorf("machine credential protect: %w", err)
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("machine credential cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("machine credential gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("machine credential nonce: %w", err)
	}
	out := make([]byte, 0, len(machineCipherPrefix)+len(nonce)+len(plaintext)+gcm.Overhead())
	out = append(out, machineCipherPrefix...)
	out = append(out, nonce...)
	out = gcm.Seal(out, nonce, plaintext, machineEntropy)
	return out, nil
}

func (p *localFileProtector) Unprotect(_ context.Context, ciphertext []byte) ([]byte, error) {
	if !bytes.HasPrefix(ciphertext, machineCipherPrefix) {
		return nil, errors.New("machine credential unprotect: unsupported ciphertext format")
	}
	key, err := p.loadOrCreateKey(false)
	if err != nil {
		return nil, fmt.Errorf("machine credential unprotect: %w", err)
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("machine credential cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("machine credential gcm: %w", err)
	}
	body := ciphertext[len(machineCipherPrefix):]
	nonceSize := gcm.NonceSize()
	if len(body) < nonceSize+gcm.Overhead() {
		return nil, errors.New("machine credential unprotect: ciphertext truncated")
	}
	nonce, sealed := body[:nonceSize], body[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, sealed, machineEntropy)
	if err != nil {
		return nil, fmt.Errorf("machine credential unprotect: %w", err)
	}
	if plaintext == nil {
		return []byte{}, nil
	}
	return plaintext, nil
}
