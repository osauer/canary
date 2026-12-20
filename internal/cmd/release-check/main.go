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
		fmt.Fprintln(stderr, "usage: release-check <line|latest|major|origin|source|tag|site-sync|payload-inventory|changelog-public|changelog-entry|github-state|prune-drafts> [args...]")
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
	case "github-state":
		code, err = cmdGitHubState(rest, stdout)
	case "prune-drafts":
		code, err = cmdPruneDrafts(rest, stdout)
	default:
		fmt.Fprintf(stderr, "release-check: unknown subcommand %q\n", sub)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "release-check %s: %v\n", sub, err)
		if code == 0 {
			return 1
		}
		return code
	}
	return 0
}
