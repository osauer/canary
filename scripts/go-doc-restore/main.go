// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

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
		fmt.Fprintln(stderr, "usage: go-doc-restore report|apply|comment-only ...")
		return 2
	}
	switch args[0] {
	case "report", "apply":
		return runRestore(args[0] == "apply", args[1:], stdout, stderr)
	case "comment-only":
		return runCommentOnly(args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "go-doc-restore: unknown mode %q\n", args[0])
	return 2
}
