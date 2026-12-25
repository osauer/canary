// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func openTestCore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
