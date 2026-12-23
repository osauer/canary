// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"testing"
	"time"
)

func TestNextWindowComesFromLastYearsRelease(t *testing.T) {
	company := func() *Company {
		return &Company{CIK: 1, Symbols: []string{"SYNTH"}, Category: "Large accelerated filer", Releases: []Release{
			{PeriodEnd: day("2025-09-27"), Date: day("2025-10-30"), ReportForm: Form10K},
			{PeriodEnd: day("2025-12-27"), Date: day("2026-01-29"), ReportForm: Form10Q},
			{PeriodEnd: day("2026-03-28"), Date: day("2026-04-30"), ReportForm: Form10Q},
			{PeriodEnd: day("2026-06-27"), Date: day("2026-07-30"), ReportForm: Form10Q},
			{PeriodEnd: day("2026-09-26"), Date: day("2026-11-02"), ReportForm: Form10K},
		}}
	}
	window, gap := company().Next(Weekdays)
	if gap != "" || !window.Estimate.Equal(day("2027-01-28")) || !window.Opens.Equal(day("2027-01-14")) || !window.Ends.Equal(day("2027-02-11")) {
		t.Fatalf("window = %s, %s to %s (gap %q), want around 2027-01-28", window.Estimate.Format(time.DateOnly), window.Opens.Format(time.DateOnly), window.Ends.Format(time.DateOnly), gap)
	}

	for name, tc := range map[string]struct {
		spoil func(*Company)
		want  Gap
	}{
		// Last year's first quarter is not on file: the window must not
		// become the quarter after it.
		"last year's quarter missing": {func(c *Company) { c.Releases = append(c.Releases[:1:1], c.Releases[2:]...) }, GapNoLastYear},
		"recent listing":              {func(c *Company) { c.Releases = c.Releases[3:] }, GapNoLastYear},
		"no release":                  {func(c *Company) { c.Releases = nil }, GapNoRelease},
		"foreign issuer":              {func(c *Company) { c.ForeignIssuer = true }, GapForeignIssuer},
	} {
		c := company()
		tc.spoil(c)
		if window, gap := c.Next(Weekdays); gap != tc.want || !window.Estimate.IsZero() {
			t.Errorf("%s: window %+v, gap %q, want none and %q", name, window, gap, tc.want)
		}
	}
}
