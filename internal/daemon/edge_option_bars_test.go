// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/decisionreview"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// An option decision with no close on record is a missing horizon. It must
// not hold the publication in backfilling: nothing is left to fetch for it,
// and a console that waits for "current" would show no Edge at all.
func TestOptionWithoutACloseDoesNotKeepEdgeBackfilling(t *testing.T) {
	coverage := edgecore.Coverage{TradeChanges: 2, EligibleChanges: 2, PresentSections: []string{"trades"}, ReasonCounts: map[string]int{edgecore.ReasonMissingHorizon: 2}}
	if state, reason := edgePublicationStatus(map[string]edgecore.Result{"365d": {Coverage: coverage}}, 0); state != rpc.EdgeStateCurrent || reason != "" {
		t.Fatalf("state=%s reason=%s", state, reason)
	}
	quantity, price, multiplier, zero := 1.0, 2.0, 100.0, 0.0
	executed := time.Date(2026, 1, 5, 15, 0, 0, 0, time.UTC)
	statement := flexstmt.Statement{
		AccountID: "U", FromDate: executed.AddDate(0, 0, -30), ToDate: executed.AddDate(0, 0, 20), WhenGenerated: executed.AddDate(0, 0, 21), ManifestVersion: flexstmt.ManifestVersion,
		Trades:    []*flexstmt.Trade{{RecordID: "t1", AccountID: "U", ConID: 9, Symbol: "SYNX 260320C00100000", AssetClass: "OPT", Currency: "EUR", OrderID: "o1", ExecutionID: "e1", ExecutedAt: executed, Side: "BUY", OpenClose: "O", Quantity: &quantity, Price: &price, Multiplier: &multiplier, Commission: &zero, Taxes: &zero, LevelOfDetail: "EXECUTION"}},
		Positions: []flexstmt.OpenPosition{{RecordID: "p1", AccountID: "U", ConID: 9, AssetClass: "OPT", ReportDate: executed.AddDate(0, 0, 20), Quantity: &quantity}},
	}
	for _, section := range flexstmt.CanonicalQueryManifest() {
		statement.Coverage = append(statement.Coverage, flexstmt.SectionCoverage{Key: section.Key, Present: true})
	}
	result, err := edgecore.Analyze(edgecore.Input{AsOf: executed.AddDate(0, 0, 25), WindowDays: 90, BaseCurrency: "EUR", Statements: []flexstmt.Statement{statement}})
	if err != nil {
		t.Fatal(err)
	}
	if result.Coverage.TradeChanges != 1 || result.Coverage.ReasonCounts[edgecore.ReasonMarketDataUnavailable] != 0 {
		t.Fatalf("coverage=%+v", result.Coverage)
	}
	if state, reason := edgePublicationStatus(map[string]edgecore.Result{"365d": result}, 0); state != rpc.EdgeStateCurrent {
		t.Fatalf("an option without a close kept Edge %s (%s)", state, reason)
	}
}

// A live option's closes are asked for by its contract id alone: no symbol,
// so the read cannot settle on the underlying stock's contract, and at most a
// year. A stock keeps its symbol-keyed read. (The first version blanked the
// symbol on the stock read, which refuses before sending; nothing was ever
// requested, and nobody saw it because an option's error is dropped.)
func TestEdgeOptionClosesAreRequestedByExactContract(t *testing.T) {
	var asked []ibkrlib.Contract
	var lookbacks []int
	srv := &Server{
		testSeams: serverTestSeams{
			edgeFetchBarsFn: func(_ context.Context, contract ibkrlib.Contract, lookback int) ([]ibkrlib.HistoricalBar, error) {
				asked = append(asked, contract)
				lookbacks = append(lookbacks, lookback)
				return []ibkrlib.HistoricalBar{{Date: "20260302", Time: time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), Close: 2.4}}, nil
			},
		},
	}
	bars, err := srv.fetchEdgeBars(context.Background(), decisionreview.Contract{ConID: 2, Symbol: "SYNX 260320C00100000", Currency: "USD", Option: true}, decisionreview.FullLookbackDays)
	if err != nil || len(bars) != 1 || bars[0].ConID != 2 || bars[0].Close != 2.4 {
		t.Fatalf("option closes: bars %+v, err %v", bars, err)
	}
	if len(asked) != 1 || asked[0].ConID != 2 || asked[0].SecType != "OPT" || asked[0].Symbol != "" || asked[0].Currency != "USD" {
		t.Fatalf("the option was asked for as %+v, want its contract id, OPT and no symbol", asked)
	}
	if _, err := srv.fetchEdgeBars(context.Background(), decisionreview.Contract{ConID: 1, Symbol: "SYNX", Currency: "USD"}, decisionreview.FullLookbackDays); err != nil {
		t.Fatalf("stock closes: %v", err)
	}
	if len(asked) != 2 || asked[1].SecType != "STK" || asked[1].Symbol != "SYNX" || lookbacks[1] != decisionreview.FullLookbackDays {
		t.Fatalf("the stock was asked for as %+v with lookback %v", asked[1], lookbacks)
	}
}
