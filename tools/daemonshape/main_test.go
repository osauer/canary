// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fixture breaks every rule once and keeps each of them somewhere too:
// work its starter or a WaitGroup field waits for is no breach.
func TestAnalyseFindsEachBreach(t *testing.T) {
	root := filepath.Join("testdata", "fixture")
	pkgs, err := load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	used, rootImports, err := testUses(root)
	if err != nil {
		t.Fatal(err)
	}
	uses(pkgs, used)
	got, err := analyse(root, pkgs, used, rootImports)
	if err != nil {
		t.Fatal(err)
	}
	want := debt{
		"edge":      {"mute -> good": 1, "mute -> pkg/ibkr": 1, "mute (tests) -> internal/daemon": 1},
		"doc":       {"mute has no package comment": 1},
		"fanout":    nil,
		"misplaced": {"long.go": 164},
		"total":     {"lines that need nothing of Server": 214, "methods of Server and functions that take it": 5},
		"lock":      {"pair.a -> pair.b": 1, "pair.a -> pair.c": 1},
		"global":    {"last in mute/mute.go": 1, "calls in mute/mute.go": 1},
		"clock":     {"mute/mute.go": 1},
		"goroutine": {"reach.go": 1, "mute/mute.go": 1},
		"write":     {"mute calls SubmitOrder in mute/mute.go": 1},
		"save":      {"cmd/x/main.go": 1, "internal/daemon/mute/mute.go": 1},
		"forward":   {"limit in server.go": 1, "twice in server.go": 1},
		"surface":   {"NewBox in good/good.go": 1, "Reveal in mute/mute.go": 1, "Reveal has a hidden type in mute/mute.go": 1, "Send in mute/mute.go": 1, "Count in mute/mute.go": 1, "UnusedExportedType in mute/mute.go": 1},
	}
	for _, s := range sections {
		if !maps.Equal(got[s], want[s]) {
			t.Errorf("%s = %v, want %v", s, got[s], want[s])
		}
	}
}

func TestTheListOnlyShrinks(t *testing.T) {
	now := debt{"global": {"a": 2, "b": 1}}
	if p := append(grown(now, now), stale(now, now)...); len(p) != 0 {
		t.Errorf("unchanged list refused: %v", p)
	}
	recorded := debt{"global": {"a": 1, "b": 2, "gone": 1}}
	if p := grown(now, recorded); len(p) != 1 || !strings.Contains(p[0], "a 2, allowed 1") {
		t.Errorf("grown = %v", p)
	}
	if p := stale(now, recorded); len(p) != 2 {
		t.Errorf("stale = %v", p)
	}
	if p := grown(debt{"total": {"lines": 9}}, debt{"total": {"lines": 1}}); len(p) != 0 {
		t.Errorf("a total refused a change: %v", p)
	}
}

// An accepted breach leaves the count and nothing else does. One that grew or
// is gone has to be looked at again.
func TestAcceptedCasesHoldTheirBound(t *testing.T) {
	x := exceptions{{"global", "a", 2, "set once"}}
	now := debt{"global": {"a": 2, "b": 1}}
	if err := x.apply(now); err != nil || len(now["global"]) != 1 {
		t.Errorf("err %v, left %v", err, now)
	}
	for _, n := range []int{0, 3} {
		if err := x.apply(debt{"global": {"a": n}}); err == nil {
			t.Errorf("accepted 2 and passed %d", n)
		}
	}
}

func TestALockCircleIsFound(t *testing.T) {
	straight := map[string]int{"a -> b": 1, "b -> c": 1, "a -> c": 1}
	if c := cyclesIn(straight); len(c) != 0 {
		t.Errorf("straight order refused: %v", c)
	}
	straight["c -> a"] = 1
	if c := cyclesIn(straight); len(c) == 0 || !strings.Contains(c[0], "c -> a") {
		t.Errorf("circle = %v", c)
	}
}

func TestListRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.txt")
	want := debt{"edge": {"a -> b": 1}, "misplaced": {"x.go": 200}}
	accepted := exceptions{{"goroutine", "y.go", 2, "waited for in the same function"}}
	if err := writeList(path, want, accepted); err != nil {
		t.Fatal(err)
	}
	got, exempt, err := readList(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(got)), []string{"edge", "misplaced"}) || !maps.Equal(got["misplaced"], want["misplaced"]) || !maps.Equal(got["edge"], want["edge"]) {
		t.Errorf("got %v", got)
	}
	if !slices.Equal(exempt, accepted) {
		t.Errorf("accepted = %v", exempt)
	}
	if err := os.WriteFile(path, []byte("[accepted]\ngoroutine: y.go 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readList(path); err == nil {
		t.Error("an accepted case without a reason passed")
	}
}
