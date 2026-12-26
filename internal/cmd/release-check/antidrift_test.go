// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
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

	bad := []struct {
		name string
		msg  string
		want string
	}{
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

	invertedMajor := canonicalChangelogPreamble + "\n\n## v5.0.0 — 2026-12-24 13:30 CET\n\n### What's new\n\n- Version 5.\n\n## v4.6.4 — 2026-12-26 07:10 CET\n\n### Fixed\n\n- Safety fix.\n"
	if err := checkChangelogAntiDrift([]byte(invertedMajor), true); err == nil || !strings.Contains(err.Error(), "dated earlier") {
		t.Errorf("expected inverted v5.0.0/v4.6.4 timestamp to fail, got: %v", err)
	}

	invertedSameMajor := canonicalChangelogPreamble + "\n\n## v4.6.3 — 2026-12-24 07:19 CET\n\n### Fixed\n\n- A.\n\n## v4.6.2 — 2026-12-25 10:15 CET\n\n### Fixed\n\n- B.\n"
	if err := checkChangelogAntiDrift([]byte(invertedSameMajor), true); err == nil || !strings.Contains(err.Error(), "dated newer") {
		t.Errorf("expected non-monotonic v4 timestamps to fail, got: %v", err)
	}

	internalLeak := canonicalChangelogPreamble + "\n\n## Unreleased\n\n### Changed\n\n- Extracted internal/daemon/stateio under c.mu.RLock().\n"
	if err := checkChangelogAntiDrift([]byte(internalLeak), true); err == nil || !strings.Contains(err.Error(), "leaks internal") {
		t.Errorf("expected internal Go path leak to fail in Unreleased, got: %v", err)
	}

	oversized := cleanUnreleased + strings.Repeat("x", maxChangelogPublicBytes)
	if err := checkChangelogAntiDrift([]byte(oversized), true); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("expected oversized CHANGELOG.md to fail size cap, got: %v", err)
	}
}

func TestValidateREADME(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "README.md")

	if err := os.WriteFile(p, []byte("# Canary\n\nbrew install osauer/tap/canary\n\n## Safety\n\nRead-only by default.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateREADME(p); err != nil {
		t.Fatalf("clean README failed: %v", err)
	}

	if err := os.WriteFile(p, []byte("# Canary\n\ncurl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh\n\n## Safety\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateREADME(p); err == nil || !strings.Contains(err.Error(), "pipes an HTTP URL") {
		t.Errorf("expected pipe-to-sh to fail, got: %v", err)
	}
}

func TestFindPrunableWorktrees(t *testing.T) {
	sample := "worktree /Users/dev/canary\nHEAD abc\nbranch refs/heads/main\n\nworktree /tmp/gone\nHEAD def\nprunable gitdir file points to non-existent location\n"
	got := findPrunableWorktrees(sample)
	if len(got) != 1 || got[0] != "/tmp/gone" {
		t.Fatalf("got %v, want [/tmp/gone]", got)
	}
}
