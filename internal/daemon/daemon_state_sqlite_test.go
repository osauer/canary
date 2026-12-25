// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

func appendCoreEventsForTest(t *testing.T, core *corestore.Store, eventType string, count int, payload []byte) {
	t.Helper()
	at := time.Date(2026, 3, 16, 14, 0, 0, 0, time.UTC)
	inputs := make([]corestore.EventInput, count)
	for i := range inputs {
		inputs[i] = corestore.EventInput{
			ScopeKey: stateio.DaemonStateScope, EventKey: fmt.Sprintf("%s:%06d", eventType, i), Type: eventType,
			Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
			OccurredAt: at.Add(time.Duration(i) * time.Minute), PayloadJSON: payload,
		}
	}
	for batch := range slices.Chunk(inputs, 500) {
		if _, err := core.AppendEvents(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
}

// Every event of the type is read once, in order, a page at a time.
func TestCoreEventsAreReadInPages(t *testing.T) {
	core := openRegimeSnapshotTestStore(t)
	appendCoreEventsForTest(t, core, coreEventStressDecision, 5, []byte(`{"v":1}`))
	appendCoreEventsForTest(t, core, coreEventRuleTransition, 3, []byte(`{"v":1}`))
	var sizes []int
	var keys []string
	if err := stateio.EachEventPage(t.Context(), core, coreEventStressDecision, 2, func(page []corestore.EventRecord) {
		sizes = append(sizes, len(page))
		for _, event := range page {
			keys = append(keys, event.EventKey)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sizes, []int{2, 2, 1}) || len(keys) != 5 || !slices.IsSorted(keys) {
		t.Fatalf("pages of %v events with keys %v", sizes, keys)
	}
}

// A start that cannot read a decision stream fails instead of serving part of
// the history later.
func TestStartFailsWhenADecisionStreamIsUnreadable(t *testing.T) {
	core := openRegimeSnapshotTestStore(t)
	appendCoreEventsForTest(t, core, coreEventStressDecision, 1, []byte(`{"v":1}`))
	if err := (&Server{}).bindDecisionStores(t.Context(), core); err != nil {
		t.Fatalf("a readable history: %v", err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (&Server{}).bindDecisionStores(stopped, core); err == nil || !strings.Contains(err.Error(), "events from SQLite") {
		t.Fatalf("an unreadable history: %v", err)
	}
}
