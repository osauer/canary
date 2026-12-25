// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Preparing a stop leaves the book's cash row as the last rebuild served it,
// preparation after preparation, and does not start a new sweep revision;
// preparing the cash row itself rebuilds it, and so does a plain refresh.
// The cash row here is planted in the served book: the simulated desk's
// policy sweeps nothing, so a rebuild that computes the cash rows drops it.
func TestSimulatedTWSPreparationKeepsTheBooksCashRows(t *testing.T) {
	book, _, _ := coverBook(t, 300, 0)
	d, _ := optionDesk(t, book, true)
	e := d.srv.engines.tradeProposals
	cashRowOf := func(snap rpc.TradeProposalSnapshot) (rpc.TradeProposal, bool) {
		for _, p := range snap.Proposals {
			if p.Key == "cash-sweep:planted" {
				return p, true
			}
		}
		return rpc.TradeProposal{}, false
	}
	preview := func(key, revision string) rpc.TradeProposalPreviewResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.TradeProposalPreviewResult](t, d.srv, rpc.MethodTradeProposalsPreview, rpc.TradeProposalPreviewParams{Key: key, Revision: revision})
		if rerr != nil {
			t.Fatalf("preview %s: %+v", key, rerr)
		}
		return res
	}
	// fullRebuilds counts the rebuilds that computed their own cash rows.
	fullRebuilds := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := 0
		for rebuilt, cashAsOf := range e.cashAsOf {
			if rebuilt == cashAsOf.UnixNano() {
				n++
			}
		}
		return n
	}

	// cashAsOfFor is when the cash rows a snapshot serves were computed.
	cashAsOfFor := func(snap rpc.TradeProposalSnapshot) time.Time {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.cashAsOf[snap.AsOf.UnixNano()]
	}

	// The daemon's own cycle rebuilds in full and drops the planted row; an
	// attempt it lands in proves nothing and is run again. A rebuild notes its
	// cash rows before it installs its snapshot, so one can install after the
	// count was read, and a preparation then carries its rows instead of the
	// planted ones: an attempt counts only when every snapshot served carries
	// the planted snapshot's cash rows (by the count alone it failed about one
	// run in twelve).
	kept := false
	for range 6 {
		stop, ok := d.synaStop()
		if !ok {
			t.Fatal("no stop row for SYNA")
		}
		before := fullRebuilds()
		e.mu.Lock()
		planted := proposalrow.CloneSnapshot(e.snapshot)
		e.mu.Unlock()
		planted.Proposals = append(planted.Proposals, rpc.TradeProposal{Key: "cash-sweep:planted", Bucket: rpc.TradeProposalBucketCashSweep, State: rpc.TradeProposalStateGenerated, Shadow: true, Details: []string{"planted"}})
		planted.CashSweep = &rpc.TradeProposalCashSweepStatus{Rows: 1, Reason: "planted"}
		e.replaceSnapshot(planted)
		plantedCash := cashAsOfFor(planted)

		var snaps []rpc.TradeProposalSnapshot
		for range 2 {
			res := preview(stop.Key, stop.Revision)
			for _, b := range res.Blockers {
				if b.Code == "proposal_not_found" {
					t.Fatalf("the stop no longer resolves: %+v", res.Blockers)
				}
			}
			snaps = append(snaps, e.Snapshot(false))
		}
		if fullRebuilds() != before || plantedCash.IsZero() || slices.ContainsFunc(snaps, func(snap rpc.TradeProposalSnapshot) bool { return !cashAsOfFor(snap).Equal(plantedCash) }) {
			continue
		}
		for round, snap := range snaps {
			row, ok := cashRowOf(snap)
			if !ok || len(row.Details) != 1 || row.Details[0] != "planted" || snap.CashSweep == nil || snap.CashSweep.Reason != "planted" || snap.Counts.CashSweep != 1 {
				t.Fatalf("round %d: after a stop's preparation the book serves cash row %+v (found %v), status %+v, count %d; want the row the last rebuild served", round, row, ok, snap.CashSweep, snap.Counts.CashSweep)
			}
		}
		firstRow, _ := cashRowOf(snaps[0])
		if row, _ := cashRowOf(snaps[1]); snaps[1].Revision != snaps[0].Revision || row.Revision != firstRow.Revision {
			t.Fatalf("a second preparation moved the book from %s to %s and the cash row from %s to %s", snaps[0].Revision, snaps[1].Revision, firstRow.Revision, row.Revision)
		}
		kept = true
		break
	}
	if !kept {
		t.Fatal("every stop preparation computed the cash rows again; want them kept from the last rebuild")
	}

	res := preview("cash-sweep:planted", "any")
	if _, still := cashRowOf(e.Snapshot(false)); still || len(res.Blockers) != 1 || res.Blockers[0].Code != "proposal_not_found" {
		t.Fatalf("the cash row's own preparation kept the planted row: blockers %+v", res.Blockers)
	}
}
