// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// commitHistoryBaselineSHA is the commit on main from which strict linear history,
// duplicate-subject rejection, and canonical commit-message linting are enforced.
const commitHistoryBaselineSHA = "a6032c0f81348e85438d936241d6c5abd195c316"

// Two ceilings fail the build: the files in the daemon root, because shrinking
// the root is the design, and the size of the public changelog.
const (
	maxDaemonRootProdFiles  = 305
	maxChangelogPublicBytes = 150 * 1024
)

// The usual sizes mark a figure that repo-layout prints and fail nothing: a
// larger file or one more script says nothing about whether the change is right.
// Generated protobuf definitions under pkg/futu/internal/pb/ are not counted.
const (
	usualREADMELines   = 190
	usualMakefileLines = 1430
	usualScripts       = 41
	usualGoFileLines   = 2050
)

// canonicalRootTrackedEntries is the exact allowlist of top-level files and directories
// permitted in `git ls-files`. Adding a new top-level entry requires an intentional architectural decision.
var canonicalRootTrackedEntries = []string{
	".agents/",
	".claude-plugin/",
	".claude/",
	".codex/",
	".github/",
	".gitignore",
	"AGENTS.md",
	"CHANGELOG.md",
	"Dockerfile",
	"LICENSE",
	"Makefile",
	"PRIVACY.md",
	"README.md",
	"REVIEW.md",
	"SECURITY.md",
	"claude-plugin/",
	"cmd/",
	"docs/",
	"examples/",
	"glama.json",
	"go.mod",
	"go.sum",
	"install.sh",
	"internal-docs/",
	"internal/",
	"packaging/",
	"pkg/",
	"scripts/",
	"server.json",
	"site/",
	"staticcheck.conf",
	"test/",
	"tools/",
}

var (
	trackedMediaExtRE   = regexp.MustCompile(`(?i)\.(mp4|mov|m4v|webm|mkv|avi|mp3|wav|m4a|ogg|flac)$`)
	readmePipeToShellRE = regexp.MustCompile(`https?://[^\n|]+\|[ \t]*(?:ba)?sh\b`)
	readmeSafetyHeadRE  = regexp.MustCompile(`(?m)^## Safety(?:[ \t]|$)`)

	releaseMergeSubjectRE = regexp.MustCompile(`^Merge release/[0-9]+\.x: v[0-9]+\.[0-9]+\.[0-9]+$`)
	pullRequestMergeRefRE = regexp.MustCompile(`^refs/pull/[0-9]+/merge$`)
	commitSubjectAreaRE   = regexp.MustCompile(`^([a-z][a-z0-9]*(?:/[a-z0-9_-]+)?): (.+)$`)
	coAuthoredByRE        = regexp.MustCompile(`^Co-Authored-By: [^<>]+ <[^<>@\s]+@[^<>@\s]+>$`)
	conflictMarkerLineRE  = regexp.MustCompile(`^#[ \t]*Conflicts:$`)
	vagueSubjectRE        = regexp.MustCompile(`(?i)^(wip|fix|fixes|update|updates|misc|cleanup|refactor)$`)

	changelogInternalPkgRE    = regexp.MustCompile(`\binternal/[a-z0-9/_-]+`)
	changelogInternalSymbolRE = regexp.MustCompile(`\b(?:daemon\.Server|Connector\.handle[A-Z][A-Za-z0-9]*)\b|\.(?:RLock|RUnlock|TryLock)\(`)
	changelogHeadingFullRE    = regexp.MustCompile(`^## (v([0-9]+)\.[0-9]+\.[0-9]+) — ([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}) `)
)

var validCommitAreas = map[string]bool{
	"agentconfig": true,
	"agentguard":  true,
	"app":         true,
	"breadth":     true,
	"broker":      true,
	"build":       true,
	"changelog":   true,
	"ci":          true,
	"cli":         true,
	"cmd":         true,
	"config":      true,
	"core":        true,
	"daemon":      true,
	"docs":        true,
	"edge":        true,
	"flexstmt":    true,
	"futu":        true,
	"ibkr":        true,
	"macrosource": true,
	"mandate":     true,
	"marketcal":   true,
	"mcp":         true,
	"packaging":   true,
	"regime":      true,
	"release":     true,
	"risk":        true,
	"rpc":         true,
	"scorecard":   true,
	"scripts":     true,
	"security":    true,
	"setups":      true,
	"site":        true,
	"strategy":    true,
	"stress":      true,
	"test":        true,
	"tools":       true,
	"twssim":      true,
	"update":      true,
}

