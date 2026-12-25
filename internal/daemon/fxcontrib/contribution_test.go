// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxcontrib

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func testSnapshot(day, previous string, eur, usd, rate float64) *flexstmt.FXSnapshot {
	return &flexstmt.FXSnapshot{Day: day, PreviousDay: previous, BaseCurrency: "EUR", SingleDay: true, Foreign: usd != 0, ClosingForeign: usd != 0, Book: map[string]float64{"EUR": eur, "USD": usd}, Rates: map[string]float64{"EUR": 1, "USD": rate}, NAV: eur + usd*rate, Conversion: map[string]float64{}, External: map[string]float64{}}
}

func TestFXAccountingWitnesses(t *testing.T) {
	tests := []struct {
		name                   string
		eur0, usd0, eur1, usd1 float64
		conversion, external   map[string]float64
		externalBase, want     float64
	}{
		{name: "buy foreign cash", eur0: 1000, eur1: 150, usd1: 1000, conversion: map[string]float64{"EUR": -850, "USD": 1000}, want: -50},
		{name: "sell foreign cash", usd0: 1000, eur1: 850, conversion: map[string]float64{"EUR": 850, "USD": -1000}, want: -50},
		{name: "flat intraday conversion", eur0: 1000, eur1: 950, conversion: map[string]float64{"EUR": -50}, want: -50},
		{name: "price interaction", usd0: 1000, usd1: 1100, want: -110},
		{name: "income closing convention", usd0: 1000, usd1: 1100, want: -110},
		{name: "foreign deposit at actual value", usd1: 1000, external: map[string]float64{"USD": 1000}, externalBase: 850, want: -50},
		{name: "base deposit", eur1: 1000, external: map[string]float64{"EUR": 1000}, externalBase: 1000, want: 0},
		{name: "foreign commission counted once", usd0: 1000, usd1: 990, want: -99},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := testSnapshot("2026-09-30", "2026-09-29", tt.eur0, tt.usd0, .9)
			end := testSnapshot("2026-10-01", start.Day, tt.eur1, tt.usd1, .8)
			end.Conversion = tt.conversion
			end.External = tt.external
			end.ExternalBase = tt.externalBase
			if len(tt.conversion) > 0 {
				end.Foreign = true
			}
			got := attribute(end, start)
			if got.Contribution == nil || math.Abs(*got.Contribution-tt.want) > 1e-8 {
				t.Fatalf("FX %v reason %s, want %g", got.Contribution, got.Reason, tt.want)
			}
			if got.ReconciliationResidual == nil || math.Abs(*got.ReconciliationResidual) > 1e-8 {
				t.Fatal("NAV bridge failed")
			}
		})
	}
}

func TestFXBoundaryFailuresNeverZero(t *testing.T) {
	start := testSnapshot("2026-09-30", "2026-09-29", 100, 1000, .9)
	end := testSnapshot("2026-10-01", start.Day, 100, 1000, .8)
	t.Run("missing opening", func(t *testing.T) {
		if attribute(end, nil).Contribution != nil {
			t.Fatal("missing opening certified")
		}
	})
	t.Run("cash discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.CashEnd = map[string]float64{"USD": 2}
		b.CashStart = map[string]float64{"USD": 3}
		if attribute(&b, &a).Contribution != nil {
			t.Fatal("cash gap certified")
		}
	})
	t.Run("accrual discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.InterestEnd = map[string]float64{"USD": 2}
		b.InterestStart = map[string]float64{"USD": 3}
		if attribute(&b, &a).Contribution != nil {
			t.Fatal("accrual gap certified")
		}
	})
	t.Run("lending collateral discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.CollateralEnd = map[string]float64{"USD": 100}
		b.CollateralStart = map[string]float64{"USD": 101}
		if attribute(&b, &a).Contribution != nil {
			t.Fatal("collateral gap certified")
		}
	})
	t.Run("missing rate", func(t *testing.T) {
		a := *start
		a.Rates = map[string]float64{"EUR": 1}
		if attribute(end, &a).Contribution != nil {
			t.Fatal("missing rate certified")
		}
	})
	t.Run("NAV mismatch", func(t *testing.T) {
		a := *start
		a.NAV++
		if attribute(end, &a).Contribution != nil {
			t.Fatal("NAV mismatch certified")
		}
	})
}

