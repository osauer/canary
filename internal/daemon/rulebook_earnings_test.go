// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefrows"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// After a print the vendor answers "no date" until it publishes the next
// quarter. The kept event makes the name read reported on the print's date:
// the rules stay unknown for want of a next date, the source is not degraded,
// and no surface says "no date published" or asks for a hand-typed override.
func TestAssembleEarningsReadsAKeptPrintAsReported(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 10, 30, 16, 37, 0, 0, berlin)
	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetSymbolStateForTest("SYNTH", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusNoDatePublished, Reason: rpc.EarningsStatusNoDatePublished},
		Providers: map[string]earnings.ProviderState{earnings.NasdaqProvider: {
			LastAttempt: earnings.ProviderAttempt{Status: rpc.EarningsStatusNoDatePublished, AttemptedAt: now, CompletedAt: now, ParserContractVersion: earnings.NasdaqParserContract},
			LastGood:    &earnings.Entry{Date: "2026-10-29", ObservedAt: now.Add(-48 * time.Hour)},
		}},
		UpdatedAt: now,
	})
	cache.SetEventsForTest("SYNTH", []earnings.Event{{Date: "2026-10-29", Source: earnings.NasdaqProvider, FirstSeen: now.Add(-72 * time.Hour), LastSeen: now.Add(-48 * time.Hour)}})
	s := &Server{
		earningsState: earningsRuntime{
			earnings: cache,
		},
	}

	bySymbol, infos := s.assembleEarnings(t.Context(), []risk.NameInput{{Symbol: "SYNTH"}}, risk.DefaultRulebookPolicy(), nil, now, false)
	e := bySymbol["SYNTH"]
	if e.Known || e.Source != "fetched" || e.Reason != earnings.ReasonReported || e.ReportedOn.Format(time.DateOnly) != "2026-10-29" {
		t.Fatalf("rule input = %+v, want an unknown next date reported on 2026-10-29", e)
	}
	if len(infos) != 1 || infos[0].Status != rpc.EarningsStatusReported || infos[0].ReportedOn != "2026-10-29" || infos[0].Date != "" || infos[0].Source != "fetched" {
		t.Fatalf("info = %+v", infos[0])
	}
	health, degraded := earnings.BookHealth(infos, now)
	if degraded || health.Status != rpc.SourceStatusOK {
		t.Fatalf("a kept print is a definitive vendor answer, not a degraded source: %+v", health)
	}
	rules := &rpc.RulesResult{Earnings: infos}
	unresolved := briefrows.UnresolvedEarnings(rules)
	if len(unresolved) != 1 || unresolved[0] != "SYNTH (reported on 2026-10-29; next date not yet published)" {
		t.Fatalf("brief wording = %q", unresolved)
	}
	for _, line := range unresolved {
		if strings.Contains(line, "no date published") {
			t.Fatalf("the brief must never say no date published for a kept print: %q", line)
		}
	}
}

