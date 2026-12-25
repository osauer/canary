// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"os"
	"testing"
)

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
