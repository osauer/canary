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
	got, order, err := analyse(root, pkgs, used)
	if err != nil {
		t.Fatal(err)
	}
	want := debt{
		"doc":       {"mute has no package comment": 1},
		"fanout":    nil,
		"misplaced": {"long.go": 164},
		"total":     {"lines that need nothing of Server": 214, "methods of Server and functions that take it": 5},
		"global":    {"last in mute/mute.go": 1, "calls in mute/mute.go": 1},
		"clock":     {"mute/mute.go": 1},
		"goroutine": {"reach.go": 1, "mute/mute.go": 1},
		"write":     {"mute calls SubmitOrder in mute/mute.go": 1},
		"save":      {"cmd/x/main.go": 1, "internal/daemon/mute/mute.go": 1},
		"forward":   {"limit in server.go": 1, "twice in server.go": 1},
		"surface":   {"NewBox in good/good.go": 1, "Reveal in mute/mute.go": 1, "Reveal has a hidden type in mute/mute.go": 1, "Send in mute/mute.go": 1, "Count in mute/mute.go": 1, "UnusedExportedType in mute/mute.go": 1},
	}
	for _, s := range append(slices.Clone(sections), reported) {
		if !maps.Equal(got[s], want[s]) {
			t.Errorf("%s = %v, want %v", s, got[s], want[s])
		}
	}
	if taken := slices.Sorted(maps.Keys(order)); !slices.Equal(taken, []string{"pair.a -> pair.b", "pair.a -> pair.c"}) {
		t.Errorf("lock order = %v", order)
	}
}

// gated copies the fixture, records what it owes and returns its root with a
// check that runs the whole gate on it, with what the last run printed. The
// accepted lines stand in its list.
func gated(t *testing.T, accepted ...string) (put func(file, text string), check func() error, printed *strings.Builder) {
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
	put(listPath, "[accepted]\n"+strings.Join(accepted, "\n")+"\n")
	printed = &strings.Builder{}
	if err := run(printed, root, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	check = func() error {
		printed.Reset()
		return run(printed, root, false, false, false, false)
	}
	if err := check(); err != nil {
		t.Fatalf("the unchanged fixture is refused: %v", err)
	}
	return put, check, printed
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
			put, check, _ := gated(t)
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

// A long file of the root is an order's file when it names what the steps of an
// order are asked with or answer, through the types those are made of. The
// contract alone does not make it one, nor does a file beside it.
func TestAnOrdersFileMayBeLong(t *testing.T) {
	put, check, _ := gated(t)
	const file = "internal/daemon/terms.go"
	body := "\nfunc terms() []int {\n\treturn []int{\n" + strings.Repeat("\t\t1,\n", maxFree) + "\t}\n}\n"
	head := "package daemon\n\nimport \"" + module + "/internal/rpc\"\n"
	put(file, head+"\nfunc refuses(d rpc.OrderDraft) bool { return d.Quantity <= 0 }\n"+body)
	if err := check(); err != nil {
		t.Errorf("a file that refuses an order's draft is misplaced: %v", err)
	}
	put(file, head+"\nfunc named(c rpc.ContractParams) string { return c.Symbol }\n"+body)
	if err := check(); err == nil || !strings.Contains(err.Error(), "misplaced: terms.go") {
		t.Errorf("a file that names only a contract passed: %v", err)
	}
}

// A new pair of locks passes as long as the order stays straight; the same two
// taken the other way round fail, through a call as well.
func TestALockCircleFails(t *testing.T) {
	const file = "internal/daemon/more.go"
	put, check, _ := gated(t)
	put(file, "package daemon\n\nfunc (p *pair) more() {\n\tp.b.Lock()\n\tdefer p.b.Unlock()\n\tp.c.Lock()\n\tdefer p.c.Unlock()\n}\n")
	if err := check(); err != nil {
		t.Errorf("a new pair in a straight order is refused: %v", err)
	}
	put(file, "package daemon\n\nfunc (p *pair) takeA() {\n\tp.a.Lock()\n\tdefer p.a.Unlock()\n}\n\nfunc (p *pair) more() {\n\tp.b.Lock()\n\tdefer p.b.Unlock()\n\tp.takeA()\n}\n")
	err := check()
	if err == nil || !strings.Contains(err.Error(), "locks are taken in a circle") || !strings.Contains(err.Error(), "pair.b -> pair.a (more.go)") {
		t.Errorf("a circle passed: %v", err)
	}
}

// Background work nobody waits for is printed for a reader and passes: in a new
// file, beside an accepted case, and where an accepted case is gone.
func TestUnownedWorkIsReportedAndPasses(t *testing.T) {
	put, check, printed := gated(t, "goroutine: reach.go 1 # ends by itself", "goroutine: twice.go 1 # ends by itself", "goroutine: gone.go 1 # ends by itself")
	put("internal/daemon/twice.go", "package daemon\n\nfunc (s *Server) twoStarts() {\n\tgo func() {}()\n\tgo func() {}()\n}\n")
	put("internal/daemon/fresh.go", "package daemon\n\nfunc (s *Server) start() { go func() {}() }\n")
	if err := check(); err != nil {
		t.Fatalf("a new background start is refused: %v", err)
	}
	for _, want := range []string{
		"for a reader, not a failure", "(2 accepted, not shown)",
		"goroutine: fresh.go 1, accepted 0\n", "goroutine: twice.go 2, accepted 1\n", "goroutine: gone.go is down to 0, accepted 1",
	} {
		if !strings.Contains(printed.String(), want) {
			t.Errorf("no %q in:\n%s", want, printed)
		}
	}
	if strings.Contains(printed.String(), "goroutine: reach.go") {
		t.Errorf("an accepted case is shown:\n%s", printed)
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
