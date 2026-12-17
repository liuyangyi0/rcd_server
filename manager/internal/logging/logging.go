package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	defaultMaxBytes     = int64(10 * 1024 * 1024)
	defaultBackups      = 5
	rotateRetryCooldown = 5 * time.Second
)

func Setup(dir string, development bool) (*slog.Logger, io.Closer, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, nil, fmt.Errorf("create log directory: %w", err)
	}
	writer, err := newRotatingWriter(filepath.Join(dir, "rcd-manager.log"), defaultMaxBytes, defaultBackups)
	if err != nil {
		return nil, nil, err
	}
	level := slog.LevelInfo
	if development {
		level = slog.LevelDebug
	}
	handler := slog.NewJSONHandler(fanOutWriter{primary: writer, secondary: os.Stderr}, &slog.HandlerOptions{Level: level})
	return slog.New(handler), writer, nil
}

// fanOutWriter writes to the primary file log first and mirrors to secondary
// (typically os.Stderr) best-effort so an invalid/broken service stderr handle
// never blocks or suppresses file logging.
type fanOutWriter struct {
	primary   io.Writer
	secondary io.Writer
}

func (w fanOutWriter) Write(value []byte) (int, error) {
	var n int
	var err error
	if w.primary != nil {
		n, err = w.primary.Write(value)
	} else {
		n = len(value)
	}
	if w.secondary != nil {
		_, _ = w.secondary.Write(value)
	}
	return n, err
}

type rotatingWriter struct {
	mu              sync.Mutex
	path            string
	maxBytes        int64
	maxBackups      int
	file            *os.File
	size            int64
	closed          bool
	nextRotateAfter time.Time
	now             func() time.Time
	rename          func(oldpath, newpath string) error
}

func newRotatingWriter(path string, maxBytes int64, maxBackups int) (*rotatingWriter, error) {
	w := &rotatingWriter{path: path, maxBytes: maxBytes, maxBackups: maxBackups, now: time.Now, rename: os.Rename}
	_ = w.recoverStaged()
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingWriter) nowTime() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

func (w *rotatingWriter) Write(value []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	if w.size > 0 && w.size+int64(len(value)) > w.maxBytes {
		now := w.nowTime()
		if w.nextRotateAfter.IsZero() || !now.Before(w.nextRotateAfter) {
			if err := w.rotate(); err != nil {
				if w.file == nil {
					return 0, err
				}
				// Rotation failed (for example, a transient Windows sharing
				// violation while diagnostics reads the file), but the active log
				// file was reopened. Continue appending instead of dropping logs.
			}
		}
	}
	n, err := w.file.Write(value)
	w.size += int64(n)
	return n, err
}

func (w *rotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *rotatingWriter) open() error {
	file, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return fmt.Errorf("stat log file: %w", err)
	}
	w.file = file
	w.size = info.Size()
	return nil
}

func (w *rotatingWriter) renameFile(oldPath, newPath string) error {
	if w.rename != nil {
		return w.rename(oldPath, newPath)
	}
	return os.Rename(oldPath, newPath)
}

func (w *rotatingWriter) recoverStaged() error {
	stagingPath := w.path + ".rotating"
	if _, err := os.Stat(stagingPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat leftover staged log: %w", err)
	}
	if w.maxBackups <= 0 {
		if err := os.Remove(stagingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove leftover staged log: %w", err)
		}
		return nil
	}
	return w.archiveStaged(stagingPath)
}

func (w *rotatingWriter) archiveStaged(stagingPath string) error {
	type renamePair struct {
		from string
		to   string
	}
	overflowPath := fmt.Sprintf("%s.%d", w.path, w.maxBackups+1)
	_ = os.Remove(overflowPath)
	shifted := make([]renamePair, 0, w.maxBackups)
	rollback := func() {
		for i := len(shifted) - 1; i >= 0; i-- {
			_ = w.renameFile(shifted[i].to, shifted[i].from)
		}
	}
	for index := w.maxBackups; index >= 1; index-- {
		oldPath := fmt.Sprintf("%s.%d", w.path, index)
		newPath := fmt.Sprintf("%s.%d", w.path, index+1)
		if _, err := os.Stat(oldPath); err == nil {
			if err := w.renameFile(oldPath, newPath); err != nil {
				rollback()
				return fmt.Errorf("rotate log backup: %w", err)
			}
			shifted = append(shifted, renamePair{from: oldPath, to: newPath})
		}
	}
	if err := w.renameFile(stagingPath, w.path+".1"); err != nil {
		rollback()
		return fmt.Errorf("promote staged log: %w", err)
	}
	_ = os.Remove(overflowPath)
	return nil
}

func (w *rotatingWriter) rotate() error {
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		if err != nil {
			w.nextRotateAfter = w.nowTime().Add(rotateRetryCooldown)
			_ = w.open()
			return fmt.Errorf("close log before rotation: %w", err)
		}
	}
	if w.maxBackups == 0 {
		_ = w.recoverStaged()
		file, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
		if err != nil {
			w.nextRotateAfter = w.nowTime().Add(rotateRetryCooldown)
			_ = w.open()
			return fmt.Errorf("truncate log on rotation: %w", err)
		}
		_ = file.Close()
		w.nextRotateAfter = time.Time{}
		return w.open()
	}

	if err := w.recoverStaged(); err != nil {
		w.nextRotateAfter = w.nowTime().Add(rotateRetryCooldown)
		_ = w.open()
		return fmt.Errorf("recover leftover staged log: %w", err)
	}

	stagingPath := w.path + ".rotating"
	staged := false
	if _, err := os.Stat(w.path); err == nil {
		if err := w.renameFile(w.path, stagingPath); err != nil {
			w.nextRotateAfter = w.nowTime().Add(rotateRetryCooldown)
			_ = w.open()
			return fmt.Errorf("stage active log for rotation: %w", err)
		}
		staged = true
	}
	if staged {
		if err := w.archiveStaged(stagingPath); err != nil {
			_ = w.renameFile(stagingPath, w.path)
			w.nextRotateAfter = w.nowTime().Add(rotateRetryCooldown)
			_ = w.open()
			return err
		}
		w.nextRotateAfter = time.Time{}
	}
	return w.open()
}
