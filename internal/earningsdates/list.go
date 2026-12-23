// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"
)

// SchemaVersion is the version of the published list. Added fields keep it;
// a breaking change is published as a new file beside the old one.
const SchemaVersion = 1

// ListPath is where the list is published, relative to the project site.
const ListPath = "data/earnings-releases.v1.json"

// Source names where every release in the list comes from.
const Source = "SEC EDGAR"

// PublishedReleases is how many of a company's latest releases the list
// carries: the next window needs last year's release for the same quarter,
// four back, and one more is margin.
const PublishedReleases = 5

// The forms the job reads. An earnings release is form 8-K exactly, with
// item 2.02; the periodic reports close a fiscal period; the late notices
// say a report will be late.
const (
	Form8K   = "8-K"
	Form10Q  = "10-Q"
	Form10K  = "10-K"
	Form10QT = "10-QT"
	Form10KT = "10-KT"
	FormNT10 = "NT 10-Q"
	FormNTK  = "NT 10-K"
)

// List is the published file: every NYSE and Nasdaq company SEC lists,
// with its latest earnings releases.
type List struct {
	SchemaVersion int `json:"schema_version"`
	// BuiltAt is when the job wrote the file.
	BuiltAt time.Time `json:"built_at"`
	// ArchiveModified is the modification time of the SEC archive read.
	ArchiveModified time.Time `json:"archive_modified"`
	// FilingsThrough is the newest filing date in the archive, as a date.
	FilingsThrough string `json:"filings_through"`
	Source         string `json:"source"`
	// DroppedReleases counts releases the previous list held that the new
	// one lost or changed, for companies on both lists.
	DroppedReleases int       `json:"dropped_releases"`
	Companies       []Company `json:"companies"`
}

// Company is one SEC registrant with its listed symbols and latest
// releases.
type Company struct {
	CIK      int      `json:"cik"`
	Symbols  []string `json:"symbols"`
	Exchange string   `json:"exchange"`
	// Category is SEC's filer category, which sets the report deadline.
	Category string `json:"category"`
	// ForeignIssuer is true when the company's annual report is a 20-F or
	// 40-F; such a company files no 10-Q and gets no window.
	ForeignIssuer bool `json:"foreign_issuer,omitempty"`
	// Measured is true when the company's recent releases landed where
	// the window expected them; see Measured. The job judges it from the
	// whole history, with weekdays as sessions.
	Measured bool `json:"measured,omitempty"`
	// Releases are the latest PublishedReleases releases, oldest first.
	Releases []Release `json:"releases"`
}

// Filing is one SEC filing as the job reads it from the archive. Filings
// are not published; releases are paired from them.
type Filing struct {
	Form      string
	Filed     string
	Report    string
	Accepted  string
	Accession string
}

// Kept reports whether the list keeps a filing of this form with these
// items. Items matter only for an 8-K, which is kept when it carries 2.02.
func Kept(form string, items []string) bool {
	switch form {
	case Form8K:
		return slices.Contains(items, "2.02")
	case Form10Q, Form10K, Form10QT, Form10KT, FormNT10, FormNTK:
		return true
	}
	return false
}

// SortFilings orders filings by filing date, then acceptance time, then
// accession number, which makes a list byte-stable for the same input.
func SortFilings(filings []Filing) {
	slices.SortFunc(filings, func(a, b Filing) int {
		return cmp.Or(cmp.Compare(a.Filed, b.Filed), cmp.Compare(a.Accepted, b.Accepted), cmp.Compare(a.Accession, b.Accession))
	})
}

