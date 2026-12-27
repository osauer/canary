// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A memory profile is one private file Go's tools can read.
func TestTakeProfileWritesAPrivateFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profiles")
	at := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	res, err := TakeProfile(t.Context(), dir, rpc.ProfileHeap, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "heap-20260907T120000Z.pprof"); res.Path != want || res.Kind != rpc.ProfileHeap || !res.TakenAt.Equal(at) {
		t.Fatalf("result = %+v, want the file %s", res, want)
	}
	info, err := os.Stat(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() == 0 || info.Size() != res.Bytes {
		t.Fatalf("file mode %v size %d, result says %d bytes", info.Mode().Perm(), info.Size(), res.Bytes)
	}
	// A gzip stream: what `go tool pprof` reads.
	if raw, _ := os.ReadFile(res.Path); len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		t.Fatal("the file is not a pprof profile")
	}
}

// One processor profile at a time: a second request while one runs is
// refused, also in the same second, and the first one's file stays whole.
func TestASecondProcessorProfileIsRefused(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	done := make(chan error, 1)
	var first rpc.ProfileResult
	go func() {
		var err error
		first, err = TakeProfile(t.Context(), dir, rpc.ProfileCPU, time.Second, at)
		done <- err
	}()
	// Wait until the first has made its file and begun to sample.
	for range 2000 {
		if _, err := os.Stat(filepath.Join(dir, "cpu-20260907T120000Z.pprof")); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	_, err := TakeProfile(t.Context(), dir, rpc.ProfileCPU, time.Millisecond, at)
	if !errors.Is(err, ErrProfileRunning) {
		t.Fatalf("a second profile while one runs: %v, want it refused", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(first.Path)
	if err != nil || info.Size() == 0 || info.Size() != first.Bytes {
		t.Fatalf("the first profile's file after the refused second: %v, %v", info, err)
	}
}

// The directory keeps the eight newest profiles, so asking often does not
// fill the disk.
func TestOldProfilesAreDropped(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	for i := range 11 {
		if _, err := TakeProfile(t.Context(), dir, rpc.ProfileHeap, 0, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != profilesKept || entries[0].Name() != "heap-20260907T120300Z.pprof" {
		t.Fatalf("%d files, oldest %s; want the %d newest", len(entries), entries[0].Name(), profilesKept)
	}
}
