// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
	_ "time/tzdata" // New York's rules resolve without the host's zone files
)

// Release is one fiscal period's earnings release, paired with the
// periodic report that closed the period. It is published as a five-element
// array: period end, release date, time of day, report form, accession
// number. ReportFiled is not published.
type Release struct {
	// PeriodEnd is the last day of the fiscal period, from the report.
	PeriodEnd time.Time
	// Date is the day the results came out: the 8-K's report date when it
	// is zero to four days before the filing date, else the filing date.
	Date time.Time
	// TimeOfDay is "bmo" before the New York open, "amc" from the close,
	// and empty otherwise or when the acceptance time is unknown.
	TimeOfDay string
	// Accession is the 8-K's accession number.
	Accession string
	// ReportForm is the form of the periodic report: 10-Q, 10-K, 10-QT or
	// 10-KT.
	ReportForm string
	// ReportFiled is the day the periodic report was filed; the backtest
	// reads it, the list does not carry it.
	ReportFiled time.Time
}

// MarshalJSON writes the release as its five-element array.
func (r Release) MarshalJSON() ([]byte, error) {
	return json.Marshal([5]string{r.PeriodEnd.Format(time.DateOnly), r.Date.Format(time.DateOnly), r.TimeOfDay, r.ReportForm, r.Accession})
}

// UnmarshalJSON reads the five-element array.
func (r *Release) UnmarshalJSON(data []byte) error {
	var row []string
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	if len(row) != 5 {
		return fmt.Errorf("release has %d fields, want 5", len(row))
	}
	periodEnd, err := ParseDate(row[0])
	if err != nil {
		return fmt.Errorf("release period end: %w", err)
	}
	date, err := ParseDate(row[1])
	if err != nil {
		return fmt.Errorf("release date: %w", err)
	}
	*r = Release{PeriodEnd: periodEnd, Date: date, TimeOfDay: row[2], ReportForm: row[3], Accession: row[4]}
	return nil
}

// same reports whether two releases publish the same fields.
func (r Release) same(other Release) bool {
	return r.PeriodEnd.Equal(other.PeriodEnd) && r.Date.Equal(other.Date) && r.TimeOfDay == other.TimeOfDay &&
		r.ReportForm == other.ReportForm && r.Accession == other.Accession
}

// pairingSlack is how long after its periodic report an 8-K may still be
// paired with the period, when none came before the report.
const pairingSlack = 3 * 24 * time.Hour

// Releases pairs each periodic report with its earnings release. Item 2.02
// is not only earnings, so one 8-K is chosen per period: the last filed
// after the period end and on or before the report, else the first within
// three days after it. A period without such an 8-K has no release. The
// result is ordered by period end.
func Releases(filings []Filing) []Release {
	sorted := append([]Filing(nil), filings...)
	SortFilings(sorted)

	var announcements []Filing
	for _, f := range sorted {
		if f.Form == Form8K {
			announcements = append(announcements, f)
		}
	}
	seen := map[time.Time]bool{}
	var out []Release
	for _, report := range sorted {
		if !isPeriodic(report.Form) || report.Report == "" {
			continue
		}
		periodEnd, err := ParseDate(report.Report)
		if err != nil || seen[periodEnd] {
			continue
		}
		reportFiled, err := ParseDate(report.Filed)
		if err != nil {
			continue
		}
		seen[periodEnd] = true
		var before, after *Filing
		for i := range announcements {
			filed, err := ParseDate(announcements[i].Filed)
			if err != nil || !filed.After(periodEnd) || filed.After(reportFiled.Add(pairingSlack)) {
				continue
			}
			if !filed.After(reportFiled) {
				before = &announcements[i]
			} else if after == nil {
				after = &announcements[i]
			}
		}
		pick := before
		if pick == nil {
			pick = after
		}
		if pick == nil {
			continue
		}
		filed, _ := ParseDate(pick.Filed)
		out = append(out, Release{
			PeriodEnd:   periodEnd,
			Date:        releaseDate(*pick, filed),
			TimeOfDay:   timeOfDay(pick.Accepted),
			Accession:   pick.Accession,
			ReportForm:  report.Form,
			ReportFiled: reportFiled,
		})
	}
	sortReleases(out)
	return out
}

func isPeriodic(form string) bool {
	switch form {
	case Form10Q, Form10K, Form10QT, Form10KT:
		return true
	}
	return false
}

func releaseDate(f Filing, filed time.Time) time.Time {
	report, err := ParseDate(f.Report)
	if err != nil {
		return filed
	}
	if gap := filed.Sub(report); gap >= 0 && gap <= 4*24*time.Hour {
		return report
	}
	return filed
}

var newYork = mustLoadLocation("America/New_York")

func mustLoadLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return location
}

func timeOfDay(accepted string) string {
	at, err := time.Parse(time.RFC3339, accepted)
	if err != nil {
		return ""
	}
	local := at.In(newYork)
	minute := local.Hour()*60 + local.Minute()
	switch {
	case minute < 9*60+30:
		return "bmo"
	case minute >= 16*60:
		return "amc"
	}
	return ""
}

func sortReleases(releases []Release) {
	slices.SortStableFunc(releases, func(a, b Release) int { return a.PeriodEnd.Compare(b.PeriodEnd) })
}
