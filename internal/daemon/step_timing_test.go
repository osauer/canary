package daemon

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

// knownSteps is every step name a decision line may carry.
var knownSteps = map[string]bool{
	stepResolve: true, stepRefreshAccount: true, stepRefreshPositions: true, stepRefreshRegime: true, stepRefreshEvents: true,
	stepRefreshGenerate: true, stepRefreshSweep: true, stepRefreshLeveling: true, stepRefreshInstall: true,
	stepGenerateRisk: true, stepGenerateBudget: true, stepGenerateMandate: true, stepGenerateCore: true,
	stepGenerateStockTrails: true, stepGenerateOptionBook: true, stepGenerateOptionQuotes: true,
	stepContract: true, stepPosition: true, stepQuote: true, stepNotional: true, stepExitInventory: true, stepLimits: true,
	stepCover: true, stepDeltaEvidence: true, stepMandatePremium: true, stepWhatIf: true, stepPermission: true, stepAdd: true,
	stepAttachedStop: true, stepPostChecks: true, stepRetain: true, stepStore: true,
}

// requireSteps fails unless ev times every wanted step and carries nothing
// but fixed step names and non-negative times.
func requireSteps(t *testing.T, ev decisionEvent, want ...string) {
	t.Helper()
	for _, name := range want {
		if _, ok := ev.Steps[name]; !ok {
			t.Fatalf("%s carries no %q step: %+v", ev.Event, name, ev.Steps)
		}
	}
	for name, ms := range ev.Steps {
		if !knownSteps[name] || ms < 0 {
			t.Fatalf("%s step %q = %d: a step is a fixed name and a time", ev.Event, name, ms)
		}
	}
}

// Steps are collected only where a preparation asked for them: a call with
// no collector records nothing, a repeated step adds up, and a nested
// preparation adds to its caller's record.
func TestStepTimesCollectOnlyWhereAsked(t *testing.T) {
	timeStep(t.Context(), stepQuote)() // no collector: nothing to record, nothing to break
	if got := (*stepTimes)(nil).snapshot(); got != nil {
		t.Fatalf("no collector snapshot = %v, want nil", got)
	}
	ctx, steps := withStepTimes(t.Context())
	if got := steps.snapshot(); got != nil {
		t.Fatalf("empty snapshot = %v, want nil so the line omits the field", got)
	}
	for range 2 {
		done := timeStep(ctx, stepQuote)
		time.Sleep(3 * time.Millisecond)
		done()
	}
	nested, same := withStepTimes(ctx)
	timeStep(nested, stepWhatIf)()
	got := steps.snapshot()
	if same != steps || len(got) != 2 || got[stepQuote] < 4 {
		t.Fatalf("steps = %v (shared collector %v), want quote summed over two runs and what_if", got, same == steps)
	}
	if _, ok := got[stepWhatIf]; !ok {
		t.Fatalf("steps = %v, want the nested what_if step", got)
	}
}

// A preparation's decision line says where its time went: the proposal
// revalidation and each broker read the preview reached.
func TestPrepareDecisionCarriesStepTimes(t *testing.T) {
	dir := t.TempDir()
	srv, quotes := readinessPreviewServer(t, dir, utc(2026, 9, 28, 14, 0))
	dbPath := testOrderAuthorityPath(filepath.Join(dir, "order-journal.jsonl"))
	srv.decisions = newDecisionLog(dbPath)
	t.Cleanup(func() { _ = srv.decisions.Close() })
	if err := initializeCleanProposalOpportunityAuthority(t.Context(), srv.coreStore); err != nil {
		t.Fatal(err)
	}
	prop := readinessRow(rpc.TradeProposalBucketBudgetReduction)
	engine := &proposalEngine{server: srv, now: srv.now, store: &proposalStore{},
		resolve: func(context.Context, string, string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
			return prop, nil, nil
		}}
	if _, _, err := engine.store.bindCore(t.Context(), srv.coreStore); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Prepare(t.Context(), rpc.TradeProposalPreviewParams{Key: prop.Key, Revision: prop.Revision}); err != nil {
		t.Fatal(err)
	}
	if quotes.Load() == 0 {
		t.Fatal("the open-market prepare never reached its quote")
	}
	lines := readDecisionLines(t, filepath.Join(filepath.Dir(dbPath), decisionLogFile))
	if len(lines) != 1 || lines[0].Event != "proposal.prepare" {
		t.Fatalf("decision lines = %+v, want one proposal.prepare", lines)
	}
	requireSteps(t, lines[0], stepResolve, stepContract, stepPosition, stepQuote)
}

// A row's queue preparation writes its line with the same step record, and
// a refusal before any step carries none.
func TestQueuePrepareDecisionCarriesStepTimes(t *testing.T) {
	rig := newQueueTestRig(t)
	dbPath := filepath.Join(t.TempDir(), "daemon.db")
	rig.server.decisions = newDecisionLog(dbPath)
	t.Cleanup(func() { _ = rig.server.decisions.Close() })
	prop := rig.trimProposal(10)
	res := rig.queuePrepare(prop, rig.install(prop))
	if _, err := rig.engine.QueuePrepare(t.Context(), rpc.TradeProposalQueuePrepareParams{Key: prop.Key, Revision: prop.Revision, Quantity: -1}); err == nil {
		t.Fatal("a negative quantity was not refused")
	}
	path := filepath.Join(filepath.Dir(dbPath), decisionLogFile)
	lines := readDecisionLines(t, path)
	if len(lines) != 2 || lines[0].Event != "proposal.queue_prepare" || lines[0].Outcome != decisionQueued || lines[0].IDs.Queue != res.Queue.Terms.QueueID ||
		lines[1].Event != "proposal.queue_prepare" || lines[1].Outcome != decisionRefused || lines[1].Steps != nil {
		t.Fatalf("decision lines = %+v, want one queued and one refused with no steps", lines)
	}
	requireSteps(t, lines[0], stepResolve, stepStore)
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte(res.QueuedRef)) {
		t.Fatalf("decision log carries the private reference (err %v)", err)
	}
}
