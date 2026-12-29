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
	used, _, err := testUses(root)
	if err != nil {
		t.Fatal(err)
	}
	uses(pkgs, used)
	got, err := analyse(root, pkgs, used)
	if err != nil {
		t.Fatal(err)
	}
	want := debt{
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

// gated copies the fixture, records what it owes and returns its root with a
// check that runs the whole gate on it.
func gated(t *testing.T) (put func(file, text string), check func() error) {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(filepath.Join("testdata", "fixture"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "internal/daemon/mute/mute_test.go")); err != nil {
		t.Fatal(err)
	}
	put = func(file, text string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(gatePath, "mute -> pkg/ibkr\n")
	put(listPath, "")
	if err := run(root, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	check = func() error { return run(root, false, false, false, false) }
	if err := check(); err != nil {
		t.Fatalf("the unchanged fixture is refused: %v", err)
	}
	return put, check
}

func TestImportsAreJudgedByRule(t *testing.T) {
	const good = "internal/daemon/good/"
	for _, c := range []struct{ name, file, text, want string }{
		{"a new sibling import passes", "internal/daemon/third/third.go", "// Package third is a new part.\npackage third\n\nimport _ \"" + rootPath + "/good\"\n", ""},
		{"a part imports the root", "internal/daemon/third/third.go", "// Package third is a new part.\npackage third\n\nimport _ \"" + rootPath + "\"\n", "third -> internal/daemon: a part never imports the root"},
		{"a part's test imports the root", good + "good_test.go", "package good_test\n\nimport _ \"" + rootPath + "\"\n", "good (tests) -> internal/daemon: a part never imports the root"},
		{"an unnamed part imports the broker client", good + "wire.go", "package good\n\nimport _ \"" + module + "/pkg/ibkr\"\n", "good -> pkg/ibkr: only the packages named"},
		{"a package below the client counts as the client", "pkg/ibkr/sim/sim.go", "// Package sim is part of the client.\npackage sim\n", ""},
		{"an unnamed command imports a part", "cmd/y/main.go", "package main\n\nimport _ \"" + rootPath + "/good\"\n\nfunc main() {}\n", "cmd/y -> good: only the packages named"},
		{"a boundary line the code no longer needs", gatePath, "good -> pkg/ibkr\nmute -> pkg/ibkr\n", "good -> pkg/ibkr: the code no longer has this import"},
	} {
		t.Run(c.name, func(t *testing.T) {
			put, check := gated(t)
			put("docs/internals/architecture.md", "The parts are `good`, `mute` and `third`.\n")
			put(c.file, c.text)
			if c.file == "pkg/ibkr/sim/sim.go" {
				put(good+"wire.go", "package good\n\nimport _ \""+module+"/pkg/ibkr/sim\"\n")
				c.want = "good -> pkg/ibkr/sim: only the packages named"
			}
			err := check()
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// The compiler refuses a circle of packages before this tool can load one, so
// the rule is shown on the imports themselves.
func TestACircleOfPartsIsFound(t *testing.T) {
	imports := map[string]bool{"a -> b": true, "b -> c": true, "a -> c": true}
	if p := importProblems(imports, nil); len(p) != 0 {
		t.Errorf("straight imports refused: %v", p)
	}
	imports["c -> a"] = true
	if p := importProblems(imports, nil); len(p) == 0 || !strings.Contains(p[0], "in a circle: ") || !strings.Contains(p[0], "c -> a") {
		t.Errorf("circle = %v", p)
	}
}

// An older branch can bring a retired section back; the check names it and
// -write drops it.
func TestARetiredSectionIsDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list.txt")
	text := ""
	for _, s := range retired {
		text += "[" + s + "]\na -> b 1\n"
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _, err := readList(path)
	if err != nil {
		t.Fatal(err)
	}
	if p := leftover(got); len(p) != len(retired) {
		t.Errorf("leftover = %v", p)
	}
	if err := writeList(path, got, nil); err != nil {
		t.Fatal(err)
	}
	if got, _, err = readList(path); err != nil || len(leftover(got)) != 0 {
		t.Errorf("after a write: %v, %v", got, err)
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
	want := debt{"fanout": {"a": 6}, "misplaced": {"x.go": 200}}
	accepted := exceptions{{"goroutine", "y.go", 2, "waited for in the same function"}}
	if err := writeList(path, want, accepted); err != nil {
		t.Fatal(err)
	}
	got, exempt, err := readList(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(got)), []string{"fanout", "misplaced"}) || !maps.Equal(got["misplaced"], want["misplaced"]) || !maps.Equal(got["fanout"], want["fanout"]) {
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
