// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// publicationServer is a server on the acceptance statements whose broker
// answers every history request from closes, at a clock the test sets.
func publicationServer(t *testing.T, now *time.Time) (s *Server, closes map[int64]float64) {
	t.Helper()
	const account = "UEDGEFIXTURE"
	store, _, _ := projectEdgeAcceptanceFixture(t, "edge-acceptance-365.xml", account, *now)
	port := 4001
	closes = map[int64]float64{}
	bars := func(conid int64) []ibkrlib.HistoricalBar {
		out := []ibkrlib.HistoricalBar{}
		for i := range 400 {
			day := now.AddDate(0, 0, i-400)
			out = append(out, ibkrlib.HistoricalBar{Date: day.Format("20060102"), Close: 100 + closes[conid] + float64(i%17)})
		}
		return out
	}
	s = &Server{
		cfg:       &config.Resolved{Gateway: config.Gateway{Account: account, Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "424242"}},
		coreStore: store, now: func() time.Time { return *now },
		testSeams: serverTestSeams{
			edgeFetchBarsFn: func(_ context.Context, contract ibkrlib.Contract, _ int) ([]ibkrlib.HistoricalBar, error) {
				return bars(int64(contract.ConID)), nil
			},
			edgeFetchMarketBarsFn: func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error) { return bars(0), nil },
		},
	}
	schema, err := s.latestReportingSchemaFingerprint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveEdgeFlexAcquisition(t.Context(), edgeFlexAcquisition{
		ScopeFingerprint: edgeScopeFingerprint(s.currentBrokerStateScope()), QueryFingerprint: flexstatements.QueryFingerprint("424242"),
		SchemaFingerprint: schema, SchemaBasis: edgeFlexSchemaBasis, LastFullRevalidation: *now,
	}); err != nil {
		t.Fatal(err)
	}
	return s, closes
}

// checkPublicationSaves runs pass over the same evidence and then over a
// changed one. It counts the saves of kind and reads, at each, the time the
// reader is shown.
func checkPublicationSaves(t *testing.T, s *Server, now *time.Time, kind string, pass func(), change func(), shown func() time.Time, storedTime func(raw []byte) time.Time) {
	t.Helper()
	stored := func() (int64, time.Time) {
		t.Helper()
		doc, ok, err := s.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, kind)
		if err != nil || !ok {
			t.Fatalf("stored %s: ok=%v err=%v", kind, ok, err)
		}
		return doc.Revision, storedTime(doc.JSON)
	}
	pass()
	first, _ := stored()
	for range 3 {
		*now = now.Add(2 * time.Hour)
		pass()
		if got := shown(); !got.Equal(*now) {
			t.Fatalf("a pass at %s that found the same is shown as of %s", *now, got)
		}
	}
	if revision, _ := stored(); revision != first {
		t.Fatalf("three passes that found the same saved %s %d times", kind, revision-first)
	}
	change()
	*now = now.Add(time.Hour)
	pass()
	revision, at := stored()
	if revision != first+1 || !at.Equal(*now) {
		t.Fatalf("a changed figure left %s at revision %d of %s, want %d of %s", kind, revision, at, first+1, *now)
	}
	*now = now.Add(time.Hour)
	pass()
	if err := s.coreStore.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, at := stored(); !at.Equal(*now) {
		t.Fatalf("the stop left %s as of %s, want %s", kind, at, *now)
	}
	if got := shown(); !got.Equal(*now) {
		t.Fatalf("after the stop's save the reader is shown %s, want %s", got, *now)
	}
}

