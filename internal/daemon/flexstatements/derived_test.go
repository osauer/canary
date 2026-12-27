// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDerivedReadsAgainOnlyWhenTheProjectionMayHaveChanged(t *testing.T) {
	cache, core, path := acceptedFlexFixture(t)
	var derived Derived[int]
	reads := 0
	get := func(key string) int {
		t.Helper()
		got, err := derived.Get(core, key, func() (int, error) { reads++; return reads, nil })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for range 2 {
		if get("a") != 1 {
			t.Fatal("an unchanged projection was read twice")
		}
	}
	if get("b") != 2 {
		t.Fatal("another key got the first key's value")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "20260103;120000", "20260103;130000", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cache.Refresh(t.Context(), core, Selection{}, time.Now); err != nil {
		t.Fatal(err)
	}
	if get("b") != 3 {
		t.Fatal("a new report left the old value standing")
	}

	failed := errors.New("unreadable")
	if _, err := derived.Get(core, "c", func() (int, error) { return 0, failed }); !errors.Is(err, failed) {
		t.Fatalf("read failure lost: %v", err)
	}
	if get("c") != 4 {
		t.Fatal("a failed read was kept")
	}
}
