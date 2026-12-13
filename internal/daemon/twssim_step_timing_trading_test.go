//go:build trading

package daemon

import (
	"path/filepath"
	"testing"
)

// A refresh a caller asks for writes one decision line that times the
// refresh's parts against the simulated broker: the account and position
// reads, the regime and event reads, and the row generation with the stock
// trails it built.
func TestSimulatedTWSRefreshRecordsStepTimes(t *testing.T) {
	book, _, _ := coverBook(t, 300, 0)
	d, _ := optionDesk(t, book, true)
	dbPath := filepath.Join(t.TempDir(), "daemon.db")
	d.srv.decisions = newDecisionLog(dbPath)
	t.Cleanup(func() { _ = d.srv.decisions.Close() })
	if _, ok := d.synaStop(); !ok {
		t.Fatal("no stop row for SYNA")
	}
	var refreshes []decisionEvent
	for _, ev := range readDecisionLines(t, filepath.Join(filepath.Dir(dbPath), decisionLogFile)) {
		if ev.Event == "proposal.refresh" {
			refreshes = append(refreshes, ev)
		}
	}
	if len(refreshes) != 1 || refreshes[0].Outcome != decisionRefreshed || refreshes[0].IDs != (decisionIDs{}) {
		t.Fatalf("refresh lines = %+v, want one refreshed line naming no row", refreshes)
	}
	requireSteps(t, refreshes[0], stepRefreshAccount, stepRefreshPositions, stepRefreshRegime, stepRefreshGenerate, stepGenerateStockTrails, stepRefreshInstall)
	if _, resolved := refreshes[0].Steps[stepResolve]; resolved {
		t.Fatalf("a plain refresh resolved a row: %+v", refreshes[0].Steps)
	}
}
