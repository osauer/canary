// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The sweep takes a row without a PermID only when the broker saw the order
// (a clean flush, or its error with a code) and the grace has passed; a
// transport-uncertain or outcome-less send is never resolved by absence.
func TestReconcileTakesOnlyUnacknowledgedRowsTheBrokerSaw(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	old := now.Add(-orderReconcileGrace - time.Second)
	for _, tc := range []struct {
		view rpc.OrderView
		want bool
	}{
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventSendCompleted, UpdatedAt: old}, true},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventBrokerError, LastErrorCode: 200, UpdatedAt: old}, true},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventSendCompleted, UpdatedAt: now.Add(-time.Minute)}, false},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventSendError, UpdatedAt: old}, false},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventSendAttempted, UpdatedAt: old}, false},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventReconciledUnknown, UpdatedAt: old}, false},
		{rpc.OrderView{LastEvent: orderbook.OrderJournalEventBrokerError, UpdatedAt: old}, false},
	} {
		if got := orderReconcileUnacknowledgedCandidate(tc.view, now); got != tc.want {
			t.Errorf("%s code %d: candidate %v, want %v", tc.view.LastEvent, tc.view.LastErrorCode, got, tc.want)
		}
	}
}
