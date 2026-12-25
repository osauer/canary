// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxcontrib

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

const method = "closing_native_book_v1"

// Build attributes currency gains day by day for the current year and sums
// them over the day, week, month and year to date. Expected dates come from
// the broker's NAV series, including its opening boundary: no weekends,
// holidays, missing closes or prices are invented.
func Build(rows []flexstmt.Statement, now time.Time) rpc.FXResult {
	r := rpc.FXResult{SchemaVersion: rpc.FXSchemaVersion, AsOf: now.UTC(), State: "unavailable", Method: method, Days: []rpc.FXDay{}, Periods: []rpc.FXPeriod{}}
	start := fmt.Sprintf("%04d-01-01", now.Year())
	evidence := collectEvidence(rows)
	nav, snapshots := evidence.nav, evidence.snapshots
	dates := make([]string, 0, len(nav))
	for d := range nav {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	latest := flexstatements.LatestCompletedDate(now).Format(time.DateOnly)
	expectedSnapshots := map[string]bool{}
	for index, d := range dates {
		if d < start || d > latest {
			continue
		}
		r.Through = d
		expectedSnapshots[d] = true
		f := snapshots[d]
		if f != nil {
			expectedSnapshots[f.PreviousDay] = true
			if r.BaseCurrency == "" {
				r.BaseCurrency = f.BaseCurrency
			}
		} else if index > 0 {
			expectedSnapshots[dates[index-1]] = true
		}
		r.Days = append(r.Days, evidence.day(dates, index))
	}
	for d := range expectedSnapshots {
		if f := snapshots[d]; f != nil && f.Reason == "" {
			r.Backfill.SnapshotDays++
		}
	}
	r.Backfill.ExpectedSnapshots = len(expectedSnapshots)
	if r.Through == "" {
		r.Reason = "year_to_date_nav_missing"
		return r
	}
	through, _ := time.Parse(time.DateOnly, r.Through)
	monday := through.AddDate(0, 0, -(int(through.Weekday())+6)%7).Format(time.DateOnly)
	for _, p := range []struct{ key, from string }{{"day", r.Through}, {"week", monday}, {"month", r.Through[:7] + "-01"}, {"ytd", start}} {
		r.Periods = append(r.Periods, periodOver(r.Days, p.key, p.from, r.Through))
	}
	mixed := false
	for _, f := range snapshots {
		if f.Day >= start && f.Day <= r.Through && f.BaseCurrency != "" && f.BaseCurrency != r.BaseCurrency {
			mixed = true
		}
	}
	if mixed {
		withholdMixedBase(&r)
	}
	r.State = r.Periods[len(r.Periods)-1].State
	// No short retained window may claim a YTD total. The seed statement must
	// cover Jan 1 through the latest completed day, including its opening NAV.
	_, _, seeded := nextSeed(rows, time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC), latest)
	if !seeded {
		p := &r.Periods[len(r.Periods)-1]
		p.State = "partial"
		p.Contribution = nil
		r.State = "partial"
		r.Reason = "year_to_date_calendar_backfill_required"
	}
	return r
}

// evidence is what the retained statements say about each day: its NAV from
// the newest statement that reports it, the days two equally new statements
// disagree on, and its closing currency snapshot.
type evidence struct {
	nav         map[string]float64
	navConflict map[string]bool
	snapshots   map[string]*flexstmt.FXSnapshot
}

