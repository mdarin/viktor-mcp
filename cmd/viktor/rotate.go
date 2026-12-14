package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// rotatingWriter is an io.Writer that appends to a file and rotates it at
// maxBytes: the file is renamed to <path>.1 (the previous .1 is dropped)
// and a fresh file is started. Total disk usage is bounded at ~2*maxBytes.
// Safe for concurrent writers (service logs come from several goroutines).
type rotatingWriter struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// newRotatingWriter opens path for appending with size-based rotation.
func newRotatingWriter(path string, maxBytes int64) (*rotatingWriter, error) {
	if maxBytes <= 0 {
		return nil, errors.New("rotating log: max size must be positive")
	}
	w := &rotatingWriter{path: path, max: maxBytes}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *rotatingWriter) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G302: the rotating service log must not be group/world-readable
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.f = f
	w.size = st.Size()
	return nil
}

func (w *rotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.size+int64(len(p)) > w.max {
		if err := w.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingWriter) rotate() error {
	if err := w.f.Close(); err != nil {
		return err
	}
	_ = os.Remove(w.path + ".1")
	// Windows: AV/indexer may briefly hold the freshly closed file, failing
	// the rename with Access denied — retry briefly before giving up.
	var err error
	for i := 0; i < 20; i++ {
		if err = os.Rename(w.path, w.path+".1"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("rotating log: rotate %s: %w", w.path, err)
	}
	return w.open()
}

func (w *rotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}
