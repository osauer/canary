// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// bookEvidence measures the held book for option exits through the broker
// source, as a proposal refresh does.
func (d *simDesk) bookEvidence() optionexit.Evidence {
	d.t.Helper()
	var pos rpc.PositionsResult
	d.waitFor("the held book", 30*time.Second, func() bool {
		var rerr *rpc.Error
		pos, rerr = dispatchJSON[rpc.PositionsResult](d.t, d.srv, rpc.MethodPositionsList, rpc.PositionsListParams{})
		return rerr == nil && len(pos.Stocks) > 0 && len(pos.Options) > 0
	})
	return d.srv.engines.tradeProposals.optionExitEvidence(d.t.Context(), &pos, time.Now())
}

// The option book holds SYNA stock beside its options. With both sessions open
// the whole book is measured: every option's model, the stock's live price.
// A stock line the gateway calls live and then frozen is no price, and neither
// is one read while the stock's own market is closed.
func TestSimulatedTWSOptionExitEvidenceWithAStockHeld(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	syna, ok := d.sim.Book().StockConID("SYNA")
	if !ok {
		t.Fatal("the option book lists no SYNA stock")
	}

	ev := d.bookEvidence()
	if ev.Failure != "" || ev.Fingerprint == "" || ev.Closed || len(ev.Underlyings) == 0 {
		t.Fatalf("a book with a stock was not measured in an open session: failure %q, fingerprint %q, closed %v", ev.Failure, ev.Fingerprint, ev.Closed)
	}

	d.feed(syna, "corrected-frozen")
	if ev := d.bookEvidence(); ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" {
		t.Fatalf("a stock price the gateway corrected to frozen measured the book: failure %q, fingerprint %q", ev.Failure, ev.Fingerprint)
	}

	d.feed(syna, "live")
	if ev := d.bookEvidence(); ev.Failure != "" || ev.Fingerprint == "" {
		t.Fatalf("the live feed came back and the book was not measured: failure %q", ev.Failure)
	}
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{})
	if ev := d.bookEvidence(); ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" {
		t.Fatalf("a stock price from a closed stock market measured the book: failure %q, fingerprint %q", ev.Failure, ev.Fingerprint)
	}
}
