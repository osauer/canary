// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import "time"

// Gap says why a company on the list has no window for its next release.
type Gap string

const (
	// GapForeignIssuer marks a company whose annual report is a 20-F or 40-F.
	GapForeignIssuer Gap = "foreign_issuer"
	// GapNoRelease marks a company with no earnings release on file.
	GapNoRelease Gap = "no_release"
	// GapNoLastYear marks a company without last year's release for the
	// quarter that comes next, such as a recent listing.
	GapNoLastYear Gap = "no_last_year"
)

// A quarter end is this far from the one before it, whatever the fiscal
// calendar: 13 or 14 weeks, or three months. A candidate outside the range
// belongs to another quarter, so the next one is missing, not later.
const (
	quarterMin = 60 * 24 * time.Hour
	quarterMax = 120 * 24 * time.Hour
)

// Next is the window for the quarter after the company's latest release,
// built from last year's release for that quarter. It refuses, and says why,
// rather than skip a quarter whose past release is not on file.
func (c *Company) Next(session IsSession) (Window, Gap) {
	if c.ForeignIssuer {
		return Window{}, GapForeignIssuer
	}
	if len(c.Releases) == 0 {
		return Window{}, GapNoRelease
	}
	latest := c.Releases[len(c.Releases)-1].PeriodEnd
	for _, lastYear := range c.Releases {
		ahead := NextPeriodEnd(lastYear.PeriodEnd).Sub(latest)
		if ahead >= quarterMin && ahead <= quarterMax {
			return NewWindow(lastYear, c.Category, session), ""
		}
	}
	return Window{}, GapNoLastYear
}
