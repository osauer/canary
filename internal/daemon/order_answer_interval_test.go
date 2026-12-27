// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
)

// An order the broker reports every minute must never look quiet to the
// reconcile sweep, though its unchanged answers are recorded less often.
func TestUnchangedAnswersStayInsideTheReconcileGrace(t *testing.T) {
	if 2*orderbook.UnchangedAnswerEvery > orderReconcileGrace {
		t.Fatalf("answers recorded every %v, reconcile grace %v: want at least two in each grace", orderbook.UnchangedAnswerEvery, orderReconcileGrace)
	}
}