// A pass over the same statements and closes finds the same scores. It does
// not save them again, and the reader still sees when they were last made.
func TestScorecardPassThatFindsTheSameIsNotSaved(t *testing.T) {
	now := time.Date(2026, time.August, 24, 8, 0, 0, 0, time.UTC)
	s, _ := publicationServer(t, &now)
	checkPublicationSaves(t, s, &now, scorecardPublicationStateKind,
		func() {
			if err := s.rebuildScorecard(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		func() {
			cache, err := s.loadScorecardBarCache(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			cache.Market.Bars = slices.Clone(cache.Market.Bars[1:])
			if err := s.saveScorecardBarCache(t.Context(), cache); err != nil {
				t.Fatal(err)
			}
		},
		func() time.Time {
			result, err := s.handleScorecardRead(t.Context(), &rpc.Request{Params: []byte(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Decisions) == 0 {
				t.Fatalf("the scorecard read shows no decision: state %s, reason %s", result.State, result.Reason)
			}
			return result.AsOf
		},
		func(raw []byte) time.Time {
			var p scorecardPublication
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			return p.Result.AsOf
		})
}

// A rebuild on the same statements, closes and protection finds the same
// review. It does not save it again, and the reader still sees when the
// protection beside the trades was last read.
func TestEdgeRebuildThatFindsTheSameIsNotSaved(t *testing.T) {
	now := time.Date(2026, time.August, 24, 8, 0, 0, 0, time.UTC)
	s, closes := publicationServer(t, &now)
	checkPublicationSaves(t, s, &now, edgePublicationStateKind,
		func() {
			if err := s.rebuildEdgePublication(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		func() {
			closes[1001] = 7 // the broker corrects one contract's closes
			now = now.Add(18 * time.Hour)
		},
		func() time.Time {
			result, err := s.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: []byte(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			if result.Coverage.TradeChanges == 0 {
				t.Fatalf("the Edge read shows no trade: state %s, reason %s", result.State, result.Reason)
			}
			return result.ProtectionAsOf
		},
		func(raw []byte) time.Time {
			var p edgePublication
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			return p.LocalContextAsOf
		})
}

// A new statement makes a new review, which is saved once. While its closes are
// read a reader still gets the review before, and is told that the evidence has
// changed, as after a stop in the middle.
func TestEdgeRebuildOnANewStatementIsSavedOnce(t *testing.T) {
	now := time.Date(2026, time.August, 24, 8, 0, 0, 0, time.UTC)
	s, closes := publicationServer(t, &now)
	if err := s.rebuildEdgePublication(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The stored review is of other statements than those in force.
	older, ok, err := s.loadEdgePublication(t.Context())
	if err != nil || !ok || older.State == rpc.EdgeStateDegraded {
		t.Fatalf("first review: %s/%s ok=%t %v", older.State, older.Reason, ok, err)
	}
	older.EvidenceFingerprint = "of the statements before"
	if err := s.saveEdgePublication(t.Context(), older); err != nil {
		t.Fatal(err)
	}
	revision := func() int64 {
		t.Helper()
		rev, _, _, err := s.coreStore.StateDocumentDigest(t.Context(), stateio.DaemonStateScope, edgePublicationStateKind)
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	shown := func() string {
		t.Helper()
		result, err := s.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		if result.Coverage.TradeChanges == 0 {
			t.Fatalf("the Edge read shows no trade: state %s, reason %s", result.State, result.Reason)
		}
		return result.State + "/" + result.Reason
	}
	const changed = rpc.EdgeStateDegraded + "/evidence_changed"
	before, during := revision(), ""
	read := s.testSeams.edgeFetchBarsFn
	s.testSeams.edgeFetchBarsFn = func(ctx context.Context, contract ibkrlib.Contract, lookback int) ([]ibkrlib.HistoricalBar, error) {
		if during == "" {
			during = shown()
		}
		return read(ctx, contract, lookback)
	}
	closes[1001] = 7
	now = now.Add(19 * time.Hour)
	if got := shown(); got != changed {
		t.Fatalf("before the rebuild a reader is shown %s, want %s", got, changed)
	}
	if err := s.rebuildEdgePublication(t.Context()); err != nil {
		t.Fatal(err)
	}
	if during != changed {
		t.Fatalf("while the closes are read a reader is shown %q, want %s", during, changed)
	}
	if got := shown(); got == changed {
		t.Fatalf("after the rebuild a reader is still shown %s", got)
	}
	if saves := revision() - before; saves != 1 {
		t.Fatalf("one new statement saved the review %d times, want once", saves)
	}
}

// The closes one rebuild reads are saved together. A rebuild that takes long
// saves on the way, and one that a stop ends saves what it has read, without
// calling the read it broke off a failure.
func TestEdgeClosesOfOneRebuildAreSavedTogether(t *testing.T) {
	for name, tc := range map[string]struct {
		each      time.Duration // how long one read takes
		stopAfter int
		saves     func(reads int) int64
	}{
		"in one go":       {each: time.Second, saves: func(int) int64 { return 1 }},
		"with a long one": {each: 2 * time.Minute, saves: func(reads int) int64 { return int64((reads + 2) / 3) }},
		"up to a stop":    {each: time.Second, stopAfter: 2, saves: func(int) int64 { return 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, time.August, 24, 8, 0, 0, 0, time.UTC)
			s, _ := publicationServer(t, &now)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			reads := 0
			read := func() error {
				now = now.Add(tc.each)
				if tc.stopAfter > 0 && reads == tc.stopAfter {
					stop()
				}
				if ctx.Err() == nil {
					reads++
				}
				return ctx.Err()
			}
			contract, market := s.testSeams.edgeFetchBarsFn, s.testSeams.edgeFetchMarketBarsFn
			s.testSeams.edgeFetchBarsFn = func(ctx context.Context, c ibkrlib.Contract, lookback int) ([]ibkrlib.HistoricalBar, error) {
				if err := read(); err != nil {
					return nil, err
				}
				return contract(ctx, c, lookback)
			}
			s.testSeams.edgeFetchMarketBarsFn = func(ctx context.Context, symbol string, lookback int) ([]ibkrlib.HistoricalBar, error) {
				if err := read(); err != nil {
					return nil, err
				}
				return market(ctx, symbol, lookback)
			}
			if err := s.rebuildEdgePublication(ctx); (err != nil) != (tc.stopAfter > 0) {
				t.Fatal(err)
			}
			if reads < 2 {
				t.Fatalf("the rebuild read %d series, want several", reads)
			}
			doc, ok, err := s.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, edgeBarCacheStateKind)
			if err != nil || !ok {
				t.Fatalf("stored closes: ok=%v err=%v", ok, err)
			}
			if want := tc.saves(reads); doc.Revision != want {
				t.Errorf("%d series were saved in %d saves, want %d", reads, doc.Revision, want)
			}
			cache, err := decisioncloses.DecodeEdgeCloses(doc.JSON)
			if err != nil {
				t.Fatal(err)
			}
			if stored := len(cache.Contracts) + len(cache.MarketContext); stored != reads {
				t.Errorf("%d series are stored of %d read", stored, reads)
			}
		})
	}
}
