// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// cmdWithReleaseWorktree creates a clean detached worktree at committed HEAD, executes
// `<cmd...>` with `__WORKTREE__` replaced by the worktree path, and removes the worktree on success.
func cmdWithReleaseWorktree(args []string, stdout, stderr io.Writer) (int, error) {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep != 2 || sep+1 >= len(args) {
		return 2, errors.New("usage: release-check with-release-worktree vX.Y.Z <worktree-root> -- <cmd>")
	}
	version, wtRoot := args[0], args[1]
	subArgs := args[sep+1:]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	shaOut, err := execCmd(root, "git", "rev-parse", "HEAD")
	if err != nil {
		return 1, err
	}
	sha := strings.TrimSpace(shaOut)
	wt := filepath.Join(wtRoot, "canary-release-"+version)
	if _, err := os.Lstat(wt); err == nil {
		return 1, fmt.Errorf("%s already exists (previous failed run?); inspect it, then remove with: git worktree remove --force %s", wt, wt)
	}
	fmt.Fprintf(stdout, "==> release worktree: %s (HEAD @ %s)\n", wt, sha)
	if _, err := execCmd(root, "git", "worktree", "add", "--detach", wt, sha); err != nil {
		return 1, err
	}
	expanded := make([]string, len(subArgs))
	for i, a := range subArgs {
		expanded[i] = strings.ReplaceAll(a, "__WORKTREE__", wt)
	}
	cmd := exec.Command(expanded[0], expanded[1:]...)
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(stderr, "release: pipeline failed; worktree kept for inspection: %s\n        when done: git worktree remove --force %s\n", wt, wt)
		return 1, err
	}
	if _, err := execCmd(root, "git", "worktree", "remove", "--force", wt); err != nil {
		return 1, err
	}
	return 0, nil
}

// cmdWithResumeWorktrees creates both the detached controller worktree (at HEAD) and the
// immutable tag source worktree (at refs/tags/vX.Y.Z), runs `<cmd...>` substituting
// `__CONTROLLER_WT__` and `__SOURCE_WT__`, and removes both worktrees on success.
func cmdWithResumeWorktrees(args []string, stdout, stderr io.Writer) (int, error) {
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep != 2 || sep+1 >= len(args) {
		return 2, errors.New("usage: release-check with-resume-worktrees vX.Y.Z <worktree-root> -- <cmd>")
	}
	version, wtRoot := args[0], args[1]
	subArgs := args[sep+1:]
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	relSHAOut, err := execCmd(root, "git", "rev-parse", "--verify", "--quiet", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, err
	}
	ctrlSHAOut, err := execCmd(root, "git", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return 1, err
	}
	relSHA := strings.TrimSpace(relSHAOut)
	ctrlSHA := strings.TrimSpace(ctrlSHAOut)

	ctrlWT := filepath.Join(wtRoot, "canary-resume-"+version+"-controller")
	srcWT := filepath.Join(wtRoot, "canary-resume-"+version+"-source")
	for _, wt := range []string{ctrlWT, srcWT} {
		if _, err := os.Lstat(wt); err == nil {
			return 1, fmt.Errorf("%s already exists (previous failed resume?); inspect it, then remove with: git worktree remove --force %s", wt, wt)
		}
	}
	fmt.Fprintf(stdout, "==> resume controller: %s (controller @ %s)\n", ctrlWT, ctrlSHA)
	if _, err := execCmd(root, "git", "worktree", "add", "--detach", ctrlWT, ctrlSHA); err != nil {
		return 1, err
	}
	fmt.Fprintf(stdout, "==> immutable release source: %s (tag %s @ %s)\n", srcWT, version, relSHA)
	if _, err := execCmd(root, "git", "worktree", "add", "--detach", srcWT, relSHA); err != nil {
		_, _ = execCmd(root, "git", "worktree", "remove", "--force", ctrlWT)
		return 1, err
	}

	expanded := make([]string, len(subArgs))
	for i, a := range subArgs {
		a = strings.ReplaceAll(a, "__CONTROLLER_WT__", ctrlWT)
		a = strings.ReplaceAll(a, "__SOURCE_WT__", srcWT)
		expanded[i] = a
	}
	cmd := exec.Command(expanded[0], expanded[1:]...)
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(stderr, "release-resume: resume failed; worktrees kept for inspection:\n        controller: %s\n        source:     %s\n        when done, remove each with: git worktree remove --force <path>\n", ctrlWT, srcWT)
		return 1, err
	}
	if _, err := execCmd(root, "git", "worktree", "remove", "--force", srcWT); err != nil {
		return 1, err
	}
	if _, err := execCmd(root, "git", "worktree", "remove", "--force", ctrlWT); err != nil {
		return 1, err
	}
	return 0, nil
}

