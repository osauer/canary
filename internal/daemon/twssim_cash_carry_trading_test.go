//go:build trading

package daemon

import (
	"testing"

	"github.com/osauer/canary/v3/internal/rpc"
)

// Preparing a stop leaves the book's cash row as the last rebuild served it,
// preparation after preparation, and does not start a new sweep revision;
// preparing the cash row itself rebuilds it, and so does a plain refresh.
// The cash row here is planted in the served book: the simulated desk's
// policy sweeps nothing, so a rebuild that computes the cash rows drops it.
func TestSimulatedTWSPreparationKeepsTheBooksCashRows(t *testing.T) {
	book, _, _ := coverBook(t, 300, 0)
	d, _ := optionDesk(t, book, true)
	stop, ok := d.synaStop()
	if !ok {
		t.Fatal("no stop row for SYNA")
	}
	e := d.srv.tradeProposals
	e.mu.Lock()
	planted := cloneProposalSnapshot(e.snapshot)
	e.mu.Unlock()
	planted.Proposals = append(planted.Proposals, rpc.TradeProposal{Key: "cash-sweep:planted", Bucket: rpc.TradeProposalBucketCashSweep, State: rpc.TradeProposalStateGenerated, Shadow: true, Details: []string{"planted"}})
	planted.CashSweep = &rpc.TradeProposalCashSweepStatus{Rows: 1, Reason: "planted"}
	e.replaceSnapshot(planted)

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

	var first rpc.TradeProposalSnapshot
	for round := range 2 {
		res := preview(stop.Key, stop.Revision)
		for _, b := range res.Blockers {
			if b.Code == "stale_revision" || b.Code == "proposal_not_found" {
				t.Fatalf("round %d: the stop no longer resolves: %+v", round, res.Blockers)
			}
		}
		snap := e.Snapshot(false)
		row, ok := cashRowOf(snap)
		if !ok || len(row.Details) != 1 || row.Details[0] != "planted" || snap.CashSweep == nil || snap.CashSweep.Reason != "planted" || snap.Counts.CashSweep != 1 {
			t.Fatalf("round %d: after a stop's preparation the book serves cash row %+v (found %v), status %+v, count %d; want the row the last rebuild served", round, row, ok, snap.CashSweep, snap.Counts.CashSweep)
		}
		if round == 0 {
			first = snap
			continue
		}
		if firstRow, _ := cashRowOf(first); snap.Revision != first.Revision || row.Revision != firstRow.Revision {
			t.Fatalf("a second preparation moved the book from %s to %s and the cash row from %s to %s", first.Revision, snap.Revision, firstRow.Revision, row.Revision)
		}
	}

	row, _ := cashRowOf(e.Snapshot(false))
	res := preview(row.Key, row.Revision)
	if _, still := cashRowOf(e.Snapshot(false)); still || len(res.Blockers) != 1 || res.Blockers[0].Code != "proposal_not_found" {
		t.Fatalf("the cash row's own preparation kept the planted row: blockers %+v", res.Blockers)
	}
}
