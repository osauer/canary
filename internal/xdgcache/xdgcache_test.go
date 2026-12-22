// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package xdgcache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteJSONAtomicAndLock(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "cache.json")
	payload := struct {
		Version int    `json:"version"`
		Symbol  string `json:"symbol"`
	}{Version: 1, Symbol: "SYNTH"}
	if err := WriteJSONAtomic(target, payload); err != nil {
		t.Fatalf("WriteJSONAtomic: %v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	const want = "{\n  \"version\": 1,\n  \"symbol\": \"SYNTH\"\n}\n"
	if string(raw) != want {
		t.Fatalf("got %q, want %q", string(raw), want)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 1 {
		t.Fatalf("cache dir entries = %v, err = %v; want only cache.json", entries, err)
	}

	lockPath := filepath.Join(dir, "test.lock")
	lock, err := OpenLock(lockPath)
	if err != nil {
		t.Fatalf("OpenLock: %v", err)
	}
	if _, err := OpenLock(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("second OpenLock err = %v, want ErrLocked", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("idempotent Release: %v", err)
	}
}
