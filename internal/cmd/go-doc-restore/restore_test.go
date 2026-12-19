// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"
)

func TestRemainder(t *testing.T) {
	long := []string{" Run starts the loop and", " stops it when ctx ends. It", " never returns an error."}
	for _, tc := range []struct {
		name      string
		short     []string
		firstLine bool
		want      bool
	}{
		{"middle line cut", []string{" Run starts the loop and", " never returns an error."}, true, true},
		{"last lines cut", []string{" Run starts the loop and"}, false, true},
		{"same text is no remainder", long, false, false},
		{"a changed line is no remainder", []string{" Run starts the loop and", " returns an error."}, false, false},
		{"order matters", []string{" never returns an error.", " Run starts the loop and"}, false, false},
		{"first line must match for body comments", []string{" stops it when ctx ends. It"}, true, false},
		{"empty is no remainder", nil, false, false},
	} {
		if got := remainder(tc.short, long, tc.firstLine); got != tc.want {
			t.Errorf("%s: remainder = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClassify(t *testing.T) {
	before := place{lines: []string{" A does x", " and y."}, code: "func A ( )"}
	cut := place{lines: []string{" A does x"}}
	for _, tc := range []struct {
		name    string
		today   place
		want    string
		changed bool
	}{
		{"unchanged since the cut", place{lines: cut.lines, code: "func A ( )"}, "restore", false},
		{"code changed since", place{lines: cut.lines, code: "func A ( x int )"}, "restore", true},
		{"edited since the cut", place{lines: []string{" A does x now."}, code: "func A ( )"}, "hand", false},
		{"a later deletion is kept", place{lines: []string{" and y."}, code: "func A ( )"}, "hand", false},
	} {
		p, ok := classify("d", tc.today, cut, before)
		if !ok || p.verdict != tc.want || p.codeChanged != tc.changed {
			t.Errorf("%s: classify = %v %q changed=%v, want %q changed=%v", tc.name, ok, p.verdict, p.codeChanged, tc.want, tc.changed)
		}
	}
	if _, ok := classify("d", before, cut, before); ok {
		t.Error("a comment whole again was proposed")
	}
	directive := place{lines: []string{"go:generate stringer", " A does x", " and y."}}
	if p, _ := classify("d", place{lines: []string{"go:generate stringer"}}, place{lines: []string{"go:generate stringer"}}, directive); p.verdict != "hand" {
		t.Errorf("a restore that writes a directive is %q, want hand", p.verdict)
	}
}

func TestFirstCodeDifference(t *testing.T) {
	base := "package a\n\n// F does a thing\nfunc F() int { return 1 }\n"
	for _, tc := range []struct {
		name, after string
		code        bool
	}{
		{"comment text", "package a\n\n// F does a thing\n// and another.\nfunc F() int { return 1 }\n", false},
		{"blank lines and a code block", "package a\n\n// F does a thing:\n//\n//\tF()\n\nfunc F() int { return 1 }\n", false},
		{"a literal", "package a\n\n// F does a thing\nfunc F() int { return 2 }\n", true},
		{"a directive added", "package a\n\n//go:noinline\nfunc F() int { return 1 }\n", true},
		{"a nolint added", "package a\n\n// F does a thing\nfunc F() int { return 1 } //nolint:all\n", true},
		{"a docgen line", "package a\n\n// docgen:env X | x\nfunc F() int { return 1 }\n", true},
	} {
		diff := firstCodeDifference([]byte(base), []byte(tc.after))
		if (diff != "") != tc.code {
			t.Errorf("%s: difference %q, want code change %v", tc.name, diff, tc.code)
		}
	}
	directive := "package a\n\n//go:generate x\nfunc F() int { return 1 }\n"
	if diff := firstCodeDifference([]byte(directive), []byte(strings.Replace(directive, "go:generate x", "go:generate y", 1))); diff == "" {
		t.Error("a changed directive passed as a comment")
	}
}

func TestOnlyPackageClause(t *testing.T) {
	if !onlyPackageClause([]byte("// Copyright\n\n// Package a does x.\npackage a\n")) {
		t.Error("a doc.go file was refused")
	}
	if onlyPackageClause([]byte("// Package a does x.\npackage a\n\nvar X = 1\n")) {
		t.Error("a file with a declaration passed as a doc.go file")
	}
	if onlyPackageClause([]byte("//go:build trading\n\npackage a\n")) {
		t.Error("a file with a build directive passed as a doc.go file")
	}
}
