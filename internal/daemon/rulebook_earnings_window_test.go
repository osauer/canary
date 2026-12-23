// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/earningsdates"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Each held name's earnings row carries the rulebook's own window verdict and
// session distance, so a reader shows a name reporting inside the window
// without re-deriving the rule. A name without a published date gets no
// verdict, never "outside".
func TestAssembleEarningsCarriesTheWindowVerdict(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 10, 30, 16, 37, 0, 0, berlin) // Friday, a US session
	store, err := newPlatformSettingsStore(filepath.Join(t.TempDir(), "platform-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.updateWithAudit(context.Background(), now, rpc.OrderOriginHumanTTY, []string{"features.rulebook.earnings_overrides"}, func(next *platformSettingsData) error {
		next.Features.Rulebook.EarningsOverrides = map[string]string{"NEAR": "2026-11-02Tbmo", "FAR": "2026-11-20Tamc"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetSymbolStateForTest("UNDATED", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusNoDatePublished, Reason: rpc.EarningsStatusNoDatePublished},
		Providers: map[string]earnings.ProviderState{earnings.NasdaqProvider: {
			LastAttempt: earnings.ProviderAttempt{Status: rpc.EarningsStatusNoDatePublished, AttemptedAt: now, CompletedAt: now, ParserContractVersion: earnings.NasdaqParserContract},
		}},
		UpdatedAt: now,
	})
	s := &Server{
		earningsState: earningsRuntime{
			earnings: cache,
		},
		policies: policyRuntime{
			platformSettings: store,
		},
	}
	pol := risk.DefaultRulebookPolicy()
	if pol.EarningsFreezeSessions != 3 {
		t.Fatalf("test assumes the default three-session window, got %d", pol.EarningsFreezeSessions)
	}

	_, infos := s.assembleEarnings(t.Context(), []risk.NameInput{{Symbol: "NEAR"}, {Symbol: "FAR"}, {Symbol: "UNDATED"}}, pol, marketcal.NewWithClock(func() time.Time { return now }), now, false)
	byName := map[string]rpc.EarningsInfo{}
	for _, info := range infos {
		byName[info.Symbol] = info
	}
	if info := byName["NEAR"]; info.Date != "2026-11-02" || info.TimeOfDay != "bmo" || info.Window != risk.EarningsWindowInside || info.SessionsUntil == nil || *info.SessionsUntil != 2 {
		t.Fatalf("near info = %+v, want inside the window two sessions out", info)
	}
	if info := byName["FAR"]; info.Window != risk.EarningsWindowOutside || info.SessionsUntil == nil || *info.SessionsUntil <= pol.EarningsFreezeSessions {
		t.Fatalf("far info = %+v, want outside the window", info)
	}
	if info := byName["UNDATED"]; info.Status != rpc.EarningsStatusNoDatePublished || info.Window != "" || info.SessionsUntil != nil {
		t.Fatalf("undated info = %+v, want no window verdict", info)
	}
}

// A US-listed name without a current published date carries the window its past
// reports suggest, for the rules and on its row. A fresh date, sources that
// disagree and a listing outside the US carry none, and a name the list
// cannot help says why.
func TestAssembleEarningsUsesExpectedWindowsWithoutACurrentDate(t *testing.T) {
	now := time.Date(2027, 1, 14, 15, 0, 0, 0, time.UTC) // Thursday, a US session
	attempt := func(status, date string, seen time.Time) earnings.ProviderState {
		next := now.Add(4 * time.Hour)
		state := earnings.ProviderState{LastAttempt: earnings.ProviderAttempt{Status: status, AttemptedAt: now, CompletedAt: now, NextAttempt: &next}}
		if date != "" {
			state.LastGood = &earnings.Entry{Date: date, ObservedAt: seen}
		}
		if status == rpc.EarningsStatusDate {
			state.LastAttempt.Entry = state.LastGood
		} else {
			state.LastAttempt.LastFailure = &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStageNasdaqRequest, FailedAt: now, Retryable: true}
		}
		return state
	}
	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	for sym, providers := range map[string]map[string]earnings.ProviderState{
		"SILENT":   {earnings.NasdaqProvider: attempt(rpc.EarningsStatusTransportFailure, "", now)},
		"STALE":    {earnings.NasdaqProvider: attempt(rpc.EarningsStatusTransportFailure, "2027-01-28", now.AddDate(0, 0, -20))},
		"DATED":    {earnings.NasdaqProvider: attempt(rpc.EarningsStatusTransportFailure, "", now), earnings.WSHProvider: attempt(rpc.EarningsStatusDate, "2027-02-10", now)},
		"CONFLICT": {earnings.NasdaqProvider: attempt(rpc.EarningsStatusDate, "2027-02-03", now), earnings.WSHProvider: attempt(rpc.EarningsStatusDate, "2027-02-10", now)},
		"ABROAD":   {earnings.NasdaqProvider: attempt(rpc.EarningsStatusTransportFailure, "", now)},
		"UNLISTED": {earnings.NasdaqProvider: attempt(rpc.EarningsStatusTransportFailure, "", now)},
	} {
		cache.SetSymbolStateForTest(sym, earnings.SymbolState{Providers: providers, UpdatedAt: now})
	}
	dir := t.TempDir()
	writeReleaseList(t, dir, now, "SILENT", "STALE", "DATED", "CONFLICT", "ABROAD")
	s := &Server{earningsState: earningsRuntime{earnings: cache, releases: earnings.NewReleaseList(dir, t.Logf)}}
	var names []risk.NameInput
	for _, sym := range []string{"SILENT", "STALE", "DATED", "CONFLICT", "ABROAD", "UNLISTED"} {
		names = append(names, risk.NameInput{Symbol: sym, USListed: sym != "ABROAD"})
	}
	inputs, infos := s.assembleEarnings(t.Context(), names, risk.DefaultRulebookPolicy(), marketcal.NewWithClock(func() time.Time { return now }), now, false)

	byName := map[string]rpc.EarningsInfo{}
	for _, info := range infos {
		byName[info.Symbol] = info
	}
	// Last year's report of 28 January plus 52 weeks is 27 January; ten US
	// sessions before it is 12 January, because 18 January is a holiday.
	for _, sym := range []string{"SILENT", "STALE"} {
		x, e := byName[sym].Expected, inputs[sym].Expected
		if x == nil || x.Date != "2027-01-27" || x.From != "2027-01-12" || !x.Open || x.Overdue || x.Source != rpc.EarningsExpectedSourceSECFilings {
			t.Fatalf("%s expected = %+v, want an open window around 2027-01-27", sym, x)
		}
		if e == nil || e.SessionsUntilOpen == nil || *e.SessionsUntilOpen != 0 || inputs[sym].Known && !inputs[sym].Stale {
			t.Fatalf("%s rule input = %+v, want the open window and no usable date", sym, inputs[sym])
		}
	}
	for _, sym := range []string{"DATED", "CONFLICT", "ABROAD"} {
		if info := byName[sym]; info.Expected != nil || info.ExpectedGap != "" || inputs[sym].Expected != nil {
			t.Fatalf("%s = %+v, want no estimate", sym, info)
		}
	}
	if info := byName["UNLISTED"]; info.Expected != nil || info.ExpectedGap != string(earnings.GapNotListed) {
		t.Fatalf("UNLISTED = %+v, want the reason there is no window", info)
	}

	health, degraded := rulesEarningsSourceHealth(infos[:2], now)
	if !degraded || health.Status != rpc.SourceStatusPartial || !strings.Contains(strings.Join(health.Notes, " "), "expected 2027-01-12 to") {
		t.Fatalf("earnings input = %+v (degraded %v), want partial and still not ok", health, degraded)
	}
}

