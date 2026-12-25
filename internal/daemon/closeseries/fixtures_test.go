// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package closeseries

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func openMarketTestCoreStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod market authority dir: %v", err)
	}
	store, err := corestore.Open(context.Background(), corestore.Options{
		Path: filepath.Join(dir, "daemon.db"),
	})
	if err != nil {
		t.Fatalf("open market authority: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
