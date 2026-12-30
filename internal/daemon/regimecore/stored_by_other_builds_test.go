// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A daemon of this build starts on a store the build before closes-only
// wrote. That build persisted a HYG/SPY snapshot with no hyg_close and
// derived the streak's last value and the decision journal's value and
// depth from hyg_price. Start-up reconcile re-derives both from the
// persisted snapshot and refuses the start on any difference, so this build
// must derive the same content from that snapshot. An install once failed
// exactly here. Synthetic prices only.
func TestRegimeStartsOnAStoreWrittenBeforeClosesOnly(t *testing.T) {
	ny := marketcal.NewYork()
	asOf := time.Date(2026, 3, 18, 11, 0, 0, 0, ny)
	price, average := 41.20, 41.75
	store := openProjectionStore(t)
	snapshot := projectionSnapshot(asOf.UTC(), "before-closes-only")
	snapshot.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{
		Status: rpc.RegimeStatusOK, HYGPrice: new(price), HYG50DMA: new(average), HYGDataType: "live",
		SPYPrice: new(470.0), SPY52WHigh: new(520.0),
		Streak:      &rpc.StreakInfo{Band: "red", Sessions: 9, Since: "2026-03-06"},
		Band:        "red",
		Freshness:   &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh},
		Eligibility: &rpc.RegimeEligibility{Eligible: true, Latched: true},
	}
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	publication := SnapshotPublication{Revision: 7, PublishedAt: asOf.UTC(), Fingerprint: snapshot.Fingerprint}

	// What the previous build stored: the streak's last value is hyg_price.
	stored := StreakEntry{
		LastBand: "red", SinceDate: "2026-03-06", LastSession: "2026-03-18",
		Sessions: 9, LastValue: price, EligibleLatched: true,
	}
	seedStreakProjection(t, store, publication, map[string]StreakEntry{StreakKeyHYGSPY: stored})
	restarted := NewStreakStore()
	if err := restarted.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := restarted.SettleProjectionForTest(t.Context(), nil, snapshot, StreakProjectionPlan{Publication: publication}); err != nil {
		t.Fatalf("start-up reconcile on the previous build's streak: %v", err)
	}
	got, _ := restarted.EntryForTest(StreakKeyHYGSPY)
	if !reflect.DeepEqual(got, stored) {
		t.Fatalf("streak after reconcile %+v, want the stored %+v (sessions and latch carried)", got, stored)
	}

	// The decision journal line is re-rendered byte for byte at start; the
	// previous build wrote hyg_price as the value and its depth below the
	// average.
	row := decisionIndicators(snapshot)[StreakKeyHYGSPY]
	wantDepth := (average - price) / average * 100
	if row.Value == nil || *row.Value != price || row.Depth == nil || *row.Depth != wantDepth {
		t.Fatalf("decision row value %v depth %v, want %v and %v as the previous build wrote", row.Value, row.Depth, price, wantDepth)
	}
}

func laterBuildSnapshot(t *testing.T) (*rpc.RegimeSnapshotResult, SnapshotPublication) {
	t.Helper()
	asOf := time.Date(2026, 3, 18, 15, 0, 0, 0, time.UTC)
	snapshot := projectionSnapshot(asOf, "later-build")
	snapshot.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{
		Status: rpc.RegimeStatusOK, HYGPrice: new(41.20), HYG50DMA: new(41.75), HYGDataType: "live",
		SPYPrice: new(470.0), SPY52WHigh: new(480.0),
		Streak:      &rpc.StreakInfo{Band: "red", Sessions: 9, Since: "2026-03-06"},
		Band:        "red",
		Freshness:   &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh},
		Eligibility: &rpc.RegimeEligibility{Eligible: true, Latched: true},
	}
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot, SnapshotPublication{Revision: 7, PublishedAt: asOf, Fingerprint: snapshot.Fingerprint}
}

