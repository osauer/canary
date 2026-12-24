// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func openMarketTestCoreStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod market authority dir: %v", err)
	}
	store, err := corestore.Open(context.Background(), corestore.Options{
		Path: filepath.Join(dir, "daemon.db"),
	})
	if err != nil {
		t.Fatalf("open market authority: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestMarketEventBorrowFeeFailurePersistsAcrossRestartAndSuccessSupersedes(t *testing.T) {
	authority := openMarketTestCoreStore(t)
	failedAt := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	cache := newMarketEventCache(func() time.Time { return failedAt })
	if err := cache.UseCoreStore(authority); err != nil {
		t.Fatalf("UseCoreStore: %v", err)
	}

	var fetchCalls int
	orig := fetchIBKRBorrowFees
	fetchIBKRBorrowFees = func(context.Context, string) (marketEventBorrowFeeEntry, error) {
		fetchCalls++
		return marketEventBorrowFeeEntry{}, newBorrowFeeFetchError(rpc.SourceFailureTimeout, rpc.SourceFailureStageFTPControlConnect, true)
	}
	t.Cleanup(func() { fetchIBKRBorrowFees = orig })

	_, health, err := cache.loadBorrowFees(context.Background())
	if err == nil || fetchCalls != 1 || health.LastFailure == nil {
		t.Fatalf("first failure calls=%d health=%+v err=%v", fetchCalls, health, err)
	}
	if health.LastFailure.Code != rpc.SourceFailureTimeout || health.LastFailure.Stage != rpc.SourceFailureStageFTPControlConnect || !health.LastFailure.Retryable {
		t.Fatalf("typed failure=%+v", health.LastFailure)
	}
	if strings.Contains(strings.Join(health.Notes, " "), "dial tcp") {
		t.Fatalf("raw transport text crossed health boundary: %+v", health.Notes)
	}

	if _, ok, err := authority.LatestObservation(context.Background(), marketEventBorrowFeesScope, marketEventBorrowFeesSource, marketEventBorrowFeesObservationKind); err != nil || ok {
		t.Fatalf("failure observation retained ok=%v err=%v", ok, err)
	}

	within := failedAt.Add(time.Minute)
	restarted := newMarketEventCache(func() time.Time { return within })
	if err := restarted.UseCoreStore(authority); err != nil {
		t.Fatalf("restart UseCoreStore: %v", err)
	}
	_, health, err = restarted.loadBorrowFees(context.Background())
	if err == nil || fetchCalls != 1 || health.RefreshState != rpc.SourceRefreshFetchFailedBackoff || health.LastFailure == nil {
		t.Fatalf("restart backoff calls=%d health=%+v err=%v", fetchCalls, health, err)
	}

	recoveredAt := failedAt.Add(marketEventsBorrowFeeRetryAfter + time.Minute)
	restarted.now = func() time.Time { return recoveredAt }
	fetchIBKRBorrowFees = func(context.Context, string) (marketEventBorrowFeeEntry, error) {
		fetchCalls++
		return marketEventBorrowFeeEntry{
			AsOf: recoveredAt, SourceURL: "ftp://ftp3.interactivebrokers.com/usa.txt",
			Symbols: map[string]marketEventBorrowFeeRecord{"CRWV": {Symbol: "CRWV", FeeRate: 65, Available: 1500}},
		}, nil
	}
	entry, health, err := restarted.loadBorrowFees(context.Background())
	if err != nil || fetchCalls != 2 || len(entry.Symbols) != 1 || health.LastFailure != nil || health.Status != rpc.SourceStatusOK {
		t.Fatalf("recovery calls=%d entry=%+v health=%+v err=%v", fetchCalls, entry, health, err)
	}

	observations, err := authority.ListObservations(context.Background(), corestore.ObservationQuery{
		ScopeKey: marketEventBorrowFeesScope, Source: marketEventBorrowFeesSource, Kind: marketEventBorrowFeesObservationKind,
	})
	if err != nil || len(observations) != 0 {
		t.Fatalf("fetch outcome observations=%d err=%v", len(observations), err)
	}
	doc, ok, err := authority.GetStateDocument(context.Background(), marketEventBorrowFeesScope, marketEventBorrowFeesStateKind)
	if err != nil || !ok {
		t.Fatalf("borrow-fee state ok=%v err=%v", ok, err)
	}
	var state marketEventBorrowFeesState
	if err := stateio.DecodeStrictJSON(doc.JSON, &state); err != nil {
		t.Fatalf("decode recovered state: %v", err)
	}
	if state.Version != marketEventBorrowFeesStateVersion || state.LastAttempt == nil || state.LastAttempt.Outcome != marketEventBorrowFeeOutcomeSuccess || state.LastAttempt.Failure != nil {
		t.Fatalf("success did not supersede failure: %+v", state)
	}

	afterRestart := newMarketEventCache(func() time.Time { return recoveredAt.Add(time.Minute) })
	if err := afterRestart.UseCoreStore(authority); err != nil {
		t.Fatalf("post-recovery restart UseCoreStore: %v", err)
	}
	_, health, err = afterRestart.loadBorrowFees(context.Background())
	if err != nil || fetchCalls != 2 || health.LastFailure != nil || health.Status != rpc.SourceStatusOK {
		t.Fatalf("post-recovery restart calls=%d health=%+v err=%v", fetchCalls, health, err)
	}
}

func TestGammaQualityRankableCombinedSPYSPX(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 2, 15, 0, 0, 0, time.UTC)
	combined := rankableCombinedGammaFixture(now.Add(-10 * time.Minute))

	annotateGammaQuality(combined, now)
	refreshGammaSummaries(combined)

	if got := combined.Quality.Rankability; got != rpc.GammaRankabilityRankable {
		t.Fatalf("rankability = %q, want rankable: %+v", got, combined.Quality)
	}
	row := rpc.RegimeGammaZero{Status: rpc.RegimeStatusOK, Envelope: rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: combined}}
	if got := regimecore.BandForGamma(row); got != "red" {
		t.Fatalf("bandForGamma = %q, want red for rankable short-gamma fixture", got)
	}
}