// Check refuses a list that cannot be read as this schema: another
// version, a build time in the future, companies or releases out of order,
// a release after filings_through, or a company without a symbol.
func (l *List) Check(now time.Time) error {
	if l.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema version %d, want %d", l.SchemaVersion, SchemaVersion)
	}
	if l.BuiltAt.After(now.Add(time.Hour)) {
		return fmt.Errorf("built at %s, after now", l.BuiltAt.Format(time.RFC3339))
	}
	through, err := ParseDate(l.FilingsThrough)
	if err != nil {
		return fmt.Errorf("filings_through: %w", err)
	}
	if len(l.Companies) == 0 {
		return errors.New("no companies")
	}
	last := 0
	for _, c := range l.Companies {
		if c.CIK <= last {
			return fmt.Errorf("company %d out of order", c.CIK)
		}
		last = c.CIK
		if len(c.Symbols) == 0 {
			return fmt.Errorf("company %d has no symbol", c.CIK)
		}
		if len(c.Releases) > PublishedReleases {
			return fmt.Errorf("company %d has %d releases, at most %d", c.CIK, len(c.Releases), PublishedReleases)
		}
		var previous time.Time
		for _, r := range c.Releases {
			switch {
			case r.Accession == "":
				return fmt.Errorf("company %d has a release without an accession number", c.CIK)
			case !isPeriodic(r.ReportForm):
				return fmt.Errorf("company %d release %s: report form %q", c.CIK, r.Accession, r.ReportForm)
			case r.TimeOfDay != "" && r.TimeOfDay != "bmo" && r.TimeOfDay != "amc":
				return fmt.Errorf("company %d release %s: time of day %q", c.CIK, r.Accession, r.TimeOfDay)
			case r.Date.After(through):
				return fmt.Errorf("company %d release %s after filings_through", c.CIK, r.Accession)
			case !r.PeriodEnd.After(previous):
				return fmt.Errorf("company %d releases out of order", c.CIK)
			}
			previous = r.PeriodEnd
		}
	}
	return nil
}

// Comparison is what a new list lost against the previous one, counted
// over the companies on both.
type Comparison struct {
	// Previous is the number of companies in the previous list.
	Previous int
	// Remaining is how many of those are in the new list.
	Remaining int
	// LostRelease is how many remaining companies lost or changed a
	// release.
	LostRelease int
	// Dropped is the number of releases lost or changed.
	Dropped int
}

// Compare counts what next lost against previous. A release counts as lost
// when its accession number is missing from the company in next, or present
// with other fields. A release older than all of next's is not lost when
// next holds PublishedReleases: a newer release pushed it out.
func Compare(previous, next *List) Comparison {
	byCIK := make(map[int]*Company, len(next.Companies))
	for i := range next.Companies {
		byCIK[next.Companies[i].CIK] = &next.Companies[i]
	}
	result := Comparison{Previous: len(previous.Companies)}
	for _, old := range previous.Companies {
		current, ok := byCIK[old.CIK]
		if !ok {
			continue
		}
		result.Remaining++
		held := make(map[string]Release, len(current.Releases))
		for _, r := range current.Releases {
			held[r.Accession] = r
		}
		full := len(current.Releases) == PublishedReleases
		lost := 0
		for _, r := range old.Releases {
			if full && r.PeriodEnd.Before(current.Releases[0].PeriodEnd) {
				continue
			}
			if now, ok := held[r.Accession]; !ok || !now.same(r) {
				lost++
			}
		}
		if lost > 0 {
			result.LostRelease++
			result.Dropped += lost
		}
	}
	return result
}

// The job's own limits on a new list: the run fails, and the previous list
// stays published, when more than 1% of the companies on both lists lost a
// release or fewer than 95% of the previous companies remain. One withdrawn
// filing or a delisting never stops the list.
const (
	maxLostShare      = 0.01
	minRemainingShare = 0.95
)

// Acceptable returns an error when the comparison is beyond the job's
// limits.
func (c Comparison) Acceptable() error {
	if c.Previous == 0 {
		return nil
	}
	if float64(c.Remaining) < minRemainingShare*float64(c.Previous) {
		return fmt.Errorf("%d of %d previous companies remain, below %.0f%%", c.Remaining, c.Previous, 100*minRemainingShare)
	}
	if float64(c.LostRelease) > maxLostShare*float64(c.Remaining) {
		return fmt.Errorf("%d of %d companies lost a release, above %.0f%%", c.LostRelease, c.Remaining, 100*maxLostShare)
	}
	return nil
}

// ParseDate reads an ISO date as midnight UTC.
func ParseDate(value string) (time.Time, error) {
	return time.Parse(time.DateOnly, value)
}
