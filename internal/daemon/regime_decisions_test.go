// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Attaching an authority takes the journal's lock: a start that binds the
// store while a publication appends must not race it. The race detector is
// what fails here without the lock.
func TestRegimeDecisionJournalAttachesUnderItsLock(t *testing.T) {
	store := openRegimeSnapshotTestStore(t)
	journal := &regimeDecisionJournal{}
	journal.attach(store)
	at := time.Date(2026, 3, 18, 15, 0, 0, 0, time.UTC)
	snapshot := regimeSnapshotCacheFixture(at, "attach")
	snapshot.Lifecycle.Stage = rpc.LifecycleQuiet
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() { journal.attach(store) })
		wg.Go(func() { journal.attachIfDetached(store) })
		wg.Go(func() {
			published := regimecore.SnapshotPublication{Revision: int64(i + 1), PublishedAt: at.Add(time.Duration(i) * time.Minute), Fingerprint: snapshot.Fingerprint}
			if err := journal.appendPublicationContext(t.Context(), snapshot, published); err != nil {
				t.Errorf("append revision %d: %v", published.Revision, err)
			}
		})
	}
	wg.Wait()
}

// The recovery fills in a missing authority and never replaces one; the bind
// at start replaces whatever stood there.
func TestRegimeDecisionJournalKeepsTheAuthorityItHas(t *testing.T) {
	first, second := openRegimeSnapshotTestStore(t), openRegimeSnapshotTestStore(t)
	journal := &regimeDecisionJournal{}
	journal.attachIfDetached(first)
	journal.attachIfDetached(second)
	if journal.core != first {
		t.Fatal("the recovery replaced the journal's authority")
	}
	journal.attach(second)
	if journal.core != second {
		t.Fatal("the bind at start did not take over the journal")
	}
}
