// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Spine-rebase carries one mutation patch of the regression spine over to
// code that moved under it. A patch plants a historical defect; when the code
// around the defect's site is renamed, moved or shifted, the patch stops
// applying although the case is as good as before. Two recoveries cover that:
//
//   - merge: the patch is applied to the commit that last wrote it, where it
//     did apply, and git merges that planted defect into the current code,
//     following renamed files;
//   - locate: each hunk is looked up by its own text, with as little context
//     as it takes, and accepted only where that text stands exactly once in
//     the repository's production Go code. This follows code that moved into
//     another file while its old file stayed.
//
// A recovery changes where a defect is planted and never what is planted: the
// removed and added lines stay the same. When neither recovery holds, the site
// itself was rewritten and a person decides what becomes of the case.
//
// It writes the recovered patch to standard output, says how it was recovered
// on standard error, and changes no file and no object of the repository.
// scripts/test-regression-spine.sh is its only caller.
//
// Usage:
//
//	go run ./internal/cmd/spine-rebase -repo DIR -tree TREE -patch PATH
package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	repo := flag.String("repo", ".", "the repository's root")
	tree := flag.String("tree", "", "the tree the patch must apply to")
	patch := flag.String("patch", "", "the patch's path below the root")
	flag.Parse()
	recovered, how, err := rebase(*repo, *tree, *patch)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Fprint(os.Stderr, how)
	fmt.Print(recovered)
}

// rebase returns the patch as it applies to tree, and how it got there.
func rebase(repo, tree, path string) (string, string, error) {
	raw, err := os.ReadFile(filepath.Join(repo, path))
	if err != nil {
		return "", "", err
	}
	hunks := parseHunks(string(raw))
	if len(hunks) == 0 {
		return "", "", fmt.Errorf("%s holds no hunk", path)
	}
	scratch, err := os.MkdirTemp("", "spine-rebase-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(scratch)
	g, err := newGit(repo, scratch)
	if err != nil {
		return "", "", err
	}
	context := contextWidth(hunks)
	if merged, err := g.merge(tree, path, string(raw), context); err == nil {
		return merged, "merged from the commit that last wrote it", nil
	}
	located, err := g.locate(tree, hunks, context)
	if err != nil {
		return "", "", err
	}
	return located, "each hunk found by its own text", nil
}

// parseHunks returns the body lines of each hunk, prefixes included.
func parseHunks(patch string) [][]string {
	var hunks [][]string
	open := false
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			open = false
		case strings.HasPrefix(line, "@@ "):
			hunks = append(hunks, nil)
			open = true
		case open && line != "" && strings.Contains(" +-", line[:1]):
			hunks[len(hunks)-1] = append(hunks[len(hunks)-1], line)
		}
	}
	return hunks
}

// changedLines are the lines a patch removes and adds, in an order that does
// not depend on where they stand.
func changedLines(hunks [][]string) []string {
	var changed []string
	for _, hunk := range hunks {
		for _, line := range hunk {
			if line[0] != ' ' {
				changed = append(changed, line)
			}
		}
	}
	slices.Sort(changed)
	return changed
}

// git runs git on the repository with an index and an object store of its own.
type git struct {
	repo string
	env  []string
}

func newGit(repo, scratch string) (*git, error) {
	g := &git{repo: repo, env: os.Environ()}
	objects, err := g.run("", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	own := filepath.Join(scratch, "objects")
	if err := os.Mkdir(own, 0o700); err != nil {
		return nil, err
	}
	alternates := strings.TrimSpace(objects)
	if inherited := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); inherited != "" {
		alternates += string(os.PathListSeparator) + inherited
	}
	g.env = append(g.env,
		"GIT_INDEX_FILE="+filepath.Join(scratch, "index"),
		"GIT_OBJECT_DIRECTORY="+own,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+alternates,
		"GIT_AUTHOR_NAME=spine", "GIT_AUTHOR_EMAIL=spine@localhost",
		"GIT_COMMITTER_NAME=spine", "GIT_COMMITTER_EMAIL=spine@localhost",
	)
	return g, nil
}