func TestGammaQualityClosedSessionCachePredatingLastCompletedSessionBlocksRanking(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 3, 11, 55, 0, 0, time.UTC)

	combined := rankableCombinedGammaFixture(now.Add(-25 * time.Hour))

	annotateGammaQuality(combined, now)
	refreshGammaSummaries(combined)

	if got := combined.Quality.Rankability; got != rpc.GammaRankabilityBlocked {
		t.Fatalf("rankability = %q, want blocked for stale closed-session cache: %+v", got, combined.Quality)
	}
	row := rpc.RegimeGammaZero{Status: rpc.RegimeStatusOK, Envelope: rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: combined}}
	if got := regimecore.BandForGamma(row); got != "" {
		t.Fatalf("bandForGamma = %q, want unranked for stale closed-session cache", got)
	}
}

func TestGammaQualityPartialFanoutIsContextOnly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 2, 15, 0, 0, 0, time.UTC)
	spx := rankableGammaFixture(rpc.GammaZeroScopeSPX, now.Add(-5*time.Minute))

	spx.CollectionDiagnostics = []rpc.GammaCollectionDiagnostic{
		{Underlying: "SPX", RequestedLegs: 578},
	}

	annotateGammaQuality(spx, now)

	if got := spx.Quality.Coverage.RequestedLegs; got != 578 {
		t.Fatalf("requested legs = %d, want 578 summed from collection diagnostics", got)
	}
	if got := spx.Quality.Coverage.FanoutCompletePct; got >= gammaContextFanoutPct {
		t.Fatalf("fanout complete = %.1f%%, want below the %.0f%% bar", got, gammaContextFanoutPct)
	}
	if got := spx.Quality.Rankability; got != rpc.GammaRankabilityContextOnly {
		t.Fatalf("rankability = %q, want context_only for a 34.6%% chain: %+v", got, spx.Quality)
	}
}

func rankableCombinedGammaFixture(asOf time.Time) *rpc.GammaZeroComputed {
	return hydrateGammaComputed(combineGammaResults(
		rankableGammaFixture(rpc.GammaZeroScopeSPY, asOf),
		rankableGammaFixture(rpc.GammaZeroScopeSPX, asOf),
	))
}

func rankableGammaFixture(scope string, asOf time.Time) *rpc.GammaZeroComputed {
	label := "SPY"
	spot := 750.0
	if scope == rpc.GammaZeroScopeSPX {
		label = "SPX"
		spot = 7500.0
	}
	return &rpc.GammaZeroComputed{
		Scope:                   scope,
		SpotUnderlying:          spot,
		GammaSign:               "negative",
		GammaTotalAbs:           4_000_000_000,
		GammaTotalAbsConvention: "sign-agnostic",
		TopConcentrationPct:     10,
		TopStrikes: []rpc.StrikeConcentration{{
			Underlying: label,
			Strike:     spot,
			Expiry:     "2026-06-02",
			Right:      "P",
			AbsGEX:     400_000_000,
			OI:         10_000,
		}},
		Expirations:    []string{"2026-06-02", "2026-06-05", "2026-06-19"},
		LegCount:       180,
		PricedLegCount: 200,
		DerivedIVLegs:  10,
		LegDiagnostics: &rpc.GammaLegDiagnostics{Total: rpc.GammaLegDiagnosticCounts{
			PricedLegs:               200,
			OpenInterestObservedLegs: 198,
			OpenInterestLegs:         180,
			GammaPositiveLegs:        200,
			AbsGEXLegs:               180,
		}},
		GammaSign0DTE: "negative",
		LegCount0DTE:  40,
		GammaSign1to7: "negative",
		LegCount1to7:  100,
		GammaSignTerm: "negative",
		LegCountTerm:  40,
		SkewFitQuality: map[string]rpc.SkewFitInfo{
			"20260602": {Points: 100, RSquared: 0.92},
			"20260605": {Points: 100, RSquared: 0.90},
			"20260619": {Points: 100, RSquared: 0.88},
		},
		Params: rpc.GammaZeroParams{
			ExpiryCount:    6,
			StrikeWidthPct: 0.10,
			SweepRangePct:  0.15,
			WorkerCount:    4,
		},
		Source: "test gamma fixture " + label,
		Method: gammaMethodToken,
		AsOf:   asOf,
	}
}

