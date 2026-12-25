// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

func openProjectionStore(t *testing.T) *corestore.Store {
	t.Helper()
	return openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
}

func projectionSnapshot(at time.Time, label string) *rpc.RegimeSnapshotResult {
	snapshot := &rpc.RegimeSnapshotResult{
		AsOf:             at.UTC(),
		Summary:          rpc.RegimeSummary{Label: label, DominantRisks: []string{"credit", "volatility"}},
		VIXTermStructure: rpc.RegimeVIXTerm{Status: rpc.RegimeStatusOK},
		VolOfVol:         rpc.RegimeVolOfVol{Status: rpc.RegimeStatusOK},
		HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{Status: rpc.RegimeStatusOK},
		CreditSpreads:    rpc.RegimeCreditSpreads{Status: rpc.RegimeStatusOK},
		FundingStress:    rpc.RegimeFundingStress{Status: rpc.RegimeStatusOK},
		USDJPY:           rpc.RegimeUSDJPY{Status: rpc.RegimeStatusOK, Symbol: "USD.JPY"},
		GammaZero: rpc.RegimeGammaZero{
			Status: rpc.RegimeStatusOK,
			Envelope: rpc.GammaZeroSPXResult{Status: "ready", Result: &rpc.GammaZeroComputed{
				Scope: "combined", LegDiagnostics: &rpc.GammaLegDiagnostics{ByUnderlying: map[string]rpc.GammaLegDiagnosticCounts{
					"SPX": {PricedLegs: 10, OpenInterestLegs: 8},
				}},
			}},
		},
		Breadth:        rpc.RegimeBreadth{Status: rpc.RegimeStatusOK},
		WarningDetails: []rpc.RegimeWarning{{Code: "fixture", Scope: "test", Severity: "info", Message: "fixture warning"}},
		SpecDoc:        "https://osauer.dev/canary/docs/internals/regime-dashboard.html",
	}
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

func seedStreakProjection(t *testing.T, store *corestore.Store, publication SnapshotPublication, entries map[string]StreakEntry) *StreakStore {
	t.Helper()
	streaks := NewStreakStore()
	if err := streaks.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := streaks.SeedEntriesAndSavePublicationForTest(t.Context(), entries, publication); err != nil {
		t.Fatalf("seed streak state: %v", err)
	}
	return streaks
}