func (g *git) run(stdin string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", g.repo}, args...)...)
	cmd.Env, cmd.Stdin = g.env, strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// merge plants the defect where the patch last applied and merges it into
// tree. It refuses a merge that plants less than the patch did: code that
// already carries the defect merges cleanly into nothing.
func (g *git) merge(tree, path, patch string, context int) (string, error) {
	base, err := g.run("", "log", "-1", "--format=%H", "HEAD", "--", path)
	if err != nil {
		return "", err
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("no commit wrote this patch")
	}
	if _, err := g.run("", "read-tree", base); err != nil {
		return "", err
	}
	if _, err := g.run(patch, "apply", "--cached"); err != nil {
		return "", err
	}
	defect, err := g.run("", "write-tree")
	if err != nil {
		return "", err
	}
	var sides []string
	for _, side := range []string{tree, strings.TrimSpace(defect)} {
		commit, err := g.run("", "commit-tree", "-m", "spine", "-p", base, side)
		if err != nil {
			return "", err
		}
		sides = append(sides, strings.TrimSpace(commit))
	}
	merged, err := g.run("", "merge-tree", "--write-tree", sides[0], sides[1])
	if err != nil {
		return "", err
	}
	// Both sides through one diff: it may write a hunk another way than the
	// patch does.
	planted, err := g.diff(base, sides[1], context)
	if err != nil {
		return "", err
	}
	carried, err := g.diff(tree, strings.TrimSpace(merged), context)
	if err != nil {
		return "", err
	}
	if !slices.Equal(changedLines(parseHunks(carried)), changedLines(parseHunks(planted))) {
		return "", errors.New("the code already carries part of the defect")
	}
	return carried, nil
}

// locate plants each hunk at the one place in tree's production Go code that
// holds its text.
func (g *git) locate(tree string, hunks [][]string, context int) (string, error) {
	files, err := g.productionGo(tree)
	if err != nil {
		return "", err
	}
	touched := map[string]bool{}
	for _, hunk := range hunks {
		file, before, after, err := find(files, hunk)
		if err != nil {
			return "", err
		}
		files[file] = strings.Replace(files[file], before, after, 1)
		touched[file] = true
	}
	if _, err := g.run("", "read-tree", tree); err != nil {
		return "", err
	}
	for file := range touched {
		blob, err := g.run(strings.TrimPrefix(files[file], "\n"), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		// Every production Go file is an ordinary one; the patch keeps no mode.
		if _, err := g.run("", "update-index", "--cacheinfo", "100644,"+strings.TrimSpace(blob)+","+file); err != nil {
			return "", err
		}
	}
	planted, err := g.run("", "write-tree")
	if err != nil {
		return "", err
	}
	return g.diff(tree, strings.TrimSpace(planted), context)
}

// find returns the file whose text holds the hunk's old lines exactly once in
// the whole repository, and those lines before and after the change. It drops
// context a line at a time from both ends until the text is found; text found
// more than once names no place, and less context would not change that.
func find(files map[string]string, hunk []string) (file, before, after string, err error) {
	first := slices.IndexFunc(hunk, func(line string) bool { return line[0] != ' ' })
	last := first
	for i, line := range hunk {
		if line[0] != ' ' {
			last = i
		}
	}
	if first < 0 {
		return "", "", "", errors.New("a hunk changes nothing")
	}
	for context := max(first, len(hunk)-1-last); context >= 0; context-- {
		var old, changed strings.Builder
		old.WriteByte('\n')
		changed.WriteByte('\n')
		for _, line := range hunk[max(0, first-context):min(len(hunk), last+1+context)] {
			if line[0] != '+' {
				old.WriteString(line[1:] + "\n")
			}
			if line[0] != '-' {
				changed.WriteString(line[1:] + "\n")
			}
		}
		if strings.TrimSpace(old.String()) == "" {
			break
		}
		count := 0
		for name, text := range files {
			if n := strings.Count(text, old.String()); n > 0 {
				file, count = name, count+n
			}
		}
		if count == 1 {
			return file, old.String(), changed.String(), nil
		}
		if count > 1 {
			return "", "", "", fmt.Errorf("the code it changes stands in %d places now: %s", count, strings.TrimSpace(hunk[first][1:]))
		}
	}
	return "", "", "", fmt.Errorf("the code it changes is gone or was rewritten: %s", strings.TrimSpace(hunk[first][1:]))
}

// productionGo reads tree's Go files without its tests, each behind a newline
// so that a file's first line can be found like any other.
func (g *git) productionGo(tree string) (map[string]string, error) {
	archive, err := g.run("", "archive", "--format=tar", tree)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for r := tar.NewReader(strings.NewReader(archive)); ; {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg || !strings.HasSuffix(header.Name, ".go") || strings.HasSuffix(header.Name, "_test.go") {
			continue
		}
		text, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		files[header.Name] = "\n" + string(text)
	}
}

// diff writes what changed between two trees as a patch.
func (g *git) diff(from, to string, context int) (string, error) {
	out, err := g.run("", "diff-tree", "-r", "-p", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/", fmt.Sprintf("--unified=%d", context), from, to)
	if err != nil {
		return "", err
	}
	var patch strings.Builder
	for line := range strings.Lines(out) {
		// Object names change with every edit of the file and git apply needs none.
		if !strings.HasPrefix(line, "index ") {
			patch.WriteString(line)
		}
	}
	return patch.String(), nil
}

// contextWidth is the context the patch was written with, three lines at most.
// Some patches carry less on purpose, to stay clear of unrelated code.
func contextWidth(hunks [][]string) int {
	width := 0
	for _, hunk := range hunks {
		lead := slices.IndexFunc(hunk, func(line string) bool { return line[0] != ' ' })
		width = max(width, lead)
	}
	return min(width, 3)
}