func hygSpyRedSnapshot(at time.Time) *rpc.RegimeSnapshotResult {
	return &rpc.RegimeSnapshotResult{
		AsOf: at,
		HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{
			Status:     rpc.RegimeStatusOK,
			HYGPrice:   new(78.0),
			HYG50DMA:   new(80.0),
			SPYPrice:   new(757.67),
			SPY52WHigh: new(760.40),
			// The band reads the settled closes.
			HYGClose: new(78.0), SPYClose: new(757.67), SPYClose52WHigh: new(760.40),
			HYGQuality: &rpc.Quality{AsOf: at, FreshnessClass: rpc.FreshnessLive, Confidence: rpc.ConfidenceFirm},
		},
	}
}

func hygSpyBlindSnapshot(at time.Time) *rpc.RegimeSnapshotResult {
	return &rpc.RegimeSnapshotResult{
		AsOf: at,
		HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{
			Status:       rpc.RegimeStatusError,
			ErrorMessage: "HYG or SPY spot missing",
		},
	}
}

// A held red that had confirmed before its input went dark keeps that fact
// on the row: never eligible, latched, reason input_unavailable. The
// lifecycle reads it to tell a confirmation the outage hid from a calmer
// market (rpc.regimeLifecycleOutageHidesConfirmation).
func TestRegimeHeldRedKeepsItsConfirmationLatch(t *testing.T) {
	ny := marketcal.NewYork()
	store := regimecore.NewStreakStore(t.TempDir())
	measured := time.Date(2026, 8, 4, 2, 24, 0, 0, ny)
	(&Server{}).populateStreaksWithStore(hygSpyRedSnapshot(measured), store)
	store.Latch(regimecore.StreakKeyHYGSPY)
	if !store.Latched(regimecore.StreakKeyHYGSPY) {
		t.Fatal("fixture: the red streak did not latch")
	}
	policy := (&Server{}).populateStreaksWithStore(hygSpyBlindSnapshot(measured.Add(4*time.Minute)), store)[rpc.RegimeIndicatorHYGSPY]
	e := policy.Eligibility
	if !policy.Held || e == nil || e.Eligible || !e.Latched || !slices.Equal(e.Reasons, []string{rpc.RegimeEligibilityInputUnavailable}) {
		t.Fatalf("held confirmed red: held=%v eligibility=%+v, want not eligible, latched, input_unavailable", policy.Held, e)
	}
	if !store.Latched(regimecore.StreakKeyHYGSPY) {
		t.Fatal("the hold cleared the latch")
	}
}

func TestRegimeBandHeldWhenInputsUnavailable(t *testing.T) {
	ny := marketcal.NewYork()
	store := regimecore.NewStreakStore(t.TempDir())
	measured := time.Date(2026, 8, 4, 2, 24, 0, 0, ny)

	if p := (&Server{}).populateStreaksWithStore(hygSpyRedSnapshot(measured), store)[rpc.RegimeIndicatorHYGSPY]; p.Band != "red" || p.Held {
		t.Fatalf("live pass: band=%q held=%v, want a computed red", p.Band, p.Held)
	}
	latchedBefore := store.Latched(regimecore.StreakKeyHYGSPY)
	sessionsBefore := 0
	if info := store.Get(regimecore.StreakKeyHYGSPY); info != nil {
		sessionsBefore = info.Sessions
	}

	blind := hygSpyBlindSnapshot(measured.Add(4 * time.Minute))
	policy := (&Server{}).populateStreaksWithStore(blind, store)[rpc.RegimeIndicatorHYGSPY]

	if policy.Band != "red" {
		t.Fatalf("band=%q, want the last measured red held", policy.Band)
	}
	if !policy.Held {
		t.Fatal("band must be marked held, or a consumer cannot tell memory from measurement")
	}
	if !policy.HeldAt.Equal(measured) {
		t.Errorf("heldAt=%v, want the time of the last live measurement %v", policy.HeldAt, measured)
	}

	if policy.Eligibility != nil && policy.Eligibility.Eligible {
		t.Errorf("held band carried eligibility %+v — memory must never confirm", policy.Eligibility)
	}
	if policy.Eligibility != nil && !latchedBefore {
		t.Errorf("held band that never confirmed carried eligibility %+v", policy.Eligibility)
	}
	if store.Latched(regimecore.StreakKeyHYGSPY) != latchedBefore {
		t.Errorf("hold changed the eligibility latch (%v -> %v); memory must not advance confirmation state",
			latchedBefore, store.Latched(regimecore.StreakKeyHYGSPY))
	}
	if info := store.Get(regimecore.StreakKeyHYGSPY); info != nil && info.Sessions != sessionsBefore {
		t.Errorf("hold banked a persistence session (%d -> %d); an outage is not evidence of persistence",
			sessionsBefore, info.Sessions)
	}

	regimecore.AnnotateMetadata(blind, map[string]regimecore.RowPolicy{rpc.RegimeIndicatorHYGSPY: policy})
	got := blind.HYGSPYDivergence.BandReason
	if !strings.Contains(got, "held from the last measured reading") {
		t.Errorf("band_reason=%q, want it to disclose the band is held", got)
	}
	if !strings.Contains(got, measured.UTC().Format("2006-01-02 15:04Z")) {
		t.Errorf("band_reason=%q, want it to date the held reading", got)
	}

	if partial := partialRegimeClusters(blind); !slices.Contains(partial, "credit") {
		t.Errorf("partial clusters=%v, want credit still reported while the band is held", partial)
	}
}

func openRegimeSnapshotTestStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatalf("open daemon SQLite authority: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func regimeSnapshotTestNow() time.Time {
	return time.Now().UTC().Add(time.Second)
}

func regimeSnapshotCacheFixture(at time.Time, label string) *rpc.RegimeSnapshotResult {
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

func TestRegimeProjectionReceiptIdentityAndGapRejection(t *testing.T) {
	tests := []struct {
		name            string
		snapshotRevs    int
		receiptRevision int64
		mutateReceipt   func(regimecore.SnapshotPublication) regimecore.SnapshotPublication
		wantErr         string
		wantRevision    int64
	}{
		{name: "first snapshot bootstraps missing receipt", snapshotRevs: 1, wantRevision: 1},
		{name: "exact receipt", snapshotRevs: 3, receiptRevision: 3, wantRevision: 3},
		{name: "one revision crash gap", snapshotRevs: 3, receiptRevision: 2, wantRevision: 3},
		{name: "missing receipt only valid for first snapshot", snapshotRevs: 3, wantErr: "receipt is missing"},
		{name: "gap larger than one", snapshotRevs: 3, receiptRevision: 1, wantErr: "cannot safely recover"},
		{name: "receipt ahead", snapshotRevs: 3, receiptRevision: 4, wantErr: "ahead of snapshot"},
		{
			name:            "same revision different fingerprint",
			snapshotRevs:    3,
			receiptRevision: 3,
			mutateReceipt: func(publication regimecore.SnapshotPublication) regimecore.SnapshotPublication {
				publication.Fingerprint.Key = "sha256:wrong-publication"
				return publication
			},
			wantErr: "cannot safely recover",
		},
		{
			name:            "same revision different publication time",
			snapshotRevs:    3,
			receiptRevision: 3,
			mutateReceipt: func(publication regimecore.SnapshotPublication) regimecore.SnapshotPublication {
				publication.PublishedAt = publication.PublishedAt.Add(-time.Second)
				return publication
			},
			wantErr: "cannot safely recover",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := openRegimeSnapshotTestStore(t)
			snapshot := regimeSnapshotCacheFixture(regimeSnapshotTestNow(), test.name)
			snapshot.Lifecycle.Stage = rpc.LifecycleQuiet
			snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
			cache := projectionRecoveryPersistSnapshot(t, store, snapshot, test.snapshotRevs)
			publication, _, err := cache.Publication()
			if err != nil {
				t.Fatalf("read snapshot publication: %v", err)
			}

			server := &Server{
				coreStore: store,
				logger:    NewLogger(&bytes.Buffer{}, "error"),
				rules: rulesRuntime{
					rulesRegimeStageLoaded: true,
				},
			}
			if test.receiptRevision > 0 {
				receiptPublication := publication
				receiptPublication.Revision = test.receiptRevision
				receiptPublication.PublishedAt = publication.PublishedAt.Add(-time.Duration(publication.Revision-test.receiptRevision) * time.Second)
				projectionRecoverySeedExactProjections(t, server, snapshot, receiptPublication, regimeDecisionEventRecorded)
				if test.mutateReceipt != nil {
					receiptPublication = test.mutateReceipt(receiptPublication)
				}
				if err := server.recordRegimeProjectionReceipt(t.Context(), receiptPublication); err != nil {
					t.Fatalf("seed projection receipt: %v", err)
				}
			}

			err = server.reconcileRegimeSnapshotProjections(t.Context(), cache)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("reconcile error=%v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("reconcile projections: %v", err)
			}
			receipt, ok, err := server.loadRegimeProjectionReceipt(t.Context())
			if err != nil || !ok {
				t.Fatalf("load reconciled receipt: ok=%v err=%v", ok, err)
			}
			if receipt.SnapshotRevision != test.wantRevision ||
				!receipt.SnapshotPublishedAt.Equal(publication.PublishedAt) ||
				receipt.SnapshotFingerprint != publication.Fingerprint {
				t.Fatalf("receipt=%+v, publication=%+v", receipt, publication)
			}
		})
	}
}

