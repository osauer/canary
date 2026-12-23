// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// SchemaVersion is the version of the published list. Added fields keep it;
// a breaking change is published as a new file beside the old one.
const SchemaVersion = 1

// ListPath is where the list is published, relative to the project site.
const ListPath = "data/earnings-filings.v1.json"

// Source names where every filing in the list comes from.
const Source = "SEC EDGAR"

// The forms the list keeps. An earnings release is form 8-K exactly, with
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
// with the filings an earnings window is computed from.
type List struct {
	SchemaVersion int `json:"schema_version"`
	// BuiltAt is when the job wrote the file.
	BuiltAt time.Time `json:"built_at"`
	// ArchiveModified is the modification time of the SEC archive read.
	ArchiveModified time.Time `json:"archive_modified"`
	// FilingsThrough is the newest filing date in the archive, as a date.
	FilingsThrough string `json:"filings_through"`
	// HistoryFrom is the oldest filing date the list keeps.
	HistoryFrom string `json:"history_from"`
	Source      string `json:"source"`
	// DroppedFilings counts filings the previous list held that SEC no
	// longer lists, for companies on both lists.
	DroppedFilings int       `json:"dropped_filings"`
	Companies      []Company `json:"companies"`
}

// Company is one SEC registrant with its listed symbols and filings.
type Company struct {
	CIK      int      `json:"cik"`
	Name     string   `json:"name"`
	Symbols  []string `json:"symbols"`
	Exchange string   `json:"exchange"`
	// Category is SEC's filer category, which sets the report deadline.
	Category string `json:"category"`
	// ForeignIssuer is true when the company's annual report is a 20-F or
	// 40-F; such a company files no 10-Q and gets no window.
	ForeignIssuer bool     `json:"foreign_issuer"`
	Filings       []Filing `json:"filings"`
}

// Filing is one SEC filing. It is published as a five-element array: form,
// filing date, report date, acceptance time in UTC, accession number.
type Filing struct {
	Form      string
	Filed     string
	Report    string
	Accepted  string
	Accession string
}

// MarshalJSON writes the filing as its five-element array.
func (f Filing) MarshalJSON() ([]byte, error) {
	return json.Marshal([5]string{f.Form, f.Filed, f.Report, f.Accepted, f.Accession})
}

// UnmarshalJSON reads the five-element array.
func (f *Filing) UnmarshalJSON(data []byte) error {
	var row []string
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	if len(row) != 5 {
		return fmt.Errorf("filing has %d fields, want 5", len(row))
	}
	*f = Filing{Form: row[0], Filed: row[1], Report: row[2], Accepted: row[3], Accession: row[4]}
	return nil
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
// version, a build time in the future, dates out of order, or a company
// without a CIK or symbol.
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
	if _, err := ParseDate(l.HistoryFrom); err != nil {
		return fmt.Errorf("history_from: %w", err)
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
		previous := ""
		for _, f := range c.Filings {
			filed, err := ParseDate(f.Filed)
			if err != nil {
				return fmt.Errorf("company %d filing %s: %w", c.CIK, f.Accession, err)
			}
			if filed.After(through) {
				return fmt.Errorf("company %d filing %s filed after filings_through", c.CIK, f.Accession)
			}
			if f.Filed < previous {
				return fmt.Errorf("company %d filings out of order", c.CIK)
			}
			previous = f.Filed
		}
	}
	return nil
}

// Comparison is what a new list lost against the previous one, counted
// over the companies on both and the filings since the new list's
// HistoryFrom.
type Comparison struct {
	// Previous is the number of companies in the previous list.
	Previous int
	// Remaining is how many of those are in the new list.
	Remaining int
	// LostFiling is how many remaining companies lost or changed a filing.
	LostFiling int
	// Dropped is the number of filings lost or changed.
	Dropped int
}

// Compare counts what next lost against previous. A filing counts as lost
// when its accession number is missing from the company in next, or present
// with other fields.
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
		held := make(map[string]Filing, len(current.Filings))
		for _, f := range current.Filings {
			held[f.Accession] = f
		}
		lost := 0
		for _, f := range old.Filings {
			if f.Filed < next.HistoryFrom {
				continue
			}
			if now, ok := held[f.Accession]; !ok || now != f {
				lost++
			}
		}
		if lost > 0 {
			result.LostFiling++
			result.Dropped += lost
		}
	}
	return result
}

// The job's own limits on a new list: the run fails, and the previous list stays published, when more than 1% of
// the companies on both lists lost a filing or fewer than 95% of the
// previous companies remain. One withdrawn filing or a delisting never
// stops the list.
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
	if float64(c.LostFiling) > maxLostShare*float64(c.Remaining) {
		return fmt.Errorf("%d of %d companies lost a filing, above %.0f%%", c.LostFiling, c.Remaining, 100*maxLostShare)
	}
	return nil
}

// ParseDate reads an ISO date as midnight UTC.
func ParseDate(value string) (time.Time, error) {
	return time.Parse(time.DateOnly, value)
}
