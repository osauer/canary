// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// writeFlexCheckState stores the statement check's document, as a check that
// ended in state would have left it. A check already bound to core takes it
// up at its next bindCore, the way a restarted daemon does.
func writeFlexCheckState(t *testing.T, core *corestore.Store, state flexFetchStateV2) {
	t.Helper()
	state.Version = flexFetchStateVersion
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	doc, _, err := core.GetStateDocument(t.Context(), stateio.DaemonStateScope, "flex_fetch")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: "flex_fetch", ExpectedRevision: doc.Revision, JSON: raw}); err != nil {
		t.Fatal(err)
	}
}

// restartFlexCheckWith is a daemon that starts on a stored check state.
func restartFlexCheckWith(t *testing.T, s *Server, core *corestore.Store, state flexFetchStateV2) {
	t.Helper()
	writeFlexCheckState(t, core, state)
	if err := s.flex.flexFetch.bindCore(t.Context(), core); err != nil {
		t.Fatal(err)
	}
}

// readFlexCheckState is the statement check's stored document.
func readFlexCheckState(t *testing.T, core *corestore.Store) flexFetchStateV2 {
	t.Helper()
	doc, ok, err := core.GetStateDocument(t.Context(), stateio.DaemonStateScope, "flex_fetch")
	if err != nil || !ok {
		t.Fatalf("statement check state: stored=%v err=%v", ok, err)
	}
	var state flexFetchStateV2
	if err := json.Unmarshal(doc.JSON, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// requireFlexLaneHeld fails unless another request must wait for the one the
// caller is inside of.
func requireFlexLaneHeld(t *testing.T, s *Server, message string) {
	t.Helper()
	entered := make(chan struct{})
	go func() {
		_ = s.flex.lane.report(context.Background(), flexQuery{Broker: func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
			close(entered)
			return nil, errors.New("probe")
		}}, nil)
	}()
	select {
	case <-entered:
		t.Fatal(message)
	case <-time.After(50 * time.Millisecond):
	}
}

// seedStatements retains raw reports as query's evidence, in the order given
// from oldest to newest name, and projects them into store. The statement
// directory is the test's own.
func seedStatements(t *testing.T, store *corestore.Store, query string, now time.Time, reports ...[]byte) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", privateTestDir(t))
	dir, err := flexstore.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	selection := flexstore.Selection{ActiveQueryFingerprint: flexstore.QueryFingerprint(query)}
	for i, raw := range reports {
		name := fmt.Sprintf("flex-%s-%d.xml", selection.ActiveQueryFingerprint, i)
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := (&flexstore.Cache{}).Refresh(t.Context(), store, selection, func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
}