// When Nasdaq is in sustained refusal at its backoff cap and IBKR Wall Street
// Horizon is entitled and current, the rulebook evaluates WSH dates as usable
// (non-stale), reads passed prints as reported, and keeps earnings input health
// ok so rulebook alert episodes can still clear while disclosing Nasdaq's refusal.
func TestAssembleEarningsWithEntitledWSHAndRefusingNasdaq(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	nasdaqOld := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
	nasdaqNext := now.Add(earnings.SourceRefusalRetryMax)
	nasdaqFail := &rpc.SourceFailure{
		Code:      rpc.SourceFailureTransportFailed,
		Stage:     rpc.SourceFailureStageNasdaqRequest,
		FailedAt:  now,
		Retryable: true,
	}
	wshNext := now.Add(earnings.FreshWindow)
	wshEntry := earnings.Entry{Date: "2027-01-28", TimeOfDay: "amc", ObservedAt: now}

	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetSymbolStateForTest("SAME", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusDate, Reason: "consensus", Entry: &earnings.Entry{Date: "2027-01-28", TimeOfDay: "amc", ObservedAt: nasdaqOld}, Stale: true},
		Providers: map[string]earnings.ProviderState{
			earnings.NasdaqProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, CompletedAt: now,
					NextAttempt: &nasdaqNext, LastFailure: nasdaqFail, ParserContractVersion: earnings.NasdaqParserContract,
				},
				LastGood: &earnings.Entry{Date: "2027-01-28", ObservedAt: nasdaqOld},
			},
			earnings.WSHProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusDate, Entry: &wshEntry, AttemptedAt: now, CompletedAt: now, NextAttempt: &wshNext,
				},
				LastGood: &wshEntry,
			},
		},
		UpdatedAt: now,
	})
	cache.SetSymbolStateForTest("PRINTED", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure},
		Providers: map[string]earnings.ProviderState{
			earnings.NasdaqProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, CompletedAt: now,
					NextAttempt: &nasdaqNext, LastFailure: nasdaqFail, ParserContractVersion: earnings.NasdaqParserContract,
				},
				LastGood: &earnings.Entry{Date: "2026-12-20", ObservedAt: nasdaqOld},
			},
			earnings.WSHProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusNoDatePublished, AttemptedAt: now, CompletedAt: now, NextAttempt: &wshNext,
				},
			},
		},
		UpdatedAt: now,
	})
	cache.SetEventsForTest("PRINTED", []earnings.Event{{Date: "2026-12-20", Source: earnings.NasdaqProvider, FirstSeen: nasdaqOld, LastSeen: nasdaqOld}})

	s := &Server{earningsState: earningsRuntime{earnings: cache}}
	names := []risk.NameInput{{Symbol: "SAME"}, {Symbol: "PRINTED"}}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	bySymbol, infos := s.assembleEarnings(t.Context(), names, risk.DefaultRulebookPolicy(), cal, now, false)

	same := bySymbol["SAME"]
	if !same.Known || same.Stale || same.TimeOfDay != "amc" {
		t.Fatalf("SAME rule input = %+v, want known and non-stale from WSH", same)
	}
	printed := bySymbol["PRINTED"]
	if printed.Known || printed.Reason != earnings.ReasonReported || printed.ReportedOn.Format(time.DateOnly) != "2026-12-20" {
		t.Fatalf("PRINTED rule input = %+v, want reported on 2026-12-20", printed)
	}

	health, degraded := earnings.BookHealth(infos, now)
	if degraded || health.Status != rpc.SourceStatusOK {
		t.Fatalf("earnings source health = %+v (degraded=%v), want ok when entitled WSH covers sustained Nasdaq refusal", health, degraded)
	}
	notes := strings.Join(health.Notes, "\n")
	if !strings.Contains(notes, "retained provider issue: source=nasdaq code=transport_failed stage=nasdaq_request retry=scheduled") {
		t.Fatalf("expected retained Nasdaq refusal disclosure in notes, got %q", notes)
	}

	// Negative check: when Nasdaq refuses and WSH is unentitled, LastFailure on
	// earnings health must report Nasdaq's failure, never WSH's not_entitled notice.
	unentitledAt := now.Add(time.Second)
	unentitledInfo := []rpc.EarningsInfo{{
		Symbol: "SYNA", Source: "fetched", Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure,
		Providers: []rpc.EarningsProviderInfo{
			{Provider: earnings.NasdaqProvider, Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, NextAttempt: &nasdaqNext, LastFailure: nasdaqFail},
			{Provider: earnings.WSHProvider, Status: rpc.EarningsStatusTransportFailure, AttemptedAt: unentitledAt, LastFailure: &rpc.SourceFailure{
				Code: rpc.SourceFailureNotEntitled, Stage: rpc.SourceFailureStageWSHMetadata, FailedAt: unentitledAt, Retryable: false,
			}},
		},
	}}
	unentitledHealth, unentitledDegraded := earnings.BookHealth(unentitledInfo, unentitledAt)
	if !unentitledDegraded || unentitledHealth.LastFailure == nil || unentitledHealth.LastFailure.Code != rpc.SourceFailureTransportFailed || unentitledHealth.LastFailure.Stage != rpc.SourceFailureStageNasdaqRequest {
		t.Fatalf("unentitled WSH overwrote Nasdaq's failure on earnings health: %+v", unentitledHealth)
	}
}

type stockTypeByConID map[int]string

func (m stockTypeByConID) ResolveWSHStockIdentity(_ context.Context, _ string, conID int) (*ibkrlib.ContractDetailsLite, error) {
	return &ibkrlib.ContractDetailsLite{ConID: conID, SecType: "STK", StockType: m[conID]}, nil
}

