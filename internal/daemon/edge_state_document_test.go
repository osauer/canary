// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// Saving a document that is already stored, byte for byte, writes nothing:
// the stored revision and the store's commit counter stay where they were. A
// changed document is saved as before.
func TestReplaceEdgeStateDocumentWritesOnlyAChange(t *testing.T) {
	now := time.Date(2026, 11, 20, 6, 30, 0, 0, time.UTC)
	s := forwardTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), &now)
	ctx := t.Context()
	first := []byte(`{"version":1,"state":"ready"}`)
	if err := s.replaceEdgeStateDocument(ctx, scorecardBarsStateKind, first); err != nil {
		t.Fatal(err)
	}
	stored, _, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, scorecardBarsStateKind)
	if err != nil {
		t.Fatal(err)
	}
	head, err := s.coreStore.AuthorityHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.replaceEdgeStateDocument(ctx, scorecardBarsStateKind, first); err != nil {
			t.Fatal(err)
		}
	}
	again, _, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, scorecardBarsStateKind)
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.coreStore.AuthorityHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision != stored.Revision || after != head {
		t.Fatalf("three saves of the stored bytes took the document from revision %d to %d and the head from %d to %d", stored.Revision, again.Revision, head.HeadGeneration, after.HeadGeneration)
	}
	changed := []byte(`{"version":1,"state":"degraded"}`)
	if err := s.replaceEdgeStateDocument(ctx, scorecardBarsStateKind, changed); err != nil {
		t.Fatal(err)
	}
	final, _, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, scorecardBarsStateKind)
	if err != nil {
		t.Fatal(err)
	}
	if final.Revision != stored.Revision+1 || string(final.JSON) != string(changed) {
		t.Fatalf("a changed document was not saved: revision %d, %s", final.Revision, final.JSON)
	}
}