func TestRegimeStreakProjectionSurvivesNotDueFreezeAcrossRestart(t *testing.T) {
	ny := marketcal.NewYork()

	asOf := time.Date(2026, 7, 20, 1, 5, 0, 0, ny)
	frozenRatio, movedRatio := 0.8632345293811753, 0.8633766233766235
	prior := regimecore.StreakEntry{
		LastBand: "green", SinceDate: "2026-07-15", LastSession: "2026-07-17",
		Sessions: 3, LastValue: frozenRatio,
	}
	previous := regimecore.SnapshotPublication{
		Revision: 1, PublishedAt: asOf.Add(-time.Hour).UTC(),
		Fingerprint: rpc.Fingerprint{Version: "test", Key: "prior-publication"},
	}

	store := openRegimeSnapshotTestStore(t)
	snapshot := regimeSnapshotCacheFixture(asOf.UTC(), "not-due-freeze")
	snapshot.VIXTermStructure = rpc.RegimeVIXTerm{
		Status: rpc.RegimeStatusStale, Ratio: &movedRatio,
		VIX3MCrossCheck: rpc.VIX3MCrossCheckAgree,
		VIXQuality:      &rpc.Quality{AsOf: asOf, FreshnessClass: rpc.FreshnessFrozen, Confidence: rpc.ConfidenceFirm},
		VIX3MQuality:    &rpc.Quality{AsOf: asOf, FreshnessClass: rpc.FreshnessFrozen, Confidence: rpc.ConfidenceFirm},
	}
	streaks := projectionRecoverySeedStreakStore(t, store, previous, map[string]regimecore.StreakEntry{regimecore.StreakKeyVIXTerm: prior})

	evaluated := streaks.CloneForRegimeEvaluation()
	regimecore.AnnotateMetadata(snapshot, (&Server{}).populateStreaksWithStore(snapshot, evaluated))
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	publication := regimecore.SnapshotPublication{Revision: 2, PublishedAt: asOf.UTC(), Fingerprint: snapshot.Fingerprint}
	plan := regimeProjectionPlan{publication: publication, previous: &previous}

	if class := snapshot.VIXTermStructure.Freshness; class == nil || class.Class != rpc.RegimeFreshnessNotDue {
		t.Fatalf("vix_term freshness=%+v, want not_due", class)
	}
	if snapshot.VIXTermStructure.Streak == nil {
		t.Fatal("vix_term served no streak; the frozen row cannot be reconciled")
	}
	if err := streaks.CommitRegimeEvaluation(t.Context(), evaluated, plan.streakPlan()); err != nil {
		t.Fatalf("commit regime evaluation: %v", err)
	}

	restarted := regimecore.NewStreakStore("")
	if err := restarted.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReconcileRegimeProjection(t.Context(), snapshot, plan.streakPlan()); err != nil {
		t.Fatalf("startup reconcile after a not_due freeze: %v", err)
	}
	got, _ := restarted.EntryForTest(regimecore.StreakKeyVIXTerm)
	if !reflect.DeepEqual(got, prior) {
		t.Fatalf("frozen entry=%+v, want unchanged %+v", got, prior)
	}

	fresh := regimeSnapshotCacheFixture(asOf.UTC(), "fresh-row")
	fresh.VIXTermStructure = rpc.RegimeVIXTerm{
		Status: rpc.RegimeStatusOK, Ratio: &movedRatio,
		Streak: &rpc.StreakInfo{Band: prior.LastBand, Sessions: prior.Sessions, Since: prior.SinceDate},
		Band:   prior.LastBand, Freshness: &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh},
	}
	fresh.Fingerprint = rpc.BuildRegimeFingerprint(fresh)
	freshPublication := regimecore.SnapshotPublication{Revision: 2, PublishedAt: asOf.UTC(), Fingerprint: fresh.Fingerprint}
	stale := projectionRecoverySeedStreakStore(t, openRegimeSnapshotTestStore(t), freshPublication,
		map[string]regimecore.StreakEntry{regimecore.StreakKeyVIXTerm: prior})
	// A fresh row never keeps the frozen value: start replaces a stored
	// value it measures differently and leaves the rest of the streak alone.
	if err := stale.ReconcileRegimeProjection(t.Context(), fresh, (regimeProjectionPlan{publication: freshPublication}).streakPlan()); err != nil {
		t.Fatalf("fresh row with a stale stored value: %v", err)
	}
	replaced, _ := stale.EntryForTest(regimecore.StreakKeyVIXTerm)
	want := prior
	want.LastValue = movedRatio
	if !reflect.DeepEqual(replaced, want) {
		t.Fatalf("fresh row entry=%+v, want %+v (the measured value, nothing else changed)", replaced, want)
	}
}

