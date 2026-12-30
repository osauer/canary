// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// HashRegularFile opens path, verifies it is still the expected regular file,
// and returns its lowercase hex SHA-256 digest and byte length.
func HashRegularFile(path string, expected fs.FileInfo) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || (expected != nil && !os.SameFile(expected, opened)) {
		_ = f.Close()
		if err == nil {
			err = fmt.Errorf("file identity changed while opening")
		}
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", 0, err
	}
	if n != opened.Size() {
		return "", 0, fmt.Errorf("file changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// SyncPrivateFile enforces mode 0600 and fsyncs path.
func SyncPrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// SyncPrivateDirectory fsyncs the directory at path.
func SyncPrivateDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return err
	}
	return dir.Close()
}
