// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// One report that does not parse leaves the others in the store's view. It is
// named while it lasts, its rows are gone with it, and it comes back whole.
func TestRefreshSetsAsideAReportThatDoesNotParse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	core, err := corestore.Open(t.Context(), corestore.Options{Path: privateStorePath(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = core.Close() }()
	names := []string{"flex-20260901.xml", "flex-20260902.xml", "flex-20260903.xml"}
	for i, name := range names {
		day := "2026090" + string(rune('1'+i))
		writeReport(t, name, "DU1234567", day+";200000", day, day, dividendSection("D"+day, 1, day))
	}
	dir, err := Dir()
	if err != nil {
		t.Fatal(err)
	}
	var cache Cache
	view := func(setAside ...string) {
		t.Helper()
		if err := cache.Refresh(t.Context(), core, Selection{}, time.Now); err != nil {
			t.Fatal(err)
		}
		files, err := core.LoadStatementFiles(t.Context(), ScopeFor(Selection{}))
		if err != nil || len(files) != len(names)-len(setAside) {
			t.Fatalf("%d reports in the view, want %d: %v", len(files), len(names)-len(setAside), err)
		}
		if got := cache.SetAside(); !slices.Equal(got, setAside) {
			t.Fatalf("set aside %v, want %v", got, setAside)
		}
	}
	view()
	whole := map[string][]byte{}
	for _, name := range names[:2] {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		whole[name] = raw
		if err := os.WriteFile(filepath.Join(dir, name), raw[:len(raw)/2], 0o600); err != nil {
			t.Fatal(err)
		}
	}
	view(names[1], names[0]) // newest first
	for name, raw := range whole {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	view()
	// Anything but a bad report still fails: a link is not evidence.
	if err := os.Symlink(filepath.Join(dir, names[0]), filepath.Join(dir, "flex-20260904.xml")); err != nil {
		t.Fatal(err)
	}
	if err := cache.Refresh(t.Context(), core, Selection{}, time.Now); err == nil {
		t.Fatal("a linked report was projected")
	}
}