func projectionRecoveryPersistSnapshot(t *testing.T, store *corestore.Store, snapshot *rpc.RegimeSnapshotResult, revisions int) *regimecore.SnapshotCache {
	t.Helper()
	raw, _, err := regimecore.EncodeSnapshotDocument(snapshot)
	if err != nil {
		t.Fatalf("encode snapshot: %v", err)
	}
	var saved corestore.StateDocument
	for revision := range revisions {
		saved, err = store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: regimecore.SnapshotStateKind,
			ExpectedRevision: int64(revision), JSON: raw,
		})
		if err != nil {
			t.Fatalf("persist snapshot revision %d: %v", revision+1, err)
		}
	}
	daemonContext, cancelDaemon := context.WithCancel(context.Background())
	t.Cleanup(cancelDaemon)
	cache, err := regimecore.LoadSnapshotCache(t.Context(), daemonContext, store, regimecore.SnapshotCacheOptions{
		FreshFor: time.Minute, RefreshTimeout: time.Second, FailureRetryAfter: time.Minute,
		Now: func() time.Time { return saved.UpdatedAt.Add(time.Second) },
	})
	if err != nil {
		t.Fatalf("load snapshot cache: %v", err)
	}
	return cache
}

func projectionRecoverySeedStreakStore(t *testing.T, store *corestore.Store, publication regimecore.SnapshotPublication, entries map[string]regimecore.StreakEntry) *regimecore.StreakStore {
	t.Helper()
	streaks := regimecore.NewStreakStore("")
	if err := streaks.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := streaks.SeedEntriesAndSavePublicationForTest(t.Context(), entries, publication); err != nil {
		t.Fatalf("seed streak state: %v", err)
	}
	return streaks
}

func projectionRecoverySeedExactProjections(t *testing.T, server *Server, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication, decisionEvent string) {
	t.Helper()
	streaks := regimecore.NewStreakStore("")
	if err := streaks.UseCoreStore(server.coreStore); err != nil {
		t.Fatal(err)
	}
	if err := streaks.SeedEntriesAndSavePublicationForTest(t.Context(), nil, publication); err != nil {
		t.Fatalf("seed exact streak projection: %v", err)
	}
	server.regime.streaks = streaks

	projectionRecoverySeedRuleProjection(t, server.coreStore, snapshot, publication)
	server.regime.regimeDecisions = &regimeDecisionJournal{core: server.coreStore}
	if decisionEvent == regimeDecisionEventRecorded {
		if err := server.regime.regimeDecisions.appendPublicationContext(t.Context(), publication.PublishedAt, snapshot, publication); err != nil {
			t.Fatalf("seed exact decision event: %v", err)
		}
	}
	if err := server.persistRegimeDecisionProjectionState(t.Context(), corestore.StateDocument{}, false, publication, decisionEvent); err != nil {
		t.Fatalf("seed exact decision projection marker: %v", err)
	}
}

func projectionRecoverySeedRuleProjection(t *testing.T, store *corestore.Store, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) {
	t.Helper()
	ruleBase := rulesRegimeStageState{Version: rulesRegimeStageStateVer}
	if publication.Revision > 1 {
		ruleBase = rulesRegimeStageState{
			Version: rulesRegimeStageStateVer, Bucket: risk.RegimeBucketCalm,
			Stage: rpc.LifecycleQuiet, AsOf: publication.PublishedAt.Add(-time.Second),
			publication: regimecore.SnapshotPublication{
				Revision: publication.Revision - 1, PublishedAt: publication.PublishedAt.Add(-time.Second),
				Fingerprint: publication.Fingerprint,
			},
		}
	}
	ruleState := projectedRulesRegimeStageState(ruleBase, snapshot, publication)
	raw, err := json.Marshal(ruleState)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindRulesRegimeStage, JSON: raw,
	}); err != nil {
		t.Fatalf("seed exact rule-stage projection: %v", err)
	}
}

func TestRegimeSnapshotDataQualityCombinesGammaAndRegime(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.May, 30, 12, 0, 0, 0, time.UTC)
	res := &rpc.RegimeSnapshotResult{
		AsOf: now,
		VIXTermStructure: rpc.RegimeVIXTerm{
			Status: rpc.RegimeStatusStale,
		},
		VolOfVol: rpc.RegimeVolOfVol{
			Status: rpc.RegimeStatusOK,
		},
		HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{
			Status: rpc.RegimeStatusOK,
		},
		CreditSpreads: rpc.RegimeCreditSpreads{
			Status: rpc.RegimeStatusOK,
		},
		FundingStress: rpc.RegimeFundingStress{
			Status: rpc.RegimeStatusOK,
		},
		USDJPY: rpc.RegimeUSDJPY{
			Status: rpc.RegimeStatusOK,
		},
		GammaZero: rpc.RegimeGammaZero{
			Status: rpc.RegimeStatusOK,
			Envelope: rpc.GammaZeroSPXResult{
				Status: rpc.GammaZeroStatusReady,
				Result: &rpc.GammaZeroComputed{
					AsOf:    now,
					Summary: &rpc.GammaZeroSummary{Confidence: "degraded"},
					WarningDetails: []rpc.GammaWarningDetail{{
						Code: "spx_unavailable:354",
					}},
				},
			},
		},
		Breadth: rpc.RegimeBreadth{
			Status: rpc.RegimeStatusOK,
		},
	}

	got := regimeSnapshotDataQuality(res)
	if len(got) != 2 {
		t.Fatalf("regimeSnapshotDataQuality len=%d, want 2: %+v", len(got), got)
	}
	if got[0].Surface != "gamma" || got[0].Summary != "degraded: SPX excluded" {
		t.Fatalf("first quality = %+v, want gamma degraded", got[0])
	}
	if got[1].Surface != "regime" || got[1].Summary != "stale: vol" {
		t.Fatalf("second quality = %+v, want regime stale vol", got[1])
	}
}

