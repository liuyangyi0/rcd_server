package logging

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRotatingWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.log")
	w, err := newRotatingWriter(path, 8, 2)
	if err != nil {
		t.Fatalf("newRotatingWriter() error = %v", err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("first Write() error = %v", err)
	}
	if _, err := w.Write([]byte("next")); err != nil {
		t.Fatalf("second Write() error = %v", err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
}

func TestFanOutWriterWritesFileWhenStderrFails(t *testing.T) {
	var fileBuffer bytes.Buffer
	writer := fanOutWriter{
		primary:   &fileBuffer,
		secondary: failingWriter{err: errors.New("invalid stderr handle")},
	}
	logger := slog.New(slog.NewJSONHandler(writer, nil))
	logger.Info("service started", "port", 4840)

	got := fileBuffer.String()
	if !strings.Contains(got, `"msg":"service started"`) || !strings.Contains(got, `"port":4840`) {
		t.Fatalf("file log output = %q", got)
	}
}

func TestRotatingWriterRecoversAfterRenameFailureAndReopensUntilClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manager.log")
	w, err := newRotatingWriter(path, 8, 2)
	if err != nil {
		t.Fatalf("newRotatingWriter() error = %v", err)
	}
	currentTime := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return currentTime }
	failRename := true
	w.rename = func(oldPath, newPath string) error {
		if failRename {
			return errors.New("sharing violation")
		}
		return os.Rename(oldPath, newPath)
	}

	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("initial Write() error = %v", err)
	}
	// Trigger rotation while rename fails; file must be reopened and keep logging.
	if _, err := w.Write([]byte("during")); err != nil {
		t.Fatalf("Write() during rename failure error = %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(content) != "12345678during" {
		t.Fatalf("active log content during failed rotation = %q", string(content))
	}

	// Simulate nil file handle while not closed; Write must lazily reopen and
	// rotate once the retry cooldown expires.
	w.mu.Lock()
	_ = w.file.Close()
	w.file = nil
	w.mu.Unlock()
	failRename = false
	currentTime = currentTime.Add(rotateRetryCooldown)
	if _, err := w.Write([]byte("after")); err != nil {
		t.Fatalf("Write() after recovery error = %v", err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("ReadFile(backup) error = %v", err)
	}
	if string(backup) != "12345678during" {
		t.Fatalf("backup content = %q", string(backup))
	}
	active, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(active) error = %v", err)
	}
	if string(active) != "after" {
		t.Fatalf("active content after rotation = %q", string(active))
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := w.Write([]byte("closed")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write() after Close() error = %v, want os.ErrClosed", err)
	}
}

func TestRotatingWriterPreservesBackupsAndThrottlesWhenActiveLogLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rcd-manager.log")
	w, err := newRotatingWriter(path, 8, 3)
	if err != nil {
		t.Fatalf("newRotatingWriter() error = %v", err)
	}
	defer w.Close()

	for i := 1; i <= 3; i++ {
		backupPath := fmt.Sprintf("%s.%d", path, i)
		if err := os.WriteFile(backupPath, []byte(fmt.Sprintf("backup-%d", i)), 0o640); err != nil {
			t.Fatalf("seed %s: %v", backupPath, err)
		}
	}

	currentTime := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return currentTime }
	activeRenameAttempts := 0
	w.rename = func(oldPath, newPath string) error {
		if oldPath == path {
			activeRenameAttempts++
			return errors.New("sharing violation: active log locked by reader")
		}
		return os.Rename(oldPath, newPath)
	}

	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("initial Write() error = %v", err)
	}
	for i := range 10 {
		currentTime = currentTime.Add(100 * time.Millisecond)
		if _, err := w.Write([]byte(fmt.Sprintf("line-%02d\n", i))); err != nil {
			t.Fatalf("Write(%d) error = %v", i, err)
		}
	}

	if activeRenameAttempts != 1 {
		t.Fatalf("active rename attempts during 5s cooldown = %d, want 1", activeRenameAttempts)
	}
	for i := 1; i <= 3; i++ {
		backupPath := fmt.Sprintf("%s.%d", path, i)
		got, err := os.ReadFile(backupPath)
		if err != nil {
			t.Fatalf("backup %s missing after failed active rotation: %v", backupPath, err)
		}
		want := fmt.Sprintf("backup-%d", i)
		if string(got) != want {
			t.Fatalf("backup %s = %q, want %q", backupPath, string(got), want)
		}
	}
}

func TestRotatingWriterZeroBackupsTruncatesWithoutLooping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rcd-manager.log")
	w, err := newRotatingWriter(path, 8, 0)
	if err != nil {
		t.Fatalf("newRotatingWriter() error = %v", err)
	}
	defer w.Close()

	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("first Write() error = %v", err)
	}
	if _, err := w.Write([]byte("abcd")); err != nil {
		t.Fatalf("second Write() error = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != "abcd" {
		t.Fatalf("active log after zero-backup rotate = %q, want %q", string(got), "abcd")
	}
	if _, err := os.Stat(path + ".1"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected backup file with maxBackups=0: err=%v", err)
	}
}

