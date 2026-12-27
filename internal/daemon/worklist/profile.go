// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// profilesKept is how many profile files stay in the directory; the oldest
// go when a new one is written.
const profilesKept = 8

// ErrProfileRunning says a processor profile is already being taken: the Go
// runtime samples for one at a time.
var ErrProfileRunning = errors.New("a processor profile is already being taken")

// TakeProfile writes one profile of this process into dir and names the
// file. A processor profile samples for length, or until ctx ends; a memory
// profile is taken at once, after a collection, so it shows what is held and
// not what is waiting to be freed. Profiling costs nothing until it is asked
// for.
func TakeProfile(ctx context.Context, dir, kind string, length time.Duration, now time.Time) (rpc.ProfileResult, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return rpc.ProfileResult{}, fmt.Errorf("create the profile directory: %w", err)
	}
	// A file is never shared: two requests in one second get two names, so
	// a refused request removes only the file it made itself.
	stem := filepath.Join(dir, kind+"-"+now.UTC().Format("20060102T150405Z"))
	path := stem + ".pprof"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	for n := 2; errors.Is(err, fs.ErrExist) && n < 100; n++ {
		path = fmt.Sprintf("%s-%d.pprof", stem, n)
		f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	if err != nil {
		return rpc.ProfileResult{}, fmt.Errorf("create the profile file: %w", err)
	}
	if kind == rpc.ProfileCPU {
		err = sampleProcessor(ctx, f, length)
	} else {
		runtime.GC()
		err = pprof.Lookup("heap").WriteTo(f, 0)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return rpc.ProfileResult{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return rpc.ProfileResult{}, err
	}
	dropOldProfiles(dir)
	return rpc.ProfileResult{Kind: kind, Path: path, Bytes: info.Size(), Seconds: int(length / time.Second), TakenAt: now.UTC()}, nil
}

func sampleProcessor(ctx context.Context, f *os.File, length time.Duration) error {
	if err := pprof.StartCPUProfile(f); err != nil {
		return ErrProfileRunning
	}
	defer pprof.StopCPUProfile()
	timer := time.NewTimer(length)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// dropOldProfiles keeps the newest profilesKept files; their names sort by
// time within a kind, so the files are ranked by the time in the name.
func dropOldProfiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if _, stamp, ok := strings.Cut(e.Name(), "-"); ok && !e.IsDir() && strings.HasSuffix(stamp, ".pprof") {
			names = append(names, e.Name())
		}
	}
	stampOf := func(name string) string { _, stamp, _ := strings.Cut(name, "-"); return stamp }
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(stampOf(a), stampOf(b)) })
	for i := 0; i < len(names)-profilesKept; i++ {
		_ = os.Remove(filepath.Join(dir, names[i]))
	}
}