type stressAuthorityTestReader struct {
	at            time.Time
	accountResult *rpc.AccountResult
	positionsBook *rpc.PositionsResult
	regimeResult  *rpc.RegimeSnapshotResult
	eventsResult  *rpc.MarketEventsResult
	eventSymbols  []string
}

func (r *stressAuthorityTestReader) ready() bool { return true }

func (r *stressAuthorityTestReader) account(context.Context) (*rpc.AccountResult, error) {
	return r.accountResult, nil
}

func (r *stressAuthorityTestReader) positions(context.Context) (*rpc.PositionsResult, error) {
	return r.positionsBook, nil
}

func (r *stressAuthorityTestReader) regime(context.Context) (*rpc.RegimeSnapshotResult, error) {
	return r.regimeResult, nil
}

func (r *stressAuthorityTestReader) marketEvents(_ context.Context, symbols []string) (*rpc.MarketEventsResult, error) {
	r.eventSymbols = slices.Clone(symbols)
	return r.eventsResult, nil
}

func (r *stressAuthorityTestReader) now() time.Time { return r.at }

func TestStressEvaluationTickRejectsRestampedCachedAccountFallback(t *testing.T) {
	now := time.Date(2026, 7, 22, 14, 0, 0, 0, time.UTC)
	account := stressAuthorityTestAccount(now)

	account.GrossPositionValue = 200_000

	account.AsOf = accountResultAuthorityAsOf(accountSummaryAuthority{
		Provenance: broker.ProvenanceCachedFallback,
		AsOf:       now,
	}, now)
	positions := &rpc.PositionsResult{
		AsOf:      positionsResultAuthorityAsOf(stressAuthorityTestScope(), stressAuthorityCurrentPortfolioHealth(now), now),
		Stocks:    []rpc.PositionView{},
		Options:   []rpc.PositionView{},
		Portfolio: &rpc.PositionsPortfolio{},
	}
	reader := &stressAuthorityTestReader{
		at: now, accountResult: account, positionsBook: positions,
		regimeResult: stressAuthorityHealthyRegime(now),
		eventsResult: stressAuthorityHealthyMarketEvents(now),
	}

	line := runStressAuthorityTick(t, reader)
	if !line.SourceAsOf.Account.IsZero() {
		t.Fatalf("cached account fallback source_as_of = %s, want unavailable", line.SourceAsOf.Account)
	}
	if line.InputHealth != "degraded" || line.Action != "confirm_inputs" || line.PortfolioFit != "unknown" {
		t.Fatalf("cached account fallback decision = %s/%s fit=%s, want degraded/confirm_inputs/unknown", line.InputHealth, line.Action, line.PortfolioFit)
	}
	if line.PortfolioAlertRelevant == nil || !*line.PortfolioAlertRelevant {
		t.Fatalf("cached account fallback was treated as a clean irrelevant book: %+v", line.PortfolioAlertRelevant)
	}
}

func runStressAuthorityTick(t *testing.T, reader *stressAuthorityTestReader) stressDecisionLine {
	t.Helper()
	server := &Server{
		logger: NewLogger(&bytes.Buffer{}, "error"),
		testSeams: serverTestSeams{
			stressEvaluationSourceReaderForTest: reader,
		},
		regime: regimeRuntime{
			stressDecisions: &stressDecisionJournal{path: filepath.Join(t.TempDir(), "canary-decisions.jsonl")},
		},
	}
	if !server.stressEvaluationTick(t.Context()) {
		t.Fatal("stress evaluation tick did not publish")
	}
	raw, err := os.ReadFile(server.regime.stressDecisions.path)
	if err != nil {
		t.Fatalf("read stress decision: %v", err)
	}
	var line stressDecisionLine
	if err := json.Unmarshal(bytes.TrimSpace(raw), &line); err != nil {
		t.Fatalf("decode stress decision: %v", err)
	}
	return line
}

func stressAuthorityTestScope() stateio.BrokerScope {
	return stateio.BrokerScope{Account: "DU123", Mode: rpc.AccountModePaper}
}

func stressAuthorityCurrentPortfolioHealth(now time.Time) ibkrlib.PortfolioStreamHealth {
	return ibkrlib.PortfolioStreamHealth{Account: "DU123", InitialCompletedAt: now.Add(-time.Minute)}
}

