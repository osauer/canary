// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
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

const authorityWatermarkVersion = 1

type authorityWatermarkFile struct {
	Version int                     `json:"version"`
	Head    corestore.AuthorityHead `json:"head"`
}

// LoadAuthorityWatermark reads and validates the persisted authority watermark file.
func LoadAuthorityWatermark(path string) (*corestore.AuthorityHead, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("authority watermark path is empty")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect authority watermark: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authority watermark must be a regular private file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read authority watermark: %w", err)
	}
	var file authorityWatermarkFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("decode authority watermark: %w", err)
	}
	if file.Version != authorityWatermarkVersion || strings.TrimSpace(file.Head.AuthorityEpoch) == "" || file.Head.HeadGeneration < 0 || file.Head.LastEventSeq < 0 || file.Head.SignerGeneration < 1 {
		return nil, fmt.Errorf("authority watermark is invalid")
	}
	return &file.Head, nil
}

// WriteAuthorityWatermark durably persists the authority head watermark file.
func WriteAuthorityWatermark(path string, head corestore.AuthorityHead) error {
	if strings.TrimSpace(head.AuthorityEpoch) == "" || head.HeadGeneration < 0 || head.LastEventSeq < 0 || head.SignerGeneration < 1 {
		return fmt.Errorf("refuse invalid authority watermark")
	}
	raw, err := json.Marshal(authorityWatermarkFile{Version: authorityWatermarkVersion, Head: head})
	if err != nil {
		return fmt.Errorf("encode authority watermark: %w", err)
	}
	encoded := append(raw, '\n')
	unchanged := false
	if info, statErr := os.Lstat(path); statErr == nil &&
		info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() &&
		info.Mode().Perm()&0o077 == 0 {
		if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(existing, encoded) {
			unchanged = true
		}
	}
	fastSync := corestore.TestFastSyncEnabled()
	if !unchanged {
		var err error
		if fastSync {
			err = WritePrivateStateAtomic(path, encoded)
		} else {
			err = WriteSyncedPrivateStateAtomic(path, encoded)
		}
		if err != nil {
			return fmt.Errorf("write authority watermark: %w", err)
		}
	} else if !fastSync {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("open authority watermark for sync: %w", err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("sync authority watermark: %w", err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close authority watermark: %w", err)
		}
	}
	if fastSync {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open authority watermark directory: %w", err)
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return fmt.Errorf("sync authority watermark directory: %w", err)
	}
	if err := dir.Close(); err != nil {
		return fmt.Errorf("close authority watermark directory: %w", err)
	}
	return nil
}