// collectEvidence reads the statements newest first, so a restatement
// replaces what it corrects; two of one generation that differ conflict.
func collectEvidence(rows []flexstmt.Statement) evidence {
	nav := map[string]float64{}
	generation := map[string]time.Time{}
	navConflict := map[string]bool{}
	ordered := append([]flexstmt.Statement(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].WhenGenerated.After(ordered[j].WhenGenerated) })
	snapshots := map[string]*flexstmt.FXSnapshot{}
	canonical := map[string][]byte{}
	snapshotGeneration := map[string]time.Time{}
	for _, st := range ordered {
		for _, row := range st.Equity {
			d := row.ReportDate.Format(time.DateOnly)
			if existing, ok := nav[d]; ok && generation[d].Equal(st.WhenGenerated) && math.Abs(existing-row.TotalBase) > .02 {
				navConflict[d] = true
			}
			if _, ok := nav[d]; !ok {
				nav[d] = row.TotalBase
				generation[d] = st.WhenGenerated
			}
		}
		f := st.FX
		if f == nil || !f.SingleDay {
			continue
		}
		encoded, _ := json.Marshal(f)
		if old, ok := snapshots[f.Day]; ok {
			if snapshotGeneration[f.Day].Equal(st.WhenGenerated) && string(canonical[f.Day]) != string(encoded) {
				copy := *old
				copy.Reason = "conflicting_daily_statements"
				snapshots[f.Day] = &copy
			}
			continue
		}
		snapshots[f.Day] = f
		canonical[f.Day] = encoded
		snapshotGeneration[f.Day] = st.WhenGenerated
	}
	return evidence{nav: nav, navConflict: navConflict, snapshots: snapshots}
}

// day attributes the day at dates[index]. The figure is withheld, with the
// last failed check as its reason, unless the day's snapshot and its opening
// one agree with the NAV series.
func (e evidence) day(dates []string, index int) rpc.FXDay {
	d := dates[index]
	f := e.snapshots[d]
	day := rpc.FXDay{Day: d, Reason: "daily_snapshot_missing"}
	if f == nil {
		if index > 0 {
			day.PreviousDay = dates[index-1]
		}
		return day
	}
	if f.Reason != "" {
		day.PreviousDay = f.PreviousDay
		day.Foreign = f.Foreign
		day.Reason = f.Reason
		return day
	}
	day = attribute(f, e.snapshots[f.PreviousDay])
	if e.navConflict[d] || e.navConflict[f.PreviousDay] {
		withholdDay(&day, "conflicting_nav_evidence")
	}
	if index == 0 || f.PreviousDay != dates[index-1] {
		withholdDay(&day, "nav_boundary_mismatch")
	}
	if opening := e.snapshots[f.PreviousDay]; opening != nil && math.Abs(e.nav[f.PreviousDay]-opening.NAV) > .02 {
		withholdDay(&day, "restated_opening_nav_requires_daily_snapshot")
	}
	if math.Abs(e.nav[d]-f.NAV) > .02 {
		withholdDay(&day, "restated_nav_requires_daily_snapshot")
	}
	return day
}

// withholdDay removes a day's figure and says why.
func withholdDay(day *rpc.FXDay, reason string) {
	day.Contribution = nil
	day.ReconciliationResidual = nil
	day.Reason = reason
}

// periodOver sums the days from the period's start. A total needs every
// expected day; one missing day leaves the period partial without a figure.
func periodOver(days []rpc.FXDay, key, from, through string) rpc.FXPeriod {
	out := rpc.FXPeriod{Key: key, From: from, Through: through, State: "unavailable", MissingDays: []string{}}
	total := 0.
	foreign := false
	for _, d := range days {
		if d.Day < from {
			continue
		}
		out.ExpectedDays++
		if d.Contribution == nil {
			out.MissingDays = append(out.MissingDays, d.Day)
		} else {
			out.ObservedDays++
			total += *d.Contribution
			foreign = foreign || d.Foreign
		}
	}
	if out.ExpectedDays > 0 && out.ObservedDays == out.ExpectedDays {
		out.State = "available"
		if !foreign {
			out.State = "no_exposure"
		}
		out.Contribution = &total
	} else if out.ObservedDays > 0 {
		out.State = "partial"
	}
	return out
}

// withholdMixedBase removes every figure when the account's base currency
// changed within the year: amounts in two currencies do not add up.
func withholdMixedBase(r *rpc.FXResult) {
	for i := range r.Days {
		withholdDay(&r.Days[i], "base_currency_changed_within_year")
	}
	for i := range r.Periods {
		r.Periods[i].State = "unavailable"
		r.Periods[i].Contribution = nil
		r.Periods[i].ObservedDays = 0
		r.Periods[i].MissingDays = []string{}
		for _, d := range r.Days {
			if d.Day >= r.Periods[i].From {
				r.Periods[i].MissingDays = append(r.Periods[i].MissingDays, d.Day)
			}
		}
	}
	r.BaseCurrency = ""
	r.Reason = "base_currency_changed_within_year"
}

