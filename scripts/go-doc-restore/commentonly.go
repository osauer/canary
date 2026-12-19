// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"os/exec"
	"strings"
)

// runCommentOnly compares every Go file that differs from base, the working
// tree included, token by token with comments dropped. A file listed with
// -except (a path or a directory prefix) is skipped and named.
func runCommentOnly(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("comment-only", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var except multiFlag
	flags.Var(&except, "except", "path or directory allowed to change code (repeatable)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: go-doc-restore comment-only [-except path ...] BASE")
		return 2
	}
	base := flags.Arg(0)
	out, err := exec.Command("git", "diff", "--name-only", "--diff-filter=ACDMR", base, "--", "*.go").Output()
	if err != nil {
		fmt.Fprintf(stderr, "go-doc-restore: git diff %s: %v\n", base, err)
		return 2
	}
	changed, skipped, bad := 0, 0, 0
	for path := range strings.FieldsSeq(string(out)) {
		if excepted(path, except) {
			skipped++
			continue
		}
		changed++
		before, beforeErr := exec.Command("git", "show", base+":"+path).Output()
		after, afterErr := os.ReadFile(path)
		if beforeErr != nil && afterErr == nil && onlyPackageClause(after) {
			// A new doc.go-style file: a package comment and the package
			// clause, no other code.
			continue
		}
		if beforeErr != nil || afterErr != nil {
			fmt.Fprintf(stderr, "comment-only: %s was added or removed, which is a code change\n", path)
			bad++
			continue
		}
		if diff := firstCodeDifference(before, after); diff != "" {
			fmt.Fprintf(stderr, "comment-only: %s: %s\n", path, diff)
			bad++
		}
	}
	if bad > 0 {
		fmt.Fprintf(stderr, "comment-only: %d of %d changed Go files change code since %s\n", bad, changed, base)
		return 1
	}
	fmt.Fprintf(stdout, "comment-only: %d Go files changed since %s, comments only (%d excepted: %s)\n", changed, base, skipped, strings.Join(except, ", "))
	return 0
}

func excepted(path string, except []string) bool {
	for _, e := range except {
		if path == e || strings.HasPrefix(path, strings.TrimSuffix(e, "/")+"/") {
			return true
		}
	}
	return false
}

type tok struct {
	tok  token.Token
	lit  string
	line int
}

// codeTokens scans src with comments dropped, except a comment line a tool
// reads (a //go: directive, //nolint, // docgen:...), which counts as code.
// Automatic semicolons are dropped too: a blank line or a comment can move
// one without changing the program, and gofmt fixes their places anyway.
func codeTokens(src []byte) []tok {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var out []tok
	for {
		pos, t, lit := s.Scan()
		if t == token.EOF {
			return out
		}
		if t == token.SEMICOLON && lit == "\n" {
			continue
		}
		if t == token.COMMENT {
			text, ok := strings.CutPrefix(lit, "//")
			if !ok || !isDirective(text) {
				continue
			}
			lit = strings.TrimRight(lit, " \t\r")
		}
		out = append(out, tok{tok: t, lit: lit, line: fset.Position(pos).Line})
	}
}

func firstCodeDifference(before, after []byte) string {
	if bytes.Equal(before, after) {
		return ""
	}
	a, b := codeTokens(before), codeTokens(after)
	for i := range min(len(a), len(b)) {
		if a[i].tok != b[i].tok || a[i].lit != b[i].lit {
			return fmt.Sprintf("line %d: %s %q became %s %q", b[i].line, a[i].tok, a[i].lit, b[i].tok, b[i].lit)
		}
	}
	if len(a) != len(b) {
		return fmt.Sprintf("%d code tokens became %d", len(a), len(b))
	}
	return ""
}

// onlyPackageClause reports whether src holds no code but its package
// clause, as a doc.go file does.
func onlyPackageClause(src []byte) bool {
	toks := codeTokens(src)
	return len(toks) == 2 && toks[0].tok == token.PACKAGE && toks[1].tok == token.IDENT
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(value string) error {
	*m = append(*m, value)
	return nil
}