func isValidCommitArea(area string) bool {
	if validCommitAreas[area] {
		return true
	}
	base, sub, ok := strings.Cut(area, "/")
	if !ok || sub == "" {
		return false
	}
	switch base {
	case "daemon", "tools", "cmd", "pkg", "internal", "docs", "packaging":
		return true
	default:
		return false
	}
}

// cmdRepoLayout enforces repository root inventory, directory untangling (site/ vs docs/, packaging/),
// the daemon root's file ceiling, README supply-chain rules, and tracked media bans, and prints the
// sizes a reader may want to watch.
func cmdRepoLayout(args []string, stdout io.Writer) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check repo-layout")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	sizes, err := checkRepoLayout(root)
	if err != nil {
		return 1, err
	}
	for _, s := range sizes {
		fmt.Fprintln(stdout, "repo-layout: "+s.String())
	}
	fmt.Fprintln(stdout, "repo-layout: OK")
	return 0, nil
}

// size is a figure repo-layout prints. It never fails the check.
type size struct {
	what     string
	n, usual int
}

func (s size) String() string {
	line := fmt.Sprintf("%s: %d (usual size: up to %d)", s.what, s.n, s.usual)
	if s.n > s.usual {
		line += " ABOVE"
	}
	return line
}

func checkRepoLayout(root string) ([]size, error) {
	lsOut, err := execCmd(root, "git", "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	var tracked []string
	for p := range strings.SplitSeq(lsOut, "\x00") {
		if p != "" {
			tracked = append(tracked, filepath.ToSlash(p))
		}
	}

	// 1. Tracked media ban & retired double-nested / legacy packaging directory checks.
	topSet := map[string]bool{}
	daemonRootProd := 0
	var goFiles []string
	var badMedia, retiredPaths []string

	for _, p := range tracked {
		if trackedMediaExtRE.MatchString(p) {
			badMedia = append(badMedia, p)
		}
		if strings.HasPrefix(p, "docs/docs/") || strings.HasPrefix(p, "npm/") || strings.HasPrefix(p, "cloudflare/") {
			retiredPaths = append(retiredPaths, p)
		}
		if idx := strings.IndexByte(p, '/'); idx >= 0 {
			topSet[p[:idx+1]] = true
		} else {
			topSet[p] = true
		}
		if strings.HasPrefix(p, "internal/daemon/") && !strings.Contains(strings.TrimPrefix(p, "internal/daemon/"), "/") &&
			strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			daemonRootProd++
		}
		if strings.HasSuffix(p, ".go") && !strings.HasPrefix(p, "pkg/futu/internal/pb/") {
			goFiles = append(goFiles, p)
		}
	}
	if len(badMedia) > 0 {
		return nil, fmt.Errorf("audio/video media files must not be committed to Git:\n  %s", strings.Join(badMedia, "\n  "))
	}
	if len(retiredPaths) > 0 {
		return nil, fmt.Errorf("retired layout paths tracked (use docs/, site/, packaging/):\n  %s", strings.Join(retiredPaths, "\n  "))
	}

	// 2. Top-level tracked inventory check.
	allowedTop := map[string]bool{}
	for _, a := range canonicalRootTrackedEntries {
		allowedTop[a] = true
	}
	var unexpectedTop []string
	for entry := range topSet {
		if !allowedTop[entry] {
			unexpectedTop = append(unexpectedTop, entry)
		}
	}
	slices.Sort(unexpectedTop)
	if len(unexpectedTop) > 0 {
		return nil, fmt.Errorf("unexpected top-level tracked entries (update canonicalRootTrackedEntries only for deliberate architecture changes): %v", unexpectedTop)
	}

	// 3. Daemon root production file ceiling.
	if daemonRootProd > maxDaemonRootProdFiles {
		return nil, fmt.Errorf("internal/daemon root has %d non-test .go files (ratchet ceiling %d); place new domain logic in internal/daemon/<part>", daemonRootProd, maxDaemonRootProdFiles)
	}

	// 4. Sizes, for information.
	makefileLines, err := countFileLines(filepath.Join(root, "Makefile"))
	if err != nil {
		return nil, err
	}
	scriptEntries, err := os.ReadDir(filepath.Join(root, "scripts"))
	if err != nil {
		return nil, err
	}
	readmeLines, err := countFileLines(filepath.Join(root, "README.md"))
	if err != nil {
		return nil, err
	}
	sizes := []size{
		{"Makefile lines", makefileLines, usualMakefileLines},
		{"scripts/ entries", len(scriptEntries), usualScripts},
		{"README.md lines", readmeLines, usualREADMELines},
	}

	// 5. README.md Safety section and no-pipe-to-shell rule.
	if err := validateREADME(filepath.Join(root, "README.md")); err != nil {
		return nil, err
	}

	// 6. The largest handwritten Go file, and every other above the usual size.
	var large []size
	for _, rel := range goFiles {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, statErr := os.Stat(full)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return nil, statErr
		}
		if !info.Mode().IsRegular() {
			continue
		}
		n, err := countFileLines(full)
		if err != nil {
			return nil, err
		}
		large = append(large, size{"Go file lines, " + rel, n, usualGoFileLines})
	}
	slices.SortStableFunc(large, func(a, b size) int { return b.n - a.n })
	for i, f := range large {
		if i == 0 || f.n > f.usual {
			sizes = append(sizes, f)
		}
	}
	return sizes, nil
}

