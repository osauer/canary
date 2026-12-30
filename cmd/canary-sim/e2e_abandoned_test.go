// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The binaries of a killed run are removed by the next one; those a process
// still holds, and those of a run just starting, are kept.
func TestAbandonedE2EBinariesAreRemoved(t *testing.T) {
	temp, now := t.TempDir(), time.Now()
	dir := func(name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(temp, name)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "canary"), []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	lock := func(path string) *os.File {
		t.Helper()
		f, err := lockE2EBin(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}
	killed := dir(e2eBinPrefix+"killed", 0)
	_ = lock(killed).Close() // as the kernel does when the process ends
	unlocked := dir(e2eBinPrefix+"before-the-lock", 25*time.Hour)
	running := dir(e2eBinPrefix+"running", 48*time.Hour)
	lock(running)
	starting := dir(e2eBinPrefix+"starting", 0)
	other := dir("canary-e2e-stack", 48*time.Hour)

	removeAbandonedE2EBins(temp, now)

	for path, want := range map[string]bool{killed: false, unlocked: false, running: true, starting: true, other: true} {
		if _, err := os.Stat(filepath.Join(path, "canary")); (err == nil) != want {
			t.Errorf("%s: kept %v, want %v", filepath.Base(path), err == nil, want)
		}
	}
}
