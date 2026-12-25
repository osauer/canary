// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Visibility is proven by the poll that first saw another client's execution
// and stays proven, with that poll's time, across later polls of the same
// scope; another account, mode or client id starts unproven again.
func TestExecutionVisibilityIsProvenOnceAndKeepsItsTime(t *testing.T) {
	t.Parallel()
	rt := NewForTest[*session]()
	scope := stateio.BrokerScope{Account: "DU0000000", Mode: rpc.AccountModePaper}
	status := rpc.TradingStatus{Account: scope.Account, Mode: scope.Mode, ClientID: 15}
	first := time.Date(2026, 10, 18, 11, 35, 0, 0, time.UTC)

	unproven := Visibility(15, rt.PollFor(status))
	if unproven.Visibility != rpc.ExecutionVisibilityUnproven || unproven.ClientID != 15 || unproven.Setting != rpc.ExecutionVisibilitySetting || !unproven.ProvenAt.IsZero() {
		t.Fatalf("unproven verdict: %+v", unproven)
	}
	if !strings.Contains(unproven.Action, rpc.ExecutionVisibilitySetting) || !strings.Contains(unproven.Action, "(15)") {
		t.Fatalf("unproven action must name the setting and the client id: %q", unproven.Action)
	}

	rt.RecordPoll(Poll[*session]{Scope: scope, ClientID: 15, At: first, Complete: true, OtherClientsSeen: true, OtherClientsSeenAt: first})
	rt.RecordPoll(Poll[*session]{Scope: scope, ClientID: 15, At: first.Add(time.Minute), Complete: true})
	proven := Visibility(15, rt.PollFor(status))
	if proven.Visibility != rpc.ExecutionVisibilityAllClients || !proven.ProvenAt.Equal(first) || proven.Action != "" {
		t.Fatalf("proven verdict: %+v", proven)
	}

	other := status
	other.ClientID = 7
	if got := Visibility(7, rt.PollFor(other)); got.Visibility != rpc.ExecutionVisibilityUnproven || !got.ProvenAt.IsZero() {
		t.Fatalf("another client id must start unproven: %+v", got)
	}
	rt.RecordPoll(Poll[*session]{Scope: stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}, ClientID: 15, At: first.Add(2 * time.Minute), Complete: true})
	if got := Visibility(15, rt.PollFor(status)); got.Visibility != rpc.ExecutionVisibilityUnproven {
		t.Fatalf("another account must not inherit the proof: %+v", got)
	}
}

func TestExecutionCoverageUsesOnlyDatedFillsInTheCurrentAccountAnswer(t *testing.T) {
	at := time.Date(2026, 11, 3, 15, 0, 0, 0, time.UTC)
	fill := func(account, stamp string) ibkrlib.OrderLifecycleEvent {
		return ibkrlib.OrderLifecycleEvent{Account: account, ExecTime: stamp}
	}
	for _, tc := range []struct {
		name   string
		rows   []ibkrlib.OrderLifecycleEvent
		want   time.Time
		wantOK bool
	}{
		// An empty answer is evidence of no fills, not of no coverage: it
		// dates nothing itself and extends the chain (coverage).
		{"empty", nil, time.Time{}, true},
		{"oldest current answer", []ibkrlib.OrderLifecycleEvent{fill("DU1234567", "20261103-14:00:00"), fill("DU1234567", "20261103-13:00:00")}, at.Add(-2 * time.Hour), true},
		{"another account cannot extend coverage", []ibkrlib.OrderLifecycleEvent{fill("DU7654321", "20261102-13:00:00"), fill("DU1234567", "20261103-14:00:00")}, at.Add(-time.Hour), true},
		{"receipt fallback not proof", []ibkrlib.OrderLifecycleEvent{fill("DU1234567", "20261103 14:00:00")}, time.Time{}, false},
		{"one ambiguous timestamp", []ibkrlib.OrderLifecycleEvent{fill("DU1234567", "20261103-14:00:00"), fill("DU1234567", "")}, time.Time{}, false},
		{"unknown account", []ibkrlib.OrderLifecycleEvent{fill("", "20261103-14:00:00")}, time.Time{}, false},
		{"future execution", []ibkrlib.OrderLifecycleEvent{fill("DU1234567", "20261103-16:00:00")}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := coverageFrom(tc.rows, "DU1234567", at); !got.Equal(tc.want) || ok != tc.wantOK {
				t.Fatalf("coverage starts at %v (%v), want %v (%v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