func TestRotatingWriterRollsBackBackupsWhenDot1IsLockedAcrossRepeatedRotations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rcd-manager.log")
	w, err := newRotatingWriter(path, 8, 3)
	if err != nil {
		t.Fatalf("newRotatingWriter() error = %v", err)
	}
	defer w.Close()

	for i := 1; i <= 3; i++ {
		backupPath := fmt.Sprintf("%s.%d", path, i)
		if err := os.WriteFile(backupPath, []byte(fmt.Sprintf("backup-%d", i)), 0o640); err != nil {
			t.Fatalf("seed %s: %v", backupPath, err)
		}
	}

	currentTime := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return currentTime }
	lockDot1 := true
	w.rename = func(oldPath, newPath string) error {
		if lockDot1 && oldPath == path+".1" {
			return errors.New("sharing violation: .1 locked by reader")
		}
		return os.Rename(oldPath, newPath)
	}

	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("initial Write() error = %v", err)
	}
	// Advance past cooldown repeatedly so rotation attempts happen multiple times
	// while .1 remains locked. Neither .2 nor .3 may be deleted or shifted away.
	for attempt := range 5 {
		currentTime = currentTime.Add(rotateRetryCooldown + time.Second)
		if _, err := w.Write([]byte(fmt.Sprintf("try-%d\n", attempt))); err != nil {
			t.Fatalf("Write(attempt=%d) error = %v", attempt, err)
		}
		for i := 1; i <= 3; i++ {
			backupPath := fmt.Sprintf("%s.%d", path, i)
			got, err := os.ReadFile(backupPath)
			if err != nil {
				t.Fatalf("attempt %d: backup %s missing: %v", attempt, backupPath, err)
			}
			want := fmt.Sprintf("backup-%d", i)
			if string(got) != want {
				t.Fatalf("attempt %d: backup %s = %q, want %q", attempt, backupPath, string(got), want)
			}
		}
		if _, err := os.Stat(path + ".4"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt %d: overflow backup .4 was not rolled back: err=%v", attempt, err)
		}
	}

	// Once .1 is unlocked, the next rotation succeeds and shifts backups cleanly.
	lockDot1 = false
	currentTime = currentTime.Add(rotateRetryCooldown + time.Second)
	if _, err := w.Write([]byte("fresh")); err != nil {
		t.Fatalf("Write() after unlock error = %v", err)
	}
	got2, err := os.ReadFile(path + ".2")
	if err != nil || string(got2) != "backup-1" {
		t.Fatalf(".2 after recovery = %q err=%v, want backup-1", string(got2), err)
	}
	got3, err := os.ReadFile(path + ".3")
	if err != nil || string(got3) != "backup-2" {
		t.Fatalf(".3 after recovery = %q err=%v, want backup-2", string(got3), err)
	}
	if _, err := os.Stat(path + ".4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("overflow .4 remained after successful rotation: err=%v", err)
	}
}

func TestRotatingWriterRecoversLeftoverStagingFileOnStartupAndBeforeRotate(t *testing.T) {
	t.Run("startup recovers leftover .rotating into .1", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "rcd-manager.log")
		if err := os.WriteFile(path+".1", []byte("older-backup"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".rotating", []byte("crash-time-logs"), 0o640); err != nil {
			t.Fatal(err)
		}
		w, err := newRotatingWriter(path, 8, 3)
		if err != nil {
			t.Fatalf("newRotatingWriter() error = %v", err)
		}
		defer w.Close()

		if _, err := os.Stat(path + ".rotating"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("leftover .rotating still present after startup: err=%v", err)
		}
		got1, err := os.ReadFile(path + ".1")
		if err != nil || string(got1) != "crash-time-logs" {
			t.Fatalf(".1 after startup recovery = %q err=%v, want crash-time-logs", string(got1), err)
		}
		got2, err := os.ReadFile(path + ".2")
		if err != nil || string(got2) != "older-backup" {
			t.Fatalf(".2 after startup recovery = %q err=%v, want older-backup", string(got2), err)
		}
	})

	t.Run("rotate recovers leftover .rotating without overwriting it", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "rcd-manager.log")
		w, err := newRotatingWriter(path, 8, 3)
		if err != nil {
			t.Fatalf("newRotatingWriter() error = %v", err)
		}
		defer w.Close()
		if _, err := w.Write([]byte("12345678")); err != nil {
			t.Fatal(err)
		}
		// Simulate a leftover .rotating file appearing before rotation.
		if err := os.WriteFile(path+".rotating", []byte("crashed-batch"), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("new-active")); err != nil {
			t.Fatal(err)
		}
		got1, err := os.ReadFile(path + ".1")
		if err != nil || string(got1) != "12345678" {
			t.Fatalf(".1 = %q err=%v, want 12345678", string(got1), err)
		}
		got2, err := os.ReadFile(path + ".2")
		if err != nil || string(got2) != "crashed-batch" {
			t.Fatalf(".2 = %q err=%v, want crashed-batch (leftover .rotating was lost!)", string(got2), err)
		}
	})
}