func TestStartReplacesAStreakValueALaterBuildMeasuredDifferently(t *testing.T) {
	snapshot, publication := laterBuildSnapshot(t)
	plan := StreakProjectionPlan{Publication: publication}
	// The later build stored the settled close; this build measures the price.
	stored := StreakEntry{
		LastBand: "red", SinceDate: "2026-03-06", LastSession: "2026-03-18",
		Sessions: 9, LastValue: 41.55, EligibleLatched: true,
	}
	store := openProjectionStore(t)
	seedStreakProjection(t, store, publication, map[string]StreakEntry{StreakKeyHYGSPY: stored})

	restarted := NewStreakStore()
	if err := restarted.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := restarted.SettleProjectionForTest(t.Context(), nil, snapshot, plan); err != nil {
		t.Fatalf("start on a later build's streak: %v", err)
	}
	want := stored
	want.LastValue = 41.20
	// The replacement is durable: a second start reads it back unchanged.
	again := NewStreakStore()
	if err := again.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := again.SettleProjectionForTest(t.Context(), nil, snapshot, plan); err != nil {
		t.Fatalf("second start: %v", err)
	}
	got, _ := again.EntryForTest(StreakKeyHYGSPY)
	if got != want {
		t.Fatalf("streak after start %+v, want %+v (only the last value replaced)", got, want)
	}

	// Anything else that differs is still refused: here the stored streak
	// lost the latch the snapshot says it earned.
	unlatched := stored
	unlatched.EligibleLatched = false
	damaged := seedStreakProjection(t, openProjectionStore(t), publication,
		map[string]StreakEntry{StreakKeyHYGSPY: unlatched})
	err := damaged.SettleProjectionForTest(t.Context(), nil, snapshot, plan)
	if err == nil || !strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("stored streak without its latch err=%v, want a content mismatch", err)
	}
}

func TestStartAcceptsADecisionLineALaterBuildRendered(t *testing.T) {
	snapshot, publication := laterBuildSnapshot(t)
	event := func(edit func(*DecisionLine)) (corestore.EventRecord, DecisionLine) {
		line := BuildDecisionLine(publication.PublishedAt, snapshot, publication)
		edit(&line)
		return corestore.EventRecord{
			EventKey:   fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, publication.Revision),
			OccurredAt: publication.PublishedAt,
		}, line
	}
	closeMeasured := func(line *DecisionLine) {
		row := line.Indicators[StreakKeyHYGSPY]
		row.Value = new(41.55)
		line.Indicators[StreakKeyHYGSPY] = row
	}

	record, line := event(func(line *DecisionLine) {
		line.V = decisionLineVersion + 1
		closeMeasured(line)
	})
	if err := validateDecisionProjectionEvent(record, line, snapshot, publication); err != nil {
		t.Fatalf("a later version's line bound to this snapshot: %v", err)
	}

	// A line of this build's own version is still compared byte for byte.
	record, line = event(closeMeasured)
	if err := validateDecisionProjectionEvent(record, line, snapshot, publication); err == nil ||
		!strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("current-version line with another value err=%v, want a content mismatch", err)
	}

	// A later version's line for another snapshot is still refused.
	record, line = event(func(line *DecisionLine) {
		line.V = decisionLineVersion + 1
		line.SnapshotFingerprint.Key = "another-snapshot"
		line.Fingerprint = "another-snapshot"
	})
	if err := validateDecisionProjectionEvent(record, line, snapshot, publication); err == nil ||
		!strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("later-version line of another snapshot err=%v, want a fingerprint mismatch", err)
	}
}

// A decision line a prior build stored under another input-currency policy is
// bound by its publication identity, so an upgrade that changes the policy
// still starts on it.
func TestStartAcceptsADecisionLineOfThePriorCurrencyPolicy(t *testing.T) {
	snapshot, publication := laterBuildSnapshot(t)
	line := BuildDecisionLine(publication.PublishedAt, snapshot, publication)
	line.CurrencyPolicy = "regime-currency-v1"
	record := corestore.EventRecord{
		EventKey:   fmt.Sprintf("%s:snapshot:%020d", DecisionEventType, publication.Revision),
		OccurredAt: publication.PublishedAt,
	}
	if err := validateDecisionProjectionEvent(record, line, snapshot, publication); err != nil {
		t.Fatalf("a v1 line bound to this snapshot: %v", err)
	}
	line.SnapshotFingerprint.Key, line.Fingerprint = "another-snapshot", "another-snapshot"
	if err := validateDecisionProjectionEvent(record, line, snapshot, publication); err == nil {
		t.Fatal("a v1 line of another snapshot was accepted")
	}
}
