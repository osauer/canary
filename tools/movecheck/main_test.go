// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range files {
		p := filepath.Join(root, "internal/daemon", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A declaration that moves into a part and is exported stays the same; one
// token more, a number included, does not.
func TestAMoveIsEqualAndAChangeIsNot(t *testing.T) {
	parts := map[string]bool{"box": true}
	before := load(tree(t, map[string]string{"a.go": "package daemon\n\n// old words\nfunc limit(n int) int { return min(n, 5) }\n\nfunc use() int { return limit(1) }\n"}), false, parts, nil)
	moved := load(tree(t, map[string]string{
		"a.go":     "package daemon\n\nfunc use() int { return box.Limit(1) }\n",
		"box/b.go": "package box\n\n// Limit has new words.\nfunc Limit(n int) int { return min(n, 5) }\n",
	}), false, parts, nil)
	body := func(ds []decl) map[string]string {
		m := map[string]string{}
		for _, d := range ds {
			m[d.key] = d.body
		}
		return m
	}
	b, m := body(before), body(moved)
	if len(b) != 2 || b["limit"] != m["limit"] || b["use"] != m["use"] {
		t.Errorf("a pure move differs: %v and %v", b, m)
	}
	changed := body(load(tree(t, map[string]string{"a.go": "package daemon\n\nfunc limit(n int) int { return min(n, 6) }\n"}), false, parts, nil))
	if changed["limit"] == b["limit"] {
		t.Error("a changed number compared equal")
	}
}