func TestFXPeriodsAndHistoricalExposure(t *testing.T) {
	now := time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC)
	dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05"}
	rows := []flexstmt.Statement{}
	equity := []flexstmt.EquityRow{}
	for i, d := range dates {
		day, _ := time.Parse(time.DateOnly, d)
		f := testSnapshot(d, "2025-12-30", 1000, 0, .9)
		if i > 0 {
			f.PreviousDay = dates[i-1]
		}
		if i == 1 {
			f.Foreign = true
		} // Intraday foreign exposure, closing book flat.
		rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
		equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
	}
	rows = append(rows, flexstmt.Statement{FromDate: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	r := Build(rows, now)
	if err := rpc.ValidateFXResult(r); err != nil {
		t.Fatal(err)
	}
	if r.Periods[0].State != "no_exposure" || r.Periods[3].State != "available" || r.Periods[3].Contribution == nil {
		t.Fatalf("historical exposure lost: %+v", r.Periods)
	}
	rows[2].FX = nil
	r = Build(rows, now)
	if r.Periods[3].Contribution != nil || r.Periods[3].State != "partial" || len(r.Periods[3].MissingDays) != 2 {
		t.Fatalf("gap certified: %+v", r.Periods[3])
	}
}

func TestFXLeapYearSeedStaysWithinBrokerBound(t *testing.T) {
	from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, complete := nextSeed(nil, from, "2024-12-31")
	if complete || a != from || int(b.Sub(a).Hours()/24)+1 > 365 || b.Weekday() == time.Saturday || b.Weekday() == time.Sunday {
		t.Fatal("invalid primary calendar window", a, b, complete)
	}
	prior := from.AddDate(0, 0, -1)
	seed := flexstmt.Statement{FromDate: from, ToDate: b, Equity: []flexstmt.EquityRow{{ReportDate: prior}, {ReportDate: b}}}
	a, b, complete = nextSeed([]flexstmt.Statement{seed}, from, "2024-12-31")
	if complete || a.Format(time.DateOnly) != "2024-12-31" || b.Format(time.DateOnly) != "2024-12-31" {
		t.Fatal("tail calendar not requested", a, b)
	}
	tail := flexstmt.Statement{FromDate: a, ToDate: b, Equity: []flexstmt.EquityRow{{ReportDate: seed.ToDate}, {ReportDate: b}}}
	_, _, complete = nextSeed([]flexstmt.Statement{seed, tail}, from, "2024-12-31")
	if !complete {
		t.Fatal("reconciled two-window calendar refused")
	}
}

func TestFXCanonicalNAVAndCurrencyFailures(t *testing.T) {
	now := time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC)
	fixture := func() []flexstmt.Statement {
		dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05"}
		rows := []flexstmt.Statement{}
		equity := []flexstmt.EquityRow{}
		for i, d := range dates {
			day, _ := time.Parse(time.DateOnly, d)
			f := testSnapshot(d, "2025-12-30", 1000, 0, .9)
			if i > 0 {
				f.PreviousDay = dates[i-1]
			}
			rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
			equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
		}
		return append(rows, flexstmt.Statement{FromDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	}
	for _, opening := range []bool{false, true} {
		rows := fixture()
		index := 3
		want := "restated_nav_requires_daily_snapshot"
		if opening {
			index = 2
			want = "restated_opening_nav_requires_daily_snapshot"
		}
		rows[4].Equity[index].TotalBase++
		r := Build(rows, now)
		last := r.Days[len(r.Days)-1]
		if last.Contribution != nil || last.Reason != want {
			t.Fatalf("restatement certified: %+v", last)
		}
	}
	t.Run("equal generation NAV conflict", func(t *testing.T) {
		rows := fixture()
		conflict := rows[4]
		conflict.Equity = append([]flexstmt.EquityRow{}, conflict.Equity...)
		conflict.Equity[3].TotalBase++
		r := Build(append(rows, conflict), now)
		if r.Days[len(r.Days)-1].Contribution != nil || r.Periods[3].Contribution != nil {
			t.Fatal("conflicting NAV certified")
		}
	})
	t.Run("base currency change", func(t *testing.T) {
		rows := fixture()
		rows[2].FX.BaseCurrency = "USD"
		r := Build(rows, now)
		if r.BaseCurrency != "" || r.Reason != "base_currency_changed_within_year" {
			t.Fatal("mixed currency labelled", r)
		}
		for _, p := range r.Periods {
			if p.Contribution != nil {
				t.Fatal("mixed currency total certified")
			}
		}
		if err := rpc.ValidateFXResult(r); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("short calendar cannot certify YTD", func(t *testing.T) {
		rows := fixture()
		rows[4].FromDate = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		r := Build(rows, now)
		if r.Periods[3].Contribution != nil || r.Reason != "year_to_date_calendar_backfill_required" {
			t.Fatal("short calendar certified YTD")
		}
	})
}

// A day whose evidence disagrees loses its figure, never its place in the
// period: two statements of one generation that differ conflict, and a
// snapshot that opens on another day than the NAV series does not attribute.
func TestFXWithholdsADayWhoseEvidenceDisagrees(t *testing.T) {
	now := time.Date(2026, 1, 9, 23, 0, 0, 0, time.UTC)
	statement := func(day, previous string, rate float64) flexstmt.Statement {
		at, err := time.Parse(time.DateOnly, day)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := testSnapshot(day, previous, 0, 1000, rate)
		return flexstmt.Statement{FromDate: at, ToDate: at, WhenGenerated: at.Add(30 * time.Hour), FX: snapshot, Equity: []flexstmt.EquityRow{{ReportDate: at, TotalBase: snapshot.NAV}}}
	}
	for _, tc := range []struct {
		name string
		edit func([]flexstmt.Statement) []flexstmt.Statement
		want string
	}{
		{name: "agreeing evidence", edit: func(rows []flexstmt.Statement) []flexstmt.Statement { return rows }},
		{name: "two snapshots of one generation", want: "conflicting_daily_statements", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			other := rows[2]
			snapshot := *other.FX
			snapshot.Book = map[string]float64{"EUR": 1, "USD": 1000}
			other.FX = &snapshot
			return append(rows, other)
		}},
		{name: "two totals of one generation", want: "conflicting_nav_evidence", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			other := rows[2]
			other.Equity = []flexstmt.EquityRow{{ReportDate: other.FromDate, TotalBase: other.FX.NAV + 1}}
			return append(rows, other)
		}},
		{name: "opening day missing from the series", want: "nav_boundary_mismatch", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			extra := flexstmt.Statement{WhenGenerated: rows[0].WhenGenerated, Equity: []flexstmt.EquityRow{{ReportDate: rows[2].FromDate.Add(-12 * time.Hour), TotalBase: 900}}}
			rows[2].FX.PreviousDay = rows[0].FX.Day
			return append(rows, extra)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.edit([]flexstmt.Statement{statement("2026-01-06", "2026-01-05", .9), statement("2026-01-07", "2026-01-06", .9), statement("2026-01-08", "2026-01-07", .8)})
			result := Build(rows, now)
			last := result.Days[len(result.Days)-1]
			if last.Day != "2026-01-08" || last.Reason != tc.want || (last.Contribution == nil) != (tc.want != "") || (last.ReconciliationResidual == nil) != (tc.want != "") {
				t.Fatalf("day %+v, want reason %q", last, tc.want)
			}
			if tc.want == "" {
				if math.Abs(*last.Contribution+100) > 1e-9 {
					t.Fatalf("contribution %g, want -100", *last.Contribution)
				}
				return
			}
			if day := result.Periods[0]; day.Key != "day" || day.ExpectedDays != 1 || day.ObservedDays != 0 || day.Contribution != nil || !slices.Equal(day.MissingDays, []string{"2026-01-08"}) {
				t.Fatalf("day period %+v", day)
			}
		})
	}
}
