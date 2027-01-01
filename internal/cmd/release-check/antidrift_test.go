// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateCommitMessage(t *testing.T) {
	good := []string{
		"daemon/setuprecord: isolate evaluation coverage store locks\n\nSeparate the coverage lock from Server so background flushes hold only\ntheir own store.\n\nCo-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>\n",
		"rpc: split oversized wire contract files into domain files\n",
		"Merge release/4.x: v4.6.4\n",
		`Revert "twssim: broken experiment"`,
	}
	for _, msg := range good {
		if err := validateCommitMessage(msg, true); err != nil {
			t.Errorf("expected valid commit message %q, got error: %v", msg, err)
		}
	}

	bad := []struct{ name, msg, want string }{
		{"empty", "\n\n", "empty"},
		{"local-merge", "Merge branch 'split6-reduce' into main\n", "local branch merge"},
		{"conflicts-comment", "daemon: guard unlocked reads in regimecore\n\n# Conflicts:\n#\tinternal/daemon/foo.go\n", "Conflicts:"},
		{"missing-area", "Previews end with their session and refused exercises release\n", "<area>:"},
		{"unknown-area", "foobar: change some internal things around\n", "not a recognised repository surface"},
		{"trailing-period", "daemon: guard unlocked reads in regimecore.\n", "period"},
		{"too-long-subject", "daemon: " + strings.Repeat("a", 66) + "\n", "limit 72"},
		{"vague-summary", "daemon: cleanup\n", "too vague"},
		{"missing-blank-line", "daemon: guard unlocked reads in regimecore\nbody starts on line 2\n", "line 2"},
		{"unwrapped-body", "daemon: guard unlocked reads in regimecore\n\n" + strings.Repeat("word ", 16) + "\n", "wrap prose at 72"},
		{"bad-coauthor", "daemon: guard unlocked reads in regimecore\n\nCo-Authored-By: InvalidFormat\n", "Co-Authored-By"},
	}
	for _, tc := range bad {
		err := validateCommitMessage(tc.msg, true)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestCheckChangelogAntiDrift(t *testing.T) {
	cleanUnreleased := canonicalChangelogPreamble + "\n\n## Unreleased\n\n### What's new\n\n- Cleaner errors under `--json` and `pkg/ibkr` paper guards.\n\n## v4.6.4 — 2026-12-26 07:10 CET\n\n### Fixed\n\n- Fixed freeze timeout.\n\n## v4.6.3 — 2026-12-25 07:19 CET\n\n### Security\n\n- Hardened local app routes.\n"
	if err := checkChangelogAntiDrift([]byte(cleanUnreleased), true); err != nil {
		t.Fatalf("expected clean Unreleased changelog to pass, got: %v", err)
	}

	for _, tc := range []struct{ name, text, want string }{
		{"v5 dated before v4", canonicalChangelogPreamble + "\n\n## v5.0.0 — 2026-12-24 13:30 CET\n\n### What's new\n\n- Version 5.\n\n## v4.6.4 — 2026-12-26 07:10 CET\n\n### Fixed\n\n- Safety fix.\n", "dated earlier"},
		{"v4 dates out of order", canonicalChangelogPreamble + "\n\n## v4.6.3 — 2026-12-24 07:19 CET\n\n### Fixed\n\n- A.\n\n## v4.6.2 — 2026-12-25 10:15 CET\n\n### Fixed\n\n- B.\n", "dated newer"},
		{"internal path in Unreleased", canonicalChangelogPreamble + "\n\n## Unreleased\n\n### Changed\n\n- Extracted internal/daemon/stateio under c.mu.RLock().\n", "leaks internal"},
		{"over the size ceiling", cleanUnreleased + strings.Repeat("x", maxChangelogPublicBytes), "bytes"},
	} {
		if err := checkChangelogAntiDrift([]byte(tc.text), true); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
		}
	}
}

func TestValidateREADME(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "README.md")

	for _, tc := range []struct{ install, want string }{
		{"brew install osauer/tap/canary", "<nil>"},
		{"curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh", "pipes an HTTP URL"},
	} {
		writeTestFile(t, p, "# Canary\n\n"+tc.install+"\n\n## Safety\n\nRead-only by default.\n")
		if err := validateREADME(p); !strings.Contains(fmt.Sprint(err), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.install, err, tc.want)
		}
	}
}

