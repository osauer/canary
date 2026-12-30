// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// A snapshot reads its other sources first, which takes seconds. A portfolio
// receipt that arrives meanwhile is current evidence, not evidence from the
// future: judged as such, the fee source read unknown for one refresh and was
// back at the next, with nothing changed.
func TestAPortfolioReceiptDuringTheSnapshotKeepsTheFeeSourceStatus(t *testing.T) {
	started := time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	receipt := started.Add(2 * time.Second)
	cache := New(Options{
		Now: func() time.Time { return started.Add(3 * time.Second) },
		StreamHealth: func(_ stateio.BrokerScope, health ibkr.PortfolioStreamHealth, now time.Time) string {
			if health.LastUpdateAt.After(now) {
				return alertshadow.OrderIntegrityHealthUnavailable
			}
			return alertshadow.OrderIntegrityHealthCurrent
		},
		PositionsInScope: func([]*ibkr.RawPosition, stateio.BrokerScope) bool { return true },
		Sources: Sources{Positions: func() ([]*ibkr.RawPosition, ibkr.PortfolioStreamHealth, error) {
			held := &ibkr.RawPosition{Account: "DU123", Position: 100, Contract: ibkr.Contract{ConID: 910010, Symbol: "SYNA", SecType: "STK", Currency: "USD"}}
			return []*ibkr.RawPosition{held}, ibkr.PortfolioStreamHealth{Account: "DU123", LastUpdateAt: receipt}, nil
		}},
	})
	scope := func() stateio.BrokerScope { return stateio.BrokerScope{Account: "DU123", Mode: rpc.AccountModePaper} }
	rows, health := cache.heldShortFeeRateCoverage(t.Context(), []string{"SYNA"}, nil, scope, started, rpc.SourceHealth{Status: rpc.SourceStatusOK})
	if len(rows) != 0 || health.Status != rpc.SourceStatusOK {
		t.Fatalf("a receipt 2 s into the snapshot: status %q, gaps %+v; want the source's own status and no gap", health.Status, rows)
	}
}
