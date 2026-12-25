// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fixture breaks every rule once and keeps each of them somewhere too: a
// constructor and a method may touch what a lock guards, and calling an owner
// is no breach.
func TestAnalyseFindsEachBreach(t *testing.T) {
	got, err := analyse(filepath.Join("testdata", "fixture"), "")
	if err != nil {
		t.Fatal(err)
	}
	want := debt{
		"edge":      {"mute -> good": 1, "mute -> pkg/ibkr": 1},
		"doc":       {"mute has no package comment": 1},
		"misplaced": {"long.go": 164},
		"state":     {"cacheRuntime in reach.go": 1},
		"global":    {"last in mute/mute.go": 1},
		"goroutine": {"reach.go": 1},
		"write":     {"mute calls SubmitOrder in mute/mute.go": 1},
		"forward":   {"limit in server.go": 1, "twice in server.go": 1},
	}
	for _, s := range sections {
		if !maps.Equal(got[s], want[s]) {
			t.Errorf("%s = %v, want %v", s, got[s], want[s])
		}
	}
}

func TestTheListOnlyShrinks(t *testing.T) {
	now := debt{"state": {"a": 2, "b": 1}}
	if p := append(grown(now, now), stale(now, now)...); len(p) != 0 {
		t.Errorf("unchanged list refused: %v", p)
	}
	recorded := debt{"state": {"a": 1, "b": 2, "gone": 1}}
	if p := grown(now, recorded); len(p) != 1 || !strings.Contains(p[0], "a 2, allowed 1") {
		t.Errorf("grown = %v", p)
	}
	if p := stale(now, recorded); len(p) != 2 {
		t.Errorf("stale = %v", p)
	}
}

func TestListRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.txt")
	want := debt{"edge": {"a -> b": 1}, "misplaced": {"x.go": 200}}
	if err := writeList(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := readList(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(got)), []string{"edge", "misplaced"}) || !maps.Equal(got["misplaced"], want["misplaced"]) || !maps.Equal(got["edge"], want["edge"]) {
		t.Errorf("got %v", got)
	}
}