func stressAuthorityTestAccount(now time.Time) *rpc.AccountResult {
	dailyPnL := 0.0
	return &rpc.AccountResult{
		AccountID: "DU123", BaseCurrency: "USD", NetLiquidation: 100_000,
		DailyPnL: &dailyPnL, AsOf: now,
	}
}

func stressAuthorityHealthyRegime(now time.Time) *rpc.RegimeSnapshotResult {
	green := rpc.RegimeIndicatorMeta{Band: "green"}
	return &rpc.RegimeSnapshotResult{
		AsOf:             now,
		Composite:        rpc.RegimeComposite{ClusterGreenCount: 6, ClusterRankedCount: 6},
		VIXTermStructure: rpc.RegimeVIXTerm{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		VolOfVol:         rpc.RegimeVolOfVol{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		HYGSPYDivergence: rpc.RegimeHYGSPYDivergence{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		CreditSpreads:    rpc.RegimeCreditSpreads{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		FundingStress:    rpc.RegimeFundingStress{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		USDJPY:           rpc.RegimeUSDJPY{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
		GammaZero: rpc.RegimeGammaZero{
			RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK,
			Envelope: rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: &rpc.GammaZeroComputed{
				Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityRankable},
			}},
		},
		Breadth: rpc.RegimeBreadth{RegimeIndicatorMeta: green, Status: rpc.RegimeStatusOK},
	}
}

func stressAuthorityHealthyMarketEvents(now time.Time, symbols ...string) *rpc.MarketEventsResult {
	return &rpc.MarketEventsResult{
		Kind: rpc.MarketEventsKind, SchemaVersion: rpc.MarketEventsSchemaVersion,
		AsOf: now, Symbols: slices.Clone(symbols), BySymbol: map[string][]rpc.MarketEventFlag{},
		SourceHealth: []rpc.SourceHealth{
			{Source: "reg_sho_threshold", Status: rpc.SourceStatusOK, AsOf: now, MaxAgeSeconds: 3600},
			{Source: "trading_halts", Status: rpc.SourceStatusOK, AsOf: now, MaxAgeSeconds: 3600},
		},
	}
}

// IBKR's file carries its own time and can lag. A file already old when it
// arrives is not asked for again by every reader: the next download waits as
// after a failure, across a restart too, and the fees stay as old as they are.
// A file that arrived fresh is asked for again as soon as it ages.
func TestBorrowFeeFileOldOnArrivalIsNotDownloadedByEveryReader(t *testing.T) {
	open := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	orig := fetchIBKRBorrowFees
	t.Cleanup(func() { fetchIBKRBorrowFees = orig })
	for _, tc := range []struct {
		name  string
		lag   time.Duration // how old the file is when it arrives
		again time.Duration // when the next download is due after it
	}{
		{"old on arrival", marketEventsBorrowFeeFreshFor + 5*time.Minute, marketEventsBorrowFeeRetryAfter},
		{"stamped in the future", -time.Hour, marketEventsBorrowFeeRetryAfter},
		{"fresh on arrival", 10 * time.Minute, marketEventsBorrowFeeFreshFor - 10*time.Minute + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := openMarketTestCoreStore(t)
			now, downloads := open, 0
			fetchIBKRBorrowFees = func(context.Context, string) (marketEventBorrowFeeEntry, error) {
				downloads++
				return marketEventBorrowFeeEntry{AsOf: now.Add(-tc.lag), SourceURL: "ftp://ftp3.interactivebrokers.com/usa.txt",
					Symbols: map[string]marketEventBorrowFeeRecord{"SYNA": {Symbol: "SYNA", FeeRate: 65, Available: 1500}}}, nil
			}
			cache := newMarketEventCache(func() time.Time { return now })
			if err := cache.UseCoreStore(authority); err != nil {
				t.Fatal(err)
			}
			_, first, err := cache.loadBorrowFees(t.Context())
			if err != nil || downloads != 1 {
				t.Fatalf("first read: %d downloads, %v", downloads, err)
			}
			for elapsed := 20 * time.Second; elapsed < tc.again; elapsed += 20 * time.Second {
				now = open.Add(elapsed)
				if elapsed == 2*time.Minute {
					cache = newMarketEventCache(func() time.Time { return now })
					if err := cache.UseCoreStore(authority); err != nil {
						t.Fatal(err)
					}
				}
				entry, health, err := cache.loadBorrowFees(t.Context())
				if err != nil || downloads != 1 || len(entry.Symbols) != 1 {
					t.Fatalf("%s later: %d downloads, %d symbols, %v; want the first file still served", elapsed, downloads, len(entry.Symbols), err)
				}
				if health.Status != first.Status || borrowFeeFTPPolicyUsable(health) != borrowFeeFTPPolicyUsable(first) {
					t.Fatalf("%s later: %+v, want it judged as on arrival (%+v)", elapsed, health, first)
				}
			}
			now = open.Add(tc.again)
			if _, _, err := cache.loadBorrowFees(t.Context()); err != nil || downloads != 2 {
				t.Fatalf("after %s: %d downloads, %v; want the second", tc.again, downloads, err)
			}
		})
	}
}
