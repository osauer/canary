// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// cmdGoImports verifies that every tracked/non-ignored non-generated Go source
// file groups imports canonically: standard library, third-party modules, then
// Canary packages, with at most one optional trailing blank-import ("_") group.
func cmdGoImports(args []string, stdout io.Writer) (int, error) {
	if len(args) > 1 {
		return 2, fmt.Errorf("usage: release-check go-imports [repo-root]")
	}
	var root string
	var err error
	if len(args) == 1 {
		root = args[0]
	} else {
		root, err = repoTopLevel()
		if err != nil {
			return 1, err
		}
	}
	out, err := execCmd(root, "git", "ls-files", "--cached", "--others", "--exclude-standard", "*.go")
	if err != nil {
		return 1, err
	}
	var bad []string
	for _, rel := range nonEmptyLines(out) {
		if strings.HasPrefix(rel, "pkg/futu/internal/pb/") {
			continue
		}
		full := filepath.Join(root, rel)
		if _, statErr := os.Stat(full); statErr != nil {
			continue
		}
		if reason, err := checkFileImportGroups(full); err != nil {
			return 1, fmt.Errorf("%s: %w", rel, err)
		} else if reason != "" {
			bad = append(bad, fmt.Sprintf("%s: %s", rel, reason))
		}
	}
	if len(bad) > 0 {
		return 1, fmt.Errorf("non-canonical Go import grouping (expected std, third-party, github.com/osauer/canary):\n  %s", strings.Join(bad, "\n  "))
	}
	_ = stdout
	return 0, nil
}

func classifyImportGroup(importPath string) int {
	first, _, _ := strings.Cut(importPath, "/")
	if !strings.Contains(first, ".") {
		return 0 // standard library
	}
	if strings.HasPrefix(importPath, "github.com/osauer/canary") {
		return 2 // Canary module
	}
	return 1 // third-party module
}

func checkFileImportGroups(path string) (string, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return checkSourceImportGroups(path, src)
}

func checkSourceImportGroups(filename string, src []byte) (string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(src), "\n")
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT || !gd.Lparen.IsValid() || len(gd.Specs) <= 1 {
			continue
		}
		type specItem struct {
			path  string
			blank bool
			group int
			start int // 1-based line including leading doc comment
			end   int // 1-based end line
		}
		items := make([]specItem, 0, len(gd.Specs))
		for _, sp := range gd.Specs {
			imp := sp.(*ast.ImportSpec)
			unquoted, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				return "", uerr
			}
			start := fset.Position(imp.Pos()).Line
			if imp.Doc != nil {
				if docLine := fset.Position(imp.Doc.Pos()).Line; docLine < start {
					start = docLine
				}
			}
			end := fset.Position(imp.End()).Line
			blank := imp.Name != nil && imp.Name.Name == "_"
			items = append(items, specItem{
				path:  unquoted,
				blank: blank,
				group: classifyImportGroup(unquoted),
				start: start,
				end:   end,
			})
		}
		var paragraphs [][]specItem
		cur := []specItem{items[0]}
		for i := 1; i < len(items); i++ {
			hasBlankLine := false
			for ln := items[i-1].end + 1; ln < items[i].start && ln-1 < len(lines); ln++ {
				if strings.TrimSpace(lines[ln-1]) == "" {
					hasBlankLine = true
					break
				}
			}
			if hasBlankLine {
				paragraphs = append(paragraphs, cur)
				cur = []specItem{items[i]}
			} else {
				cur = append(cur, items[i])
			}
		}
		paragraphs = append(paragraphs, cur)

		prevGroup := -1
		for pi, para := range paragraphs {
			isTrailingBlank := pi == len(paragraphs)-1 && len(paragraphs) > 1
			if isTrailingBlank {
				for _, it := range para {
					if !it.blank {
						isTrailingBlank = false
						break
					}
				}
			}
			if isTrailingBlank {
				continue
			}
			g := para[0].group
			for _, it := range para[1:] {
				if it.group != g {
					return fmt.Sprintf("mixed import groups in paragraph starting at line %d (%q vs %q)", para[0].start, para[0].path, it.path), nil
				}
			}
			if g == prevGroup {
				return fmt.Sprintf("split import group across blank line before line %d (%q)", para[0].start, para[0].path), nil
			}
			if g < prevGroup {
				return fmt.Sprintf("out-of-order import group at line %d (%q)", para[0].start, para[0].path), nil
			}
			prevGroup = g
		}
	}
	return "", nil
}
