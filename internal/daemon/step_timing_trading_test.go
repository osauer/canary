//go:build trading

package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/osauer/canary/v3/internal/rpc"
)

// The owner's own queue preparation used to write no decision line. It
// writes proposal.queue_prepare now, timed step by step, and the line names
// the queue as queue_arm does: never the private reference or the account.
func TestOwnerQueuePrepareRecordsDecisionWithStepTimes(t *testing.T) {
	rig, _ := newQueueTradingRig(t)
	dbPath := filepath.Join(t.TempDir(), "daemon.db")
	rig.server.decisions = newDecisionLog(dbPath)
	t.Cleanup(func() { _ = rig.server.decisions.Close() })
	q := prepareOwnerTrim(t, rig, 2, 24.99)
	path := filepath.Join(filepath.Dir(dbPath), decisionLogFile)
	lines := readDecisionLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("decision lines = %+v, want one", lines)
	}
	ev := lines[0]
	if ev.Event != "proposal.queue_prepare" || ev.Outcome != decisionQueued || ev.IDs.Queue != q.Queue.Terms.QueueID ||
		ev.IDs.Key != q.Queue.Terms.Key || ev.Bucket != rpc.TradeProposalBucketRiskReduction {
		t.Fatalf("decision line = %+v", ev)
	}
	requireSteps(t, ev, stepResolve, stepContract, stepPosition, stepStore)
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte(q.QueuedRef)) || bytes.Contains(raw, []byte(rig.engine.currentScope().Account)) {
		t.Fatalf("decision log carries the private reference or the account (err %v)", err)
	}
}
