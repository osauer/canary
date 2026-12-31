// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeRecipe is the text of one Makefile target's recipe.
func makeRecipe(t *testing.T, target string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "\n"+target+":")
	if !ok {
		t.Fatalf("the Makefile has no target %s", target)
	}
	var recipe []string
	for line := range strings.SplitSeq(rest[strings.Index(rest, "\n")+1:], "\n") {
		if !strings.HasPrefix(line, "\t") {
			break
		}
		if !strings.HasPrefix(line, "\t@#") {
			recipe = append(recipe, line)
		}
	}
	return strings.Join(recipe, "\n") + "\n"
}

// A release starts only for a commit that is on its release branch and that
// hosted CI has passed, and it lands no commit of its own: the first push of
// a commit is the candidate's, behind the privacy gate.
func TestReleaseStartsFromAGreenPublishedCandidate(t *testing.T) {
	inOrder := func(target string, steps ...string) {
		t.Helper()
		recipe, at := makeRecipe(t, target), 0
		for _, step := range steps {
			i := strings.Index(recipe[at:], step)
			if i < 0 {
				t.Fatalf("%s: %q is missing or out of order", target, step)
			}
			at += i + len(step)
		}
	}
	inOrder("release", "release-main-candidate-check", "$(MAKE) release-ci-wait", "with-release-worktree")
	inOrder("_release-candidate-run", "$(MAKE) account-data-check", "$(MAKE) _release-checks", "candidate-receipt write", "$(MAKE) release-cadence-check", "git push ", "$(MAKE) release-ci-wait")
	inOrder("_release-run", "$(MAKE) account-data-check", "candidate-receipt verify", "store-compat-needed", "store-compat-check", "git tag -a", "git push --no-follow-tags --atomic")
	// _release-checks runs once on the candidate SHA and records an immutable
	// SHA+tree receipt; _release-run verifies that receipt instead of replaying
	// identical local checks, and gates store-compat/work-compare to daemon or
	// persistence changes since the previous release tag.
	inOrder("_release-checks", "with-gate-lock.sh release $(MAKE) _release-local-gates")
	inOrder("_release-local-gates", "$(MAKE) test-sim", "store-compat-needed", "$(MAKE) work-compare WORK_COMPARE_PREVIOUS=")
	if n := strings.Count(makeRecipe(t, "_release-run"), "git push "); n != 1 {
		t.Fatalf("_release-run pushes %d times; only the tag push belongs there", n)
	}
}

// On main nothing differs from local main, so the simulator tier's scope
// there is what the last release lacks. A branch just cut from main, and main
// at the release itself, have nothing to prove.
func TestSimulatorScopeOnMainIsWhatTheLastReleaseLacks(t *testing.T) {
	repo := t.TempDir()
	script, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "test-sim-scope.sh"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(name string) {
		t.Helper()
		write(name, "package x\n", 0o644)
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", name)
	}
	scope := func() string {
		out, err := exec.Command(filepath.Join(repo, "scripts", "test-sim-scope.sh"), "changed").Output()
		if (err != nil) != (len(out) == 0) {
			t.Fatalf("exit %v with output %q", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	initGitRepo(t, repo)
	gitRun(t, repo, "checkout", "-q", "-b", "main")
	write("scripts/test-sim-scope.sh", string(script), 0o755)
	commit("internal/daemon/a.go")
	if got := scope(); got != "" {
		t.Fatalf("main without any release tag: %q, want nothing", got)
	}
	gitRun(t, repo, "tag", "v1.0.0")
	if got := scope(); got != "" {
		t.Fatalf("main at the release: %q, want nothing", got)
	}
	commit("internal/daemon/b.go")
	commit("internal/daemon/c.go")
	const unreleased = "internal/daemon/b.go\ninternal/daemon/c.go"
	if got := scope(); got != unreleased {
		t.Fatalf("main past the release: %q, want %q", got, unreleased)
	}
	gitRun(t, repo, "checkout", "-q", "--detach", "main")
	if got := scope(); got != unreleased {
		t.Fatalf("a detached checkout of main: %q, want %q", got, unreleased)
	}
	gitRun(t, repo, "checkout", "-q", "-b", "topic", "main")
	if got := scope(); got != "" {
		t.Fatalf("a branch just cut from main: %q, want nothing", got)
	}
	commit("internal/daemon/d.go")
	if got := scope(); got != "internal/daemon/d.go" {
		t.Fatalf("a branch: %q, want its own change only", got)
	}
}