// A put on a held ETF is a hedge with no earnings to outlive: the broker's
// exact proof of the held stock reaches rule 1. Everything the proof does not
// cover fails closed: an ordinary company, options with no stock held, another
// contract under the same symbol, and an ETF a provider names a date for,
// which that date judges.
func TestAssembleEarningsKeepsTheHedgeOfAHeldETF(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/DATED") {
			_, _ = fmt.Fprint(w, `{"data":{"announcement":"Earnings announcement* for DATED: Mar 2, 2027"},"message":null,"status":{"rCode":200}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":null,"message":null,"status":{"rCode":400}}`)
	}))
	t.Cleanup(srv.Close)
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetFetchURL(srv.URL + "/%s")
	if err := cache.SetIdentityFetcher(func(ctx context.Context, sym string, conID int) (earnings.IdentityFetchResult, error) {
		return earnings.FetchWSHIdentity(ctx, sym, conID, now, stockTypeByConID{101: "ETF", 102: "COMMON", 103: "ETF", 104: "ETF"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := cache.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	for sym, conID := range map[string]int{"FUNDA": 101, "FIRMB": 102, "DATED": 103, "OTHER": 104} {
		cache.RefreshTarget(t.Context(), earnings.RefreshTarget{Symbol: sym, ConID: conID, SecType: "STK"})
	}
	expiry := now.AddDate(0, 0, 60)
	name := func(sym string, conID int) risk.NameInput {
		n := risk.NameInput{Symbol: sym, ExposureBaseComplete: true, Legs: []risk.LegInput{{Desc: sym + " put", Right: "P", Strike: 90, Expiry: expiry, DTE: 60,
			Quantity: 1, Multiplier: 100, Mark: 2, Underlying: new(100.0), MarketValueBase: 200, FXToBase: new(1.0)}}}
		if conID > 0 {
			n.HasStockLeg, n.StockConID, n.StockSecType, n.UnderlyingSecType = true, conID, "STK", "STK"
			n.StockQuantity, n.StockMark, n.StockFXToBase = 100, 100, new(1.0)
		}
		return n
	}
	names := []risk.NameInput{name("FUNDA", 101), name("FIRMB", 102), name("OTHER", 999), name("DATED", 103), name("SPY", 0)}
	s := &Server{earningsState: earningsRuntime{earnings: cache}}
	pol := risk.DefaultRulebookPolicy()
	cal := marketcal.NewWithClock(func() time.Time { return now })
	hedges := func(names []risk.NameInput) map[string]float64 {
		bySymbol, _ := s.assembleEarnings(t.Context(), names, pol, cal, now, false)
		out := map[string]float64{}
		for _, issuer := range risk.EvaluateIssuerConcentration(risk.RuleInputs{AsOf: now, NLVBase: new(100000.0), Names: names, Earnings: bySymbol}, pol) {
			out[issuer.Exposure.Issuer] = issuer.Exposure.WorstCaseLossBase
		}
		return out
	}
	loss := hedges(names)
	// A credited put stops the loss at its strike: 1,000 of stock and 200 of
	// premium. Without credit the stock can lose all of its 10,000 as well.
	for sym, want := range map[string]float64{"FUNDA": 1200, "FIRMB": 10200, "OTHER": 10200, "DATED": 10200, "SPY": 200} {
		if loss[sym] != want {
			t.Errorf("%s can lose %v, want %v", sym, loss[sym], want)
		}
	}

	// Options on the same ETF with no stock held: nothing proves the ETF, so
	// the bought put does not cap the sold one.
	spread := name("FUNDA", 0)
	short := spread.Legs[0]
	short.Desc, short.Strike, short.Quantity, short.Mark, short.MarketValueBase = "FUNDA sold put", 100, -1, 5, -500
	spread.Legs = append(spread.Legs, short)
	if got := hedges([]risk.NameInput{spread})["FUNDA"]; got != 9700 {
		t.Errorf("an option-only spread can lose %v, want 9700", got)
	}
	// The proof lifts rule 1's credit only: the earnings rules still ask.
	bySymbol, _ := s.assembleEarnings(t.Context(), names[:1], pol, cal, now, false)
	if e := bySymbol["FUNDA"]; e.NotApplicable || e.Known || !e.HeldStockNonIssuer {
		t.Errorf("rule input = %+v, want an unknown date beside the held stock's proof", e)
	}
}