func attribute(end, start *flexstmt.FXSnapshot) rpc.FXDay {
	d := rpc.FXDay{Day: end.Day, PreviousDay: end.PreviousDay, Foreign: end.Foreign, Reason: "opening_snapshot_missing"}
	if start == nil {
		return d
	}
	d.Foreign = d.Foreign || start.ClosingForeign
	if start.Reason != "" {
		d.Reason = "opening_" + start.Reason
		return d
	}
	if start.Day != end.PreviousDay || start.BaseCurrency != end.BaseCurrency {
		d.Reason = "opening_boundary_mismatch"
		return d
	}
	for _, pair := range []struct{ a, b map[string]float64 }{{end.CashStart, start.CashEnd}, {end.InterestStart, start.InterestEnd}, {end.CollateralStart, start.CollateralEnd}} {
		keys := map[string]bool{}
		for c := range pair.a {
			keys[c] = true
		}
		for c := range pair.b {
			keys[c] = true
		}
		for c := range keys {
			if math.Abs(pair.a[c]-pair.b[c]) > .02 {
				d.Reason = "native_balance_continuity_failed"
				return d
			}
		}
	}
	keys := map[string]bool{}
	for _, m := range []map[string]float64{start.Book, end.Book, end.Conversion, end.External} {
		for c := range m {
			keys[c] = true
		}
	}
	fx, other := 0., 0.
	for c := range keys {
		x0, ok0 := start.Rates[c]
		x1, ok1 := end.Rates[c]
		if !ok0 || !ok1 || x0 <= 0 || x1 <= 0 {
			d.Reason = "boundary_fx_rate_missing"
			return d
		}
		fx += end.Book[c]*(x1-x0) + (end.Conversion[c]+end.External[c])*x0
		other += (end.Book[c] - start.Book[c] - end.Conversion[c] - end.External[c]) * x0
	}
	fx -= end.ExternalBase
	residual := end.NAV - start.NAV - end.ExternalBase - fx - other
	if math.Abs(residual) > .03 {
		d.Reason = "nav_bridge_does_not_reconcile"
		return d
	}
	d.Contribution = &fx
	d.ReconciliationResidual = &residual
	d.Reason = ""
	return d
}

// calendarSeed requires the broker's full YTD NAV calendar and opening close,
// not just a statement envelope that happens to span those dates.
func calendarSeed(st flexstmt.Statement, from time.Time, through string) bool {
	if st.FromDate.After(from) || st.ToDate.Format(time.DateOnly) < through {
		return false
	}
	opening, closing := false, false
	for _, row := range st.Equity {
		d := row.ReportDate.Format(time.DateOnly)
		if d < from.Format(time.DateOnly) {
			opening = true
		}
		if d == through {
			closing = true
		}
	}
	return opening && closing
}

// nextSeed splits a leap-year calendar within Flex's 365-date request bound.
// Each window must include its opening NAV and last broker reporting close.
func nextSeed(rows []flexstmt.Statement, from time.Time, through string) (time.Time, time.Time, bool) {
	end, _ := time.Parse(time.DateOnly, through)
	if end.Before(from) {
		return time.Time{}, time.Time{}, true
	}
	cap := from.AddDate(0, 0, 364)
	if end.Before(cap) {
		cap = end
	}
	for cap.Weekday() == time.Saturday || cap.Weekday() == time.Sunday {
		cap = cap.AddDate(0, 0, -1)
	}
	primary := false
	for _, st := range rows {
		if calendarSeed(st, from, cap.Format(time.DateOnly)) {
			primary = true
		}
	}
	if !primary {
		return from, cap, false
	}
	if !end.After(cap) {
		return time.Time{}, time.Time{}, true
	}
	tail := cap.AddDate(0, 0, 1)
	for _, st := range rows {
		if calendarSeed(st, tail, through) {
			return time.Time{}, time.Time{}, true
		}
	}
	return tail, end, false
}