func validateREADME(readmePath string) error {
	raw, err := os.ReadFile(readmePath)
	if err != nil {
		return err
	}
	text := string(raw)
	if !readmeSafetyHeadRE.MatchString(text) {
		return errors.New("README.md is missing required '## Safety' section")
	}
	if readmePipeToShellRE.MatchString(text) {
		return errors.New("README.md pipes an HTTP URL directly into sh/bash; lead with brew or download-and-inspect instructions")
	}
	return nil
}

func countFileLines(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	n := bytes.Count(raw, []byte("\n"))
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		n++
	}
	return n, nil
}

// cmdCommitMsg validates a single Git commit message file (used by scripts/commit-msg and tests).
func cmdCommitMsg(args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check commit-msg <msg-file>")
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		return 1, err
	}
	if err := validateCommitMessage(string(raw), true); err != nil {
		return 1, err
	}
	return 0, nil
}

// validateCommitMessage enforces Canary's commit subject, area prefix, body wrap,
// conflict-marker ban, and Co-Authored-By syntax. When stripComments is true (as in
// Git's COMMIT_EDITMSG hook), `#` comment lines are stripped AFTER checking for `# Conflicts:`.
func validateCommitMessage(raw string, stripComments bool) error {
	rawLines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var lines []string
	for _, line := range rawLines {
		if conflictMarkerLineRE.MatchString(strings.TrimSpace(line)) {
			return errors.New("commit message contains unstripped '# Conflicts:' block")
		}
		if stripComments && strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return errors.New("commit subject is empty")
	}

	subject := lines[0]
	if releaseMergeSubjectRE.MatchString(subject) {
		return nil
	}
	if strings.HasPrefix(subject, `Revert "`) && strings.HasSuffix(subject, `"`) {
		return nil
	}
	if strings.HasPrefix(subject, "Merge ") {
		return fmt.Errorf("local branch merge commit %q is forbidden; rebase onto main linearly (only 'Merge release/<N>.x: vN.Y.Z' is allowed)", subject)
	}
	if n := utf8.RuneCountInString(subject); n > 72 {
		return fmt.Errorf("commit subject is %d characters (limit 72): %q", n, subject)
	}
	m := commitSubjectAreaRE.FindStringSubmatch(subject)
	if m == nil {
		return fmt.Errorf("commit subject %q must match '<area>: <what is now true>' (e.g. 'daemon/setuprecord: isolate coverage store locks')", subject)
	}
	area, summary := m[1], strings.TrimSpace(m[2])
	if !isValidCommitArea(area) {
		return fmt.Errorf("commit subject area %q is not a recognised repository surface (use e.g. daemon, daemon/<part>, rpc, risk, cli, mcp, app, ibkr, twssim, futu, tools/<name>, docs, site, packaging, release, changelog)", area)
	}
	if strings.HasSuffix(summary, ".") {
		return fmt.Errorf("commit subject must not end with a period: %q", subject)
	}
	if utf8.RuneCountInString(summary) < 8 || vagueSubjectRE.MatchString(summary) {
		return fmt.Errorf("commit subject summary %q is too vague; name the concrete subpackage, command, or type changed", summary)
	}

	if len(lines) >= 2 && strings.TrimSpace(lines[1]) != "" {
		return errors.New("line 2 of commit message must be blank between subject and body")
	}

	for i := 2; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Co-Authored-By:") || strings.HasPrefix(strings.ToLower(trimmed), "co-authored-by:") {
			if !coAuthoredByRE.MatchString(trimmed) {
				return fmt.Errorf("malformed Co-Authored-By trailer on line %d (%q); expected 'Co-Authored-By: Name <email>'", i+1, trimmed)
			}
			continue
		}
		if isLineWrapExempt(line) {
			continue
		}
		if n := utf8.RuneCountInString(line); n > 72 {
			return fmt.Errorf("commit body line %d is %d characters (wrap prose at 72): %q", i+1, n, line)
		}
	}
	return nil
}

