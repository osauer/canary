// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The newest commit may stand in either record of the watermark, or in the
// only one an older build writes.
func TestTheCommitCounterIsTheNewestRecord(t *testing.T) {
	for raw, want := range map[string]int64{
		`{"version":1,"head":{"HeadGeneration":7}}`:                                               7,
		`{"version":1,"head":{"HeadGeneration":7},"second":{"head":{"HeadGeneration":8}}}`:        8,
		`{"version":1,"head":{"HeadGeneration":9}    ,"second":{"head":{"HeadGeneration":8}}}   `: 9,
	} {
		path := filepath.Join(t.TempDir(), "daemon.db.head")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := commitNumber(path); err != nil || got != want {
			t.Errorf("%s: %d, %v; want %d", raw, got, err, want)
		}
	}
}
