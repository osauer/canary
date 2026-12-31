// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/coreupgrade"
)

// The first start after v5.0.0 runs every later migration at once. On a store
// with rows for more than one of them to remove, the upgrade the daemon runs
// removes the repeats and nothing else, retires the old backup for a checked
// copy and its receipt, and leaves a store that opens and needs no more work.
func TestOneStartUpgradesAV500StoreWithEveryKindOfRepeat(t *testing.T) {
	t.Parallel()
	path, before := corestore.NewOneJumpStore(t)
	head, err := coreupgrade.EnsureCurrent(t.Context(), path, &before, time.Now())
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if head.AuthorityEpoch != before.AuthorityEpoch || head.HeadGeneration != before.HeadGeneration+1 || head.LastEventSeq != before.LastEventSeq {
		t.Fatalf("head %+v after %+v", head, before)
	}
	open := func(path string, minimum *corestore.AuthorityHead) {
		t.Helper()
		store, err := corestore.Open(t.Context(), corestore.Options{Path: path, MinimumHead: minimum})
		if err != nil {
			t.Fatalf("open %s: %v", filepath.Base(path), err)
		}
		defer store.Close()
		stress, orders, instruments := corestore.OneJumpContents(t, store)
		if !slices.Equal(stress, []string{"first", "change"}) || !slices.Equal(orders, []string{"a-0", "a-1"}) || instruments != 1 {
			t.Fatalf("%s kept stress %q, orders %q, %d instrument versions", filepath.Base(path), stress, orders, instruments)
		}
	}
	open(path, head)
	if pending, err := coreupgrade.Pending(path); err != nil || pending {
		t.Fatalf("the upgrade is still pending: %v, %v", pending, err)
	}
	again, err := coreupgrade.EnsureCurrent(t.Context(), path, head, time.Now())
	if err != nil || again == nil || *again != *head {
		t.Fatalf("a second start: %+v, %v", again, err)
	}

	backups, err := filepath.Glob(filepath.Join(filepath.Dir(path), "backups", "*.db"))
	if err != nil || len(backups) != 1 || filepath.Ext(backups[0][:len(backups[0])-len(".db")]) != ".target" {
		t.Fatalf("backups %q, %v; want the checked copy of the upgraded store alone", backups, err)
	}
	if receipts, err := filepath.Glob(filepath.Join(filepath.Dir(path), "backups", "*.maintenance.json")); err != nil || len(receipts) != 1 {
		t.Fatalf("receipts %q, %v", receipts, err)
	}
	open(backups[0], nil)
}
