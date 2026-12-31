// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Release-check consolidates Canary's release-line, tag, origin, source,
// changelog, site-stamp, payload-inventory, and GitHub-release checks into one
// Go command with unit tests.
package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: release-check <line|latest|major|origin|source|tag|site-sync|payload-inventory|changelog-public|changelog-entry|cadence|github-state|prune-drafts|go-deps|go-imports|tag-file|render-notes|auth-preflight|with-tag|upload-assets|hydrate-assets|github-release|retry-transport|registry-server|registry-verify-first|registry-publish|homebrew-tap|public-self-update|plugin-version|registry-version|hook-version|npm-version|stamp|ci-gate-scope|docs-sync|trading-scope|pages-coverage|main-candidate|build-registry-server|publish-github-release|preflight-release|preflight-resume|repo-layout|commit-msg|commit-graph|worktrees> [args...]")
		return 2
	}
	sub, rest := args[0], args[1:]
	var err error
	var code int
	switch sub {
	case "line":
		code, err = cmdLine(rest, stdout)
	case "latest":
		code, err = cmdLatest(rest, stdout)
	case "major":
		code, err = cmdMajor(rest)
	case "origin":
		code, err = cmdOrigin(rest, stdout)
	case "source":
		code, err = cmdSource(rest, stdout)
	case "tag":
		code, err = cmdTag(rest, stdout)
	case "site-sync":
		code, err = cmdSiteSync(rest, stdout)
	case "payload-inventory":
		code, err = cmdPayloadInventory(rest, stdout)
	case "changelog-public":
		code, err = cmdChangelogPublic(rest, stdout)
	case "changelog-entry":
		code, err = cmdChangelogEntry(rest, stdout)
	case "cadence":
		code, err = cmdCadence(rest, stdout)
	case "github-state":
		code, err = cmdGitHubState(rest, stdout)
	case "prune-drafts":
		code, err = cmdPruneDrafts(rest, stdout)
	case "go-deps":
		code, err = cmdGoDeps(rest, stdout)
	case "go-imports":
		code, err = cmdGoImports(rest, stdout)
	case "tag-file":
		code, err = cmdTagFile(rest, stdout)
	case "render-notes":
		code, err = cmdRenderNotes(rest)
	case "auth-preflight":
		code, err = cmdAuthPreflight(rest, stdout)
	case "with-tag":
		code, err = cmdWithTag(rest, stdout)
	case "upload-assets":
		code, err = cmdUploadAssets(rest, stdout)
	case "hydrate-assets":
		code, err = cmdHydrateAssets(rest, stdout)
	case "github-release":
		code, err = cmdGitHubRelease(rest, stdout)
	case "retry-transport":
		code, err = cmdRetryTransport(rest, stdout, stderr)
	case "registry-server":
		code, err = cmdRegistryServer(rest, stdout)
	case "registry-verify-first":
		code, err = cmdRegistryVerifyFirst(rest, stdout, stderr)
	case "registry-publish":
		code, err = cmdRegistryPublish(rest, stdout, stderr)
	case "homebrew-tap":
		code, err = cmdHomebrewTap(rest, stdout)
	case "public-self-update":
		code, err = cmdPublicSelfUpdate(rest, stdout)
	case "plugin-version":
		code, err = cmdPluginVersion(rest)
	case "registry-version":
		code, err = cmdRegistryVersion(rest)
	case "hook-version":
		code, err = cmdHookVersion(rest)
	case "npm-version":
		code, err = cmdNPMVersion(rest)
	case "stamp":
		code, err = cmdStamp(rest, stdout)
	case "ci-gate-scope":
		code, err = cmdCIGateScope(rest, stdout)
	case "pipeline-ratchet":
		code, err = cmdPipelineRatchet(rest, stdout)
	case "trading-run-regex":
		code, err = cmdTradingRunRegex(rest, stdout)
	case "internal-test-split":
		code, err = cmdInternalTestSplit(rest, stdout)
	case "store-compat-needed":
		code, err = cmdStoreCompatNeeded(rest, stdout)
	case "candidate-receipt":
		code, err = cmdCandidateReceipt(rest, stdout)
	case "docs-sync":
		code, err = cmdDocsSync(rest, stdout)
	case "trading-scope":
		code, err = cmdTradingScope(rest)
	case "pages-coverage":
		code, err = cmdPagesCoverage(rest, stdout)
	case "main-candidate":
		code, err = cmdMainCandidate(rest)
	case "build-registry-server":
		code, err = cmdBuildRegistryServer(rest, stdout, stderr)
	case "publish-github-release":
		code, err = cmdPublishGitHubRelease(rest, stdout)
	case "preflight-release":
		code, err = cmdPreflightRelease(rest, stdout)
	case "preflight-resume":
		code, err = cmdPreflightResume(rest, stdout)
	case "repo-layout":
		code, err = cmdRepoLayout(rest, stdout)
	case "commit-msg":
		code, err = cmdCommitMsg(rest)
	case "commit-graph":
		code, err = cmdCommitGraph(rest, stdout)
	case "worktrees":
		code, err = cmdWorktrees(rest, stdout)
	case "deadcode":
		code, err = cmdDeadcode(rest, stdout)
	case "consumer-build":
		code, err = cmdConsumerBuild(rest, stdout)
	case "trading-skip-list":
		code, err = cmdTradingSkipList(rest, stdout)
	case "packaging-suite":
		code, err = cmdPackagingSuite(rest, stdout)
	case "futu-coverage":
		code, err = cmdFutuCoverage(rest, stdout)
	case "app-syntax":
		code, err = cmdAppSyntax(rest)
	case "gofmt-check":
		code, err = cmdGofmtCheck(rest, stdout)
	case "modernize-check":
		code, err = cmdModernizeCheck(rest)
	case "plugin-listing":
		code, err = cmdPluginListing(rest, stdout)
	case "with-release-worktree":
		code, err = cmdWithReleaseWorktree(rest, stdout, stderr)
	case "with-resume-worktrees":
		code, err = cmdWithResumeWorktrees(rest, stdout, stderr)
	case "verify-resume-source":
		code, err = cmdVerifyResumeSource(rest)
	case "ensure-plugin-tag":
		code, err = cmdEnsurePluginTag(rest, stdout)
	default:
		fmt.Fprintf(stderr, "release-check: unknown subcommand %q\n", sub)
		return 2
	}
	if err != nil {
		if sub != "retry-transport" && sub != "with-tag" {
			fmt.Fprintf(stderr, "release-check %s: %v\n", sub, err)
		}
		if code == 0 {
			return 1
		}
		return code
	}
	return 0
}