// Past the window's end a name is overdue only when the filings read go that
// far: an old list cannot say that nothing was filed.
func TestExpectedEarningsOverdueNeedsRecentFilings(t *testing.T) {
	now := time.Date(2027, 3, 10, 15, 0, 0, 0, time.UTC)
	for through, want := range map[string]bool{"2027-02-20": false, "2027-03-09": true} {
		at, _ := earningsdates.ParseDate(through)
		dir := t.TempDir()
		writeReleaseList(t, dir, at, "SYNTH")
		s := &Server{earningsState: earningsRuntime{releases: earnings.NewReleaseList(dir, t.Logf)}}
		input, row, gap := s.expectedEarnings("SYNTH", "", marketcal.New(), now.In(marketcal.NewYork()))
		if gap != "" || row == nil || !row.Open || row.Overdue != want || input.Overdue != want {
			t.Errorf("filings through %s: %+v (gap %q), want open and overdue %v", through, row, gap, want)
		}
	}
}

// writeReleaseList keeps a published list for the symbols in dir, as an
// earlier fetch would have.
func writeReleaseList(t *testing.T, dir string, builtAt time.Time, symbols ...string) {
	t.Helper()
	list := earningsdates.List{SchemaVersion: earningsdates.SchemaVersion, BuiltAt: time.Now().Add(-time.Hour), ArchiveModified: builtAt,
		FilingsThrough: builtAt.Format(time.DateOnly), Source: earningsdates.Source}
	for i, sym := range symbols {
		company := earningsdates.Company{CIK: i + 1, Symbols: []string{sym}, Exchange: "NYSE", Category: "Large accelerated filer", Measured: true}
		for _, r := range [][3]string{{"2025-12-31", "2026-01-28", earningsdates.Form10K}, {"2026-03-31", "2026-04-22", earningsdates.Form10Q}, {"2026-06-30", "2026-07-22", earningsdates.Form10Q}, {"2026-09-30", "2026-10-28", earningsdates.Form10Q}} {
			end, _ := earningsdates.ParseDate(r[0])
			date, _ := earningsdates.ParseDate(r[1])
			company.Releases = append(company.Releases, earningsdates.Release{PeriodEnd: end, Date: date, ReportForm: r[2], Accession: sym + r[0]})
		}
		list.Companies = append(list.Companies, company)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "earnings-releases.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Only a US listing in USD may be looked up by its US ticker.
func TestRulebookUSListed(t *testing.T) {
	stock := func(currency, venue string) rpc.PositionGroup {
		return rpc.PositionGroup{Stock: &rpc.PositionView{SecType: "STK", Currency: currency, PrimaryExch: venue}}
	}
	for name, tc := range map[string]struct {
		group rpc.PositionGroup
		want  bool
	}{
		"nasdaq":              {stock("USD", "NASDAQ"), true},
		"venue not named":     {stock("USD", ""), true},
		"xetra":               {stock("EUR", "IBIS"), false},
		"dollar line, London": {stock("USD", "LSE"), false},
		"US option only":      {rpc.PositionGroup{Options: []rpc.PositionView{{SecType: "OPT", Currency: "USD"}}}, true},
		"euro option only":    {rpc.PositionGroup{Options: []rpc.PositionView{{SecType: "OPT", Currency: "EUR"}}}, false},
		"empty":               {rpc.PositionGroup{}, false},
	} {
		if got := rulebookUSListed(tc.group); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