func isLineWrapExempt(line string) bool {
	if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
		return true
	}
	if strings.Contains(line, "://") {
		return true
	}
	for tok := range strings.FieldsSeq(line) {
		if strings.Contains(tok, "/") && utf8.RuneCountInString(tok) > 24 {
			return true
		}
	}
	return false
}

// cmdCommitGraph verifies linear commit topology, message conformance, and unique commit subjects
// for all commits added since commitHistoryBaselineSHA (or --since <rev>). On a pull request GitHub
// checks out a temporary merge of the branch into its base; that one commit never lands and is left
// out, while every commit on both sides of it is checked.
func cmdCommitGraph(args []string, stdout io.Writer) (int, error) {
	baseline := commitHistoryBaselineSHA
	for i := 0; i < len(args); i++ {
		if args[i] == "--since" && i+1 < len(args) {
			baseline = args[i+1]
			i++
		} else {
			return 2, errors.New("usage: release-check commit-graph [--since <sha>]")
		}
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	// If baseline is not present or not an ancestor of HEAD (e.g. older release/4.x branch or shallow CI clone),
	// skip cleanly rather than failing an unrelated branch.
	if _, err := execCmd(root, "git", "merge-base", "--is-ancestor", baseline, "HEAD"); err != nil {
		fmt.Fprintf(stdout, "commit-graph: baseline %s is not an ancestor of HEAD; skipped\n", baseline)
		return 0, nil
	}
	revsOut, err := execCmd(root, "git", "rev-list", "--reverse", baseline+"..HEAD")
	if err != nil {
		return 1, err
	}
	revs := nonEmptyLines(revsOut)
	if pullRequestMergeRefRE.MatchString(os.Getenv("GITHUB_REF")) {
		revs = slices.DeleteFunc(revs, func(sha string) bool { return sha == os.Getenv("GITHUB_SHA") })
	}
	seenSubjects := map[string]string{}
	for _, sha := range revs {
		parentsOut, err := execCmd(root, "git", "show", "-s", "--format=%P", sha)
		if err != nil {
			return 1, err
		}
		parents := strings.Fields(parentsOut)
		msgOut, err := execCmd(root, "git", "show", "-s", "--format=%B", sha)
		if err != nil {
			return 1, err
		}
		subject, _, _ := strings.Cut(msgOut, "\n")
		subject = strings.TrimSpace(subject)
		if len(parents) > 1 && !releaseMergeSubjectRE.MatchString(subject) {
			return 1, fmt.Errorf("commit %s (%q) is a non-linear merge commit; rebase commits linearly onto main", sha[:9], subject)
		}
		if err := validateCommitMessage(msgOut, false); err != nil {
			return 1, fmt.Errorf("commit %s: %w", sha[:9], err)
		}
		if prev, dup := seenSubjects[subject]; dup {
			return 1, fmt.Errorf("duplicate commit subject %q in %s and %s; squash or disambiguate", subject, prev[:9], sha[:9])
		}
		seenSubjects[subject] = sha
	}
	fmt.Fprintf(stdout, "commit-graph: OK (%d commit(s) verified since %s)\n", len(revs), baseline[:9])
	return 0, nil
}

// cmdWorktrees inspects git worktree metadata read-only without modifying other sessions' worktrees.
// With --strict, prunable dangling worktree entries fail closed.
func cmdWorktrees(args []string, stdout io.Writer) (int, error) {
	strict := false
	for _, a := range args {
		if a == "--strict" {
			strict = true
		} else {
			return 2, errors.New("usage: release-check worktrees [--strict]")
		}
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	out, err := execCmd(root, "git", "worktree", "list", "--porcelain")
	if err != nil {
		return 1, err
	}
	prunable := findPrunableWorktrees(out)
	if len(prunable) > 0 {
		if strict {
			return 1, fmt.Errorf("dangling prunable git worktree metadata found (run 'git worktree prune'): %s", strings.Join(prunable, ", "))
		}
		fmt.Fprintf(stdout, "worktrees: notice: %d prunable worktree record(s) (clean with 'git worktree prune'): %s\n", len(prunable), strings.Join(prunable, ", "))
		return 0, nil
	}
	fmt.Fprintln(stdout, "worktrees: OK")
	return 0, nil
}

func findPrunableWorktrees(porcelain string) []string {
	var prunable []string
	var cur string
	for line := range strings.SplitSeq(porcelain, "\n") {
		if wt, ok := strings.CutPrefix(line, "worktree "); ok {
			cur = strings.TrimSpace(wt)
		} else if strings.HasPrefix(line, "prunable ") && cur != "" {
			prunable = append(prunable, cur)
		}
	}
	return prunable
}

// checkChangelogAntiDrift enforces active CHANGELOG size ceiling, monotonic dates per major line,
// no date inversion on the topmost release, and operator-first voice (no internal Go package/lock symbols)
// on Unreleased and v5+ entries.
func checkChangelogAntiDrift(raw []byte, checkSizeCap bool) error {
	if checkSizeCap && len(raw) > maxChangelogPublicBytes {
		return fmt.Errorf("CHANGELOG.md is %d bytes (ceiling %d bytes); archive older major lines under docs/reference/changelog-archive.md", len(raw), maxChangelogPublicBytes)
	}
	lines := strings.Split(string(raw), "\n")

	type verStamp struct {
		ver   string
		major int
		ts    string
		line  int
	}
	var stamps []verStamp
	inModernVoice := false

	for i, line := range lines {
		if line == "## Unreleased" {
			if len(stamps) > 0 {
				return fmt.Errorf("CHANGELOG.md:%d '## Unreleased' must appear above all versioned entries", i+1)
			}
			inModernVoice = true
			continue
		}
		if strings.HasPrefix(line, "## v") {
			m := changelogHeadingFullRE.FindStringSubmatch(line)
			if m != nil {
				maj := 0
				fmt.Sscanf(m[2], "%d", &maj)
				stamps = append(stamps, verStamp{ver: m[1], major: maj, ts: m[3], line: i + 1})
				inModernVoice = maj >= 5
			} else {
				inModernVoice = false
			}
			continue
		}
		if strings.HasPrefix(line, "---") {
			inModernVoice = false
			continue
		}
		if inModernVoice {
			if changelogInternalPkgRE.MatchString(line) {
				return fmt.Errorf("CHANGELOG.md:%d leaks internal Go package path in public v5+ notes: %s", i+1, strings.TrimSpace(line))
			}
			if changelogInternalSymbolRE.MatchString(line) {
				return fmt.Errorf("CHANGELOG.md:%d leaks internal Go struct/lock symbol in public v5+ notes: %s", i+1, strings.TrimSpace(line))
			}
		}
	}

	// Topmost stamped release may never be dated earlier than the release directly beneath it
	// (prevents stamping v5.0.0 with a draft date older than a subsequent v4.6.x security/safety release).
	if len(stamps) >= 2 && stamps[0].major > stamps[1].major && stamps[0].ts < stamps[1].ts {
		return fmt.Errorf("CHANGELOG.md:%d topmost release %s (%s) is dated earlier than %s (%s) beneath it",
			stamps[0].line, stamps[0].ver, stamps[0].ts, stamps[1].ver, stamps[1].ts)
	}

	// Within each major release line, timestamps must be monotonically non-increasing top-to-bottom.
	lastByMajor := map[int]verStamp{}
	for _, s := range stamps {
		if prev, ok := lastByMajor[s.major]; ok && s.ts > prev.ts {
			return fmt.Errorf("CHANGELOG.md:%d %s (%s) is dated newer than %s (%s) above it in major line v%d",
				s.line, s.ver, s.ts, prev.ver, prev.ts, s.major)
		}
		lastByMajor[s.major] = s
	}
	return nil
}
