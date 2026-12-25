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
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// flexCheckDocument is the statement check's document in daemon.db, with the
// keys a stored one has.
type flexCheckDocument struct {
	Version          int       `json:"version"`
	QueryFingerprint string    `json:"query_fingerprint,omitempty"`
	Stage            string    `json:"stage,omitempty"`
	LastAttempt      time.Time `json:"last_attempt,omitzero"`
	LastSuccess      time.Time `json:"last_success,omitzero"`
	LastReason       string    `json:"last_reason,omitempty"`
	LastBrokerCode   string    `json:"last_broker_code,omitempty"`
	LastRetryable    bool      `json:"last_retryable,omitempty"`
	TargetDate       time.Time `json:"target_date,omitzero"`
	CoverageTo       time.Time `json:"coverage_to,omitzero"`
	NextAttempt      time.Time `json:"next_attempt,omitzero"`
}

// waitFlexCheck returns once no statement check is running.
func waitFlexCheck(t *testing.T, s *Server) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); s.flex.flexFetch.Busy(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the statement check does not end")
		}
	}
}

// writeFlexCheckState stores the statement check's document, as a check that
// ended in state would have left it. A check already bound to core takes it
// up at its next flexstatements.Bind, the way a restarted daemon does.
func writeFlexCheckState(t *testing.T, core *corestore.Store, state flexCheckDocument) {
	t.Helper()
	state.Version = 2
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
func restartFlexCheckWith(t *testing.T, s *Server, core *corestore.Store, state flexCheckDocument) {
	t.Helper()
	writeFlexCheckState(t, core, state)
	if err := s.flex.flexFetch.Bind(t.Context(), core); err != nil {
		t.Fatal(err)
	}
}

// readFlexCheckState is the statement check's stored document.
func readFlexCheckState(t *testing.T, core *corestore.Store) flexCheckDocument {
	t.Helper()
	doc, ok, err := core.GetStateDocument(t.Context(), stateio.DaemonStateScope, "flex_fetch")
	if err != nil || !ok {
		t.Fatalf("statement check state: stored=%v err=%v", ok, err)
	}
	var state flexCheckDocument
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
		_ = s.flex.lane.Report(context.Background(), flexfetch.Query{Broker: func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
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
	dir, err := flexstatements.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	selection := flexstatements.Selection{ActiveQueryFingerprint: flexstatements.QueryFingerprint(query)}
	for i, raw := range reports {
		name := fmt.Sprintf("flex-%s-%d.xml", selection.ActiveQueryFingerprint, i)
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := (&flexstatements.Cache{}).Refresh(t.Context(), store, selection, func() time.Time { return now }); err != nil {
		t.Fatal(err)
	}
}
