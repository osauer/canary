// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package logrotate provides the size-capped log file writer shared by the
// daemon and the app host. Both logs are diagnostic streams (trade audit lives
// in the order journal), so the policy is deliberately simple: when the file
// passes the cap it rolls aside to <path>.1, keeping exactly one previous
// generation and bounding on-disk use to ~2x the cap. Rotation happens at open
// and again at runtime whenever a write crosses the cap — a long-lived process
// must not sail past the cap until its next restart.
package logrotate

import (
	"os"
	"path/filepath"
	"sync"
)

// DefaultMaxBytes caps a log file at rotation time.
const DefaultMaxBytes = 64 << 20 // 64 MiB

// Writer is an io.WriteCloser appending to a 0600 log file, rotating it to
// path+".1" when its size passes maxBytes. Safe for concurrent use.
type Writer struct {
	mu       sync.Mutex
	f        *os.File
	path     string
	maxBytes int64
	size     int64
}

// Open creates (0700 dir, 0600 file) and opens path for appending, rotating
// first when the existing file already exceeds maxBytes. maxBytes <= 0 uses
// DefaultMaxBytes.
func Open(path string, maxBytes int64) (*Writer, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if err := prepare(path, maxBytes); err != nil {
		return nil, err
	}
	w := &Writer{path: path, maxBytes: maxBytes}
	if err := w.open(); err != nil {
		return nil, err
	}
	return w, nil
}

// OpenFile applies the same directory, permission and open-time rotation
// policy as Open but hands back the appending *os.File itself, for a stream
// that must be a real descriptor rather than an io.Writer: the daemon points
// file descriptor 2 at its crash log this way so the runtime's own fatal
// output (a SIGQUIT goroutine dump, an unrecovered panic) has a file of its
// own. There is no runtime rotation; such a file is written rarely.
func OpenFile(path string, maxBytes int64) (*os.File, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if err := prepare(path, maxBytes); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// prepare creates the 0700 directory and rolls an already oversized file
// aside before it is opened for appending.
func prepare(path string, maxBytes int64) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil && info.Size() >= maxBytes {
		// Best-effort: a rename failure leaves the oversized file in place
		// for the append open below rather than blocking process start.
		_ = os.Rename(path, path+".1")
	}
	return nil
}

func (w *Writer) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.f = f
	w.size = info.Size()
	return nil
}

// Write appends p, rotating first when the file has already reached the cap.
// A whole record therefore stays in one generation. Rotation failures degrade
// to appending past the cap instead of dropping log output.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	if w.size >= w.maxBytes {
		if err := os.Rename(w.path, w.path+".1"); err == nil {
			_ = w.f.Close()
			if err := w.open(); err != nil {
				w.f = nil
				return 0, err
			}
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// Close closes the underlying file. Later writes reopen it.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
