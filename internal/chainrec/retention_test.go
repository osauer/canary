package chainrec

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

func TestPruneRunsBeforeRemovesExpiredAndKeepsAppendOnlyTriggers(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "option-chains.db"))
	if err != nil {
		t.Fatalf("open chain store: %v", err)
	}
	defer func() { _ = store.Close() }()

	seedRun := func(sessionDate string) {
		at := time.Date(2026, 1, 15, 20, 45, 0, 0, time.UTC)
		runID, err := store.BeginRun(ctx, RunStart{
			Slot: Slot{
				SessionDate: sessionDate,
				Close:       at.Add(15 * time.Minute),
				ScheduledAt: at,
				Deadline:    at.Add(15 * time.Minute),
			},
			StartedAt: at.Add(time.Second),
			Settings:  Settings{Symbols: []string{"SPY"}},
		})
		if err != nil {
			t.Fatalf("BeginRun %s: %v", sessionDate, err)
		}
		if err := store.RecordSymbol(ctx, runID, SymbolPlan{
			Symbol: "SPY", Source: "policy", Status: "recorded",
			Spot: Spot{Price: 500, Source: "live"}, Planned: 1, DiscoveredAt: at.Add(2 * time.Second),
		}); err != nil {
			t.Fatalf("RecordSymbol %s: %v", sessionDate, err)
		}
		if err := store.RecordRows(ctx, runID, []Row{{
			Symbol: "SPY", TradingClass: "SPY", Expiry: "2026-06-19", Slot: "quarterly", Strike: 500, Right: "C",
			Status: StatusQuoted,
			Bid:    new(10.0), Ask: new(10.5), ObservedAt: at.Add(3 * time.Second),
		}}); err != nil {
			t.Fatalf("RecordRows %s: %v", sessionDate, err)
		}
		if err := store.FinishRun(ctx, runID, Outcome{
			FinishedAt: at.Add(time.Minute), Status: RunComplete, Planned: 1, Attempted: 1, Quoted: 1,
		}); err != nil {
			t.Fatalf("FinishRun %s: %v", sessionDate, err)
		}
	}

	seedRun("2025-11-01")
	seedRun("2026-12-01")

	deleted, err := store.PruneRunsBefore(ctx, "2026-06-01")
	if err != nil {
		t.Fatalf("PruneRunsBefore: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	runs, err := store.Runs(ctx, rpc.ChainsRecordedParams{}, 0)
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	if len(runs) != 1 || runs[0].SessionDate != "2026-12-01" {
		t.Fatalf("unexpected runs after prune: %+v", runs)
	}
	// Second pass with nothing expired must return 0.
	deleted2, err := store.PruneRunsBefore(ctx, "2026-06-01")
	if err != nil || deleted2 != 0 {
		t.Fatalf("second prune = %d err=%v, want 0 nil", deleted2, err)
	}
	// Append-only trigger must still block direct DELETE.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM runs`); err == nil {
		t.Fatal("expected runs_no_delete trigger to remain active after pruning")
	}
}
