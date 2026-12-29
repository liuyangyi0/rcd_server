package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"rcd_manager/internal/store"
)

func TestMigrateDatabaseCreatesPrivateBackupAndRejectsBusyDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "manager.db")
	repo, err := store.Open(ctx, dbPath, store.PassthroughProtector{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}

	// Hold an active write lock to verify the offline check rejects busy DBs.
	blocker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	backupPath := filepath.Join(dir, "backup.db")
	if _, err := migrateDatabase(ctx, dbPath, backupPath); err == nil {
		_ = conn.Close()
		t.Fatal("migrateDatabase succeeded while another process held a write lock")
	}
	if _, err := os.Lstat(backupPath); !os.IsNotExist(err) {
		_ = conn.Close()
		t.Fatalf("failed busy-DB check left backup behind: %v", err)
	}
	_, _ = conn.ExecContext(ctx, `ROLLBACK`)
	_ = conn.Close()
	_ = blocker.Close()

	if _, err := migrateDatabase(ctx, dbPath, backupPath); err != nil {
		t.Fatalf("migrateDatabase: %v", err)
	}
	info, err := os.Lstat(backupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions = %04o, want 0600", info.Mode().Perm())
	}
	// Never overwrite an existing backup.
	if _, err := migrateDatabase(ctx, dbPath, backupPath); err == nil {
		t.Fatal("migrateDatabase overwrote existing backup")
	}
}

func TestInstallPrivateBackupFallbackAndNoOverwrite(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("sqlite-backup-payload")
	srcPath := filepath.Join(dir, "tmp-backup.db")
	dstPath := filepath.Join(dir, "backup.db")
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	// Non-ErrExist link failure (e.g. FAT32/exFAT/SMB/cross-device) falls back to exclusive 0600 copy.
	unsupportedLink := func(string, string) error { return errors.New("hard links not supported") }
	if err := installPrivateBackup(srcPath, dstPath, unsupportedLink); err != nil {
		t.Fatalf("installPrivateBackup fallback error = %v", err)
	}
	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("fallback backup content = %q, want %q", got, payload)
	}
	info, err := os.Lstat(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("fallback backup permissions = %04o, want 0600", info.Mode().Perm())
	}
	if _, err := os.Lstat(srcPath); !os.IsNotExist(err) {
		t.Fatalf("temporary backup was not removed after fallback: %v", err)
	}

	// ErrExist from link must fail without overwriting the existing destination.
	src2 := filepath.Join(dir, "tmp-backup-2.db")
	if err := os.WriteFile(src2, []byte("new-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installPrivateBackup(src2, dstPath, func(string, string) error { return os.ErrExist }); err == nil {
		t.Fatal("installPrivateBackup succeeded despite os.ErrExist")
	}
	// Fallback O_EXCL must also refuse to overwrite an existing destination.
	if err := installPrivateBackup(src2, dstPath, unsupportedLink); err == nil {
		t.Fatal("installPrivateBackup fallback overwrote existing destination")
	}
	stillOriginal, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stillOriginal, payload) {
		t.Fatalf("existing backup was modified: %q", stillOriginal)
	}
}