// cmdVerifyResumeSource asserts that sourceDir is a clean non-symlink git worktree
// checked out at exact refs/tags/vX.Y.Z^{commit} and carrying matching plugin.json version.
func cmdVerifyResumeSource(args []string) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check verify-resume-source vX.Y.Z <source-dir>")
	}
	version, sourceDir := args[0], args[1]
	linfo, err := os.Lstat(sourceDir)
	if err != nil || !linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 {
		return 1, errors.New("RELEASE_SOURCE_DIR must be the immutable tag worktree")
	}
	realSource, err := filepath.EvalSymlinks(sourceDir)
	if err != nil {
		return 1, err
	}
	topOut, err := execCmd(realSource, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return 1, err
	}
	realTop, err := filepath.EvalSymlinks(strings.TrimSpace(topOut))
	if err != nil {
		return 1, err
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	relSHAOut, err := execCmd(root, "git", "rev-parse", "--verify", "refs/tags/"+version+"^{commit}")
	if err != nil {
		return 1, err
	}
	srcSHAOut, err := execCmd(realSource, "git", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return 1, err
	}
	dirtyOut, err := execCmd(realSource, "git", "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return 1, err
	}
	if realTop != realSource || strings.TrimSpace(srcSHAOut) != strings.TrimSpace(relSHAOut) || strings.TrimSpace(dirtyOut) != "" {
		return 1, errors.New("release source is not the clean exact tag worktree")
	}
	return cmdPluginVersion([]string{filepath.Join(sourceDir, "claude-plugin/.claude-plugin/plugin.json"), version})
}

// cmdEnsurePluginTag creates and/or pushes the Claude plugin tag `canary--vX.Y.Z` idempotently.
func cmdEnsurePluginTag(args []string, stdout io.Writer) (int, error) {
	push := false
	var pos []string
	for _, a := range args {
		if a == "--push" {
			push = true
		} else {
			pos = append(pos, a)
		}
	}
	if len(pos) < 2 || len(pos) > 3 {
		return 2, errors.New("usage: release-check ensure-plugin-tag [--push] vX.Y.Z <plugin-parent-dir> [message]")
	}
	version, parentDir := pos[0], pos[1]
	msg := version
	if len(pos) == 3 && strings.TrimSpace(pos[2]) != "" {
		msg = pos[2]
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	var refBuf strings.Builder
	if code, err := cmdTag([]string{"--plugin-ref", version}, &refBuf); err != nil {
		return code, err
	}
	pluginRef := strings.TrimSpace(refBuf.String())

	onOrigin := false
	if _, err := execCmd(root, "git", "ls-remote", "--exit-code", "origin", pluginRef); err == nil {
		onOrigin = true
	}
	if onOrigin {
		if push {
			fmt.Fprintf(stdout, "ensure-plugin-tag: %s already on origin; verifying\n", pluginRef)
		}
		return cmdTag([]string{"--plugin", version}, stdout)
	}
	if _, err := execCmd(root, "git", "show-ref", "--verify", "--quiet", pluginRef); err != nil {
		pluginDir := filepath.Join(parentDir, "claude-plugin")
		if _, err := execCmd(root, "claude", "plugin", "tag", pluginDir, "--message", msg); err != nil {
			return 1, err
		}
	}
	if code, err := cmdTag([]string{"--plugin-local", version}, stdout); err != nil {
		return code, err
	}
	if push {
		if _, err := execCmd(root, "git", "push", "--no-follow-tags", "origin", pluginRef); err != nil {
			return 1, err
		}
		return cmdTag([]string{"--plugin", version}, stdout)
	}
	return 0, nil
}
