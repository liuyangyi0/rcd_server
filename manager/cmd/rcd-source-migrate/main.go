// Administrative, one-time migration. Stop the manager through Semaphore first;
// this tool never stops/restarts services or modifies the Agent/lower configs.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rcd_manager/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	database := flag.String("database", "", "absolute manager.db path")
	backup := flag.String("backup", "", "new absolute backup filename; never overwritten")
	offline := flag.Bool("offline", false, "confirm target manager is stopped and controls are paused")
	flag.Parse()
	if !*offline || flag.NArg() != 0 || !filepath.IsAbs(*database) || !filepath.IsAbs(*backup) || filepath.Clean(*database) == filepath.Clean(*backup) {
		return fmt.Errorf("requires --offline --database ABSOLUTE_PATH --backup NEW_ABSOLUTE_PATH; stop manager first")
	}
	result, err := migrateDatabase(context.Background(), *database, *backup)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func migrateDatabase(ctx context.Context, database, backup string) (any, error) {
	info, err := os.Lstat(database)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database must be a regular file")
	}
	if _, err = os.Lstat(backup); !os.IsNotExist(err) {
		return nil, fmt.Errorf("backup already exists or cannot be checked")
	}
	// Verify the target manager is actually offline before taking a backup or
	// mutating the database.
	sockPath := filepath.Join(filepath.Dir(database), "release-control.sock")
	if conn, dialErr := net.DialTimeout("unix", sockPath, 500*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("target manager is still running (%s is active); stop manager first", sockPath)
	}
	db, err := sql.Open("sqlite", database)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 0`); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `BEGIN EXCLUSIVE`); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, fmt.Errorf("database is in use by another process; stop manager first: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, err
	}
	// Create the backup inside a private 0700 directory so VACUUM INTO never
	// exposes credentials or password hashes under a permissive umask before
	// chmod 0600 and atomic publication.
	backupDir := filepath.Dir(backup)
	tmpDir, err := os.MkdirTemp(backupDir, ".rcd-migrate-backup-*")
	if err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	tmpBackup := filepath.Join(tmpDir, "backup.db")
	// Back up before opening a writable repository. VACUUM INTO includes WAL
	// data; this one-time ID migration does not add a database schema version.
	_, err = conn.ExecContext(ctx, `VACUUM INTO '`+strings.ReplaceAll(tmpBackup, "'", "''")+`'`)
	closeConnErr := conn.Close()
	closeDBErr := db.Close()
	if err != nil {
		return nil, err
	}
	if closeConnErr != nil {
		return nil, closeConnErr
	}
	if closeDBErr != nil {
		return nil, closeDBErr
	}
	if err = os.Chmod(tmpBackup, 0o600); err != nil {
		return nil, err
	}
	f, err := os.Open(tmpBackup)
	if err != nil {
		return nil, err
	}
	syncErr := f.Sync()
	closeFileErr := f.Close()
	if syncErr != nil {
		return nil, syncErr
	}
	if closeFileErr != nil {
		return nil, closeFileErr
	}
	if err = installPrivateBackup(tmpBackup, backup, os.Link); err != nil {
		return nil, err
	}
	if dir, openErr := os.Open(backupDir); openErr == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	repo, err := store.Open(ctx, database, store.PassthroughProtector{})
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	return repo.NormalizeLegacySourceIDs(ctx)
}

func installPrivateBackup(srcPath, dstPath string, linkFn func(string, string) error) error {
	err := linkFn(srcPath, dstPath)
	if err == nil {
		_ = os.Remove(srcPath)
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("install backup: %w", err)
	}
	// Fallback for filesystems without hard links (FAT32/exFAT/SMB/cross-device):
	// publish exclusively with 0600 permissions so an existing backup is never overwritten.
	src, openSrcErr := os.Open(srcPath)
	if openSrcErr != nil {
		return fmt.Errorf("install backup: %w", openSrcErr)
	}
	defer src.Close()
	dst, openDstErr := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if openDstErr != nil {
		return fmt.Errorf("install backup: %w", openDstErr)
	}
	cleanupDst := true
	defer func() {
		if cleanupDst {
			_ = os.Remove(dstPath)
		}
	}()
	if _, copyErr := io.Copy(dst, src); copyErr != nil {
		_ = dst.Close()
		return fmt.Errorf("install backup: %w", copyErr)
	}
	if syncErr := dst.Sync(); syncErr != nil {
		_ = dst.Close()
		return fmt.Errorf("install backup: %w", syncErr)
	}
	if closeErr := dst.Close(); closeErr != nil {
		return fmt.Errorf("install backup: %w", closeErr)
	}
	cleanupDst = false
	_ = os.Remove(srcPath)
	return nil
}