// A repository above every usual size passes and is told so; one file too many
// in the daemon root fails.
func TestRepoLayoutSizesInformAndTheRootCeilingFails(t *testing.T) {
	root := t.TempDir()
	write := func(name, text string) { writeTestFile(t, filepath.Join(root, filepath.FromSlash(name)), text) }
	sizes := func() string {
		t.Helper()
		got, err := checkRepoLayout(root)
		if err != nil {
			t.Fatalf("sizes failed the check: %v", err)
		}
		var b strings.Builder
		for _, s := range got {
			b.WriteString(s.String() + "\n")
		}
		return b.String()
	}
	initGitRepo(t, root)
	write("README.md", "# Canary\n\n## Safety\n")
	write("Makefile", "all:\n")
	write("scripts/a.sh", "")
	write("internal/daemon/server.go", "package daemon\n")
	gitRun(t, root, "add", "-A")
	if got := sizes(); strings.Contains(got, "ABOVE") || strings.Count(got, "\n") != 4 {
		t.Errorf("a small repository prints:\n%s", got)
	}

	write("README.md", "# Canary\n\n## Safety\n"+strings.Repeat("x\n", usualREADMELines))
	write("Makefile", strings.Repeat("#\n", usualMakefileLines+1))
	for i := range usualScripts {
		write(fmt.Sprintf("scripts/b%d.sh", i), "")
	}
	write("internal/daemon/server.go", "package daemon\n"+strings.Repeat("//\n", usualGoFileLines))
	for i := range maxDaemonRootProdFiles - 1 {
		write(fmt.Sprintf("internal/daemon/f%d.go", i), "package daemon\n")
	}
	gitRun(t, root, "add", "-A")
	if got := sizes(); strings.Count(got, "ABOVE") != 4 || !strings.Contains(got, "internal/daemon/server.go: 2051 (usual size: up to 2050) ABOVE") {
		t.Errorf("a large repository prints:\n%s", got)
	}

	write("internal/daemon/one_more.go", "package daemon\n")
	gitRun(t, root, "add", "-A")
	if _, err := checkRepoLayout(root); err == nil || !strings.Contains(err.Error(), "306 non-test .go files") {
		t.Errorf("one file too many in the daemon root: err = %v", err)
	}
}

// GitHub's temporary merge for a pull request passes; the same merge anywhere
// else, and a merge inside the pull request, do not.
func TestCommitGraphLeavesOutOnlyThePullRequestMerge(t *testing.T) {
	t.Chdir(t.TempDir())
	initGitRepo(t, ".")
	commit := func(subject string) string {
		t.Helper()
		gitRun(t, ".", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", subject)
		sha, err := execCmd("", "git", "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(sha)
	}
	base := commit("daemon: base of the history")
	check := func(ref, sha, want string) {
		t.Helper()
		t.Setenv("GITHUB_REF", ref)
		t.Setenv("GITHUB_SHA", sha)
		if _, err := cmdCommitGraph([]string{"--since", base}, io.Discard); !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("%s: err = %v, want %q", ref, err, want)
		}
	}
	gitRun(t, ".", "checkout", "-q", "-b", "topic")
	commit("daemon: change on the topic branch")
	gitRun(t, ".", "checkout", "-q", "-b", "trunk", base)
	commit("daemon: change on the main branch")
	gitRun(t, ".", "merge", "-q", "--no-ff", "--no-commit", "topic")
	merge := commit("Merge topic into main")
	check("refs/pull/1/merge", merge, "<nil>")
	check("refs/heads/main", merge, "non-linear merge commit")
	check("refs/pull/1/merge", commit("daemon: change after the merge"), "non-linear merge commit")
}

func TestFindPrunableWorktrees(t *testing.T) {
	sample := "worktree /Users/dev/canary\nHEAD abc\nbranch refs/heads/main\n\nworktree /tmp/gone\nHEAD def\nprunable gitdir file points to non-existent location\n"
	got := findPrunableWorktrees(sample)
	if len(got) != 1 || got[0] != "/tmp/gone" {
		t.Fatalf("got %v, want [/tmp/gone]", got)
	}
}
