// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
)

// A market document saved again with the same bytes is not rewritten: no new
// revision and no authority-head advance, so the store's write lock and fsyncs
// are not spent on it. A changed payload is still written.
func TestSaveMarketDocumentSkipsAnUnchangedPayload(t *testing.T) {
	store := openAlertRegistryTestStore(t, alertRegistryTestPath(t))
	t.Cleanup(func() { _ = store.Close() })
	const scope, kind = "market/synthetic", "synthetic.current.v1"

	if err := stateio.SaveMarketDocument(t.Context(), store, scope, kind, []byte(`{"version":1,"value":1}`)); err != nil {
		t.Fatal(err)
	}
	first, _, _, err := store.StateDocumentDigest(t.Context(), scope, kind)
	if err != nil {
		t.Fatal(err)
	}
	head, err := store.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if err := stateio.SaveMarketDocument(t.Context(), store, scope, kind, []byte(`{"version":1,"value":1}`)); err != nil {
		t.Fatal(err)
	}
	again, _, _, err := store.StateDocumentDigest(t.Context(), scope, kind)
	if err != nil {
		t.Fatal(err)
	}
	headAgain, err := store.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if again != first || headAgain != head {
		t.Fatalf("unchanged save: revision %d -> %d, head %+v -> %+v; want both unchanged", first, again, head, headAgain)
	}

	if err := stateio.SaveMarketDocument(t.Context(), store, scope, kind, []byte(`{"version":1,"value":2}`)); err != nil {
		t.Fatal(err)
	}
	changed, _, _, err := store.StateDocumentDigest(t.Context(), scope, kind)
	if err != nil {
		t.Fatal(err)
	}
	if changed != first+1 {
		t.Fatalf("changed save: revision %d, want %d", changed, first+1)
	}
	raw, ok, err := stateio.LoadMarketState(store, scope, kind)
	if err != nil || !ok || string(raw) != `{"version":1,"value":2}` {
		t.Fatalf("stored document = %s ok=%v err=%v", raw, ok, err)
	}
}
