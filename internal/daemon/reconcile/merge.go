// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Merged is what every retained statement of one account says together.
type Merged struct {
	Flows            []riskcapital.ReconFlow
	Exceptions       []rpc.ReconException
	EquityByDay      map[string]flexstmt.EquityRow
	StatementByDay   map[string]flexstmt.Statement // the day's closing basis: newest statement with a single-day FX snapshot
	ClassifiedCounts map[string]int
	StatementAsOf    time.Time // newest generation, as an instant (GeneratedInstant)
	CoverageFrom     time.Time
	CoverageTo       time.Time
}

// Merge folds all retained Flex statements into the
// restatement-aware flow, exception, and equity inputs shared by the live
// recon report and the full-window backtest. A newer broker generation wins;
// for the same generation, the most recently retained query result wins. A
// later download of an older broker generation must never roll a correction
// back.
func Merge(statements []flexstmt.Statement) Merged {
	statements = append([]flexstmt.Statement(nil), statements...)
	sort.SliceStable(statements, func(i, j int) bool {
		return statements[i].WhenGenerated.After(statements[j].WhenGenerated)
	})
	merged := Merged{
		EquityByDay:      make(map[string]flexstmt.EquityRow),
		StatementByDay:   make(map[string]flexstmt.Statement),
		ClassifiedCounts: make(map[string]int),
	}
	seenLine := make(map[string]bool)
	for _, st := range statements {
		if generated := flexstmt.GeneratedInstant(st.WhenGenerated); generated.After(merged.StatementAsOf) {
			merged.StatementAsOf = generated
		}
		if merged.CoverageFrom.IsZero() || st.FromDate.Before(merged.CoverageFrom) {
			merged.CoverageFrom = st.FromDate
		}
		if st.ToDate.After(merged.CoverageTo) {
			merged.CoverageTo = st.ToDate
		}
		for _, c := range st.Cash {
			if seenLine[c.ID] {
				continue
			}
			seenLine[c.ID] = true
			switch {
			case c.Category == flexstmt.CategoryFlow && c.AmountBase != nil:
				merged.Flows = append(merged.Flows, riskcapital.ReconFlow{ID: c.ID, Type: c.Type, Desc: c.Description, ValueDate: c.ValueDate, AmountBase: *c.AmountBase})
			case c.Category == flexstmt.CategoryFlow:
				merged.Exceptions = append(merged.Exceptions, rpc.ReconException{LineID: c.ID, Category: rpc.ReconUncategorized, Type: c.Type,
					Description: c.Description, ValueDate: c.ValueDate, Note: "flow line without a usable base amount"})
			case c.Category == flexstmt.CategoryClassified:
				merged.ClassifiedCounts[c.Type]++
			case c.Category == flexstmt.CategoryUncategorized:
				amt := c.AmountBase
				merged.Exceptions = append(merged.Exceptions, rpc.ReconException{LineID: c.ID, Category: rpc.ReconUncategorized, Type: c.Type,
					Description: c.Description, ValueDate: c.ValueDate, AmountBase: amt, Note: "unknown statement line type; classify or dismiss"})
			}
		}
		for _, t := range st.Transfers {
			if seenLine[t.ID] {
				continue
			}
			seenLine[t.ID] = true
			if t.AmountBase == nil {
				merged.Exceptions = append(merged.Exceptions, rpc.ReconException{LineID: t.ID, Category: rpc.ReconUncategorized, Type: "Transfer " + t.Direction,
					Description: t.Description, ValueDate: t.Date, Note: "transfer without a computable base value"})
				continue
			}
			amount := *t.AmountBase
			if t.Direction == "OUT" && amount > 0 {
				amount = -amount
			}
			merged.Flows = append(merged.Flows, riskcapital.ReconFlow{ID: t.ID, Type: "Transfer " + t.Direction, Desc: t.Description, ValueDate: t.Date, AmountBase: amount})
		}
		for _, e := range st.Equity {
			// Account remains part of the winner key even though callers filter
			// before merge. This prevents a future unfiltered helper from
			// silently letting one sibling's same-day row replace another's.
			key := strings.ToUpper(strings.TrimSpace(st.AccountID)) + "\x00" + e.ReportDate.Format("2006-01-02")
			if _, ok := merged.EquityByDay[key]; !ok {
				merged.EquityByDay[key] = e
			}
			// The closing basis is the newest statement that carries one for
			// the day: the broker's single-day query. Its 35-day and
			// year-to-date windows share the day's equity row but not its
			// closing FX, and the window is generated last.
			if _, ok := merged.StatementByDay[key]; !ok && st.FX != nil && st.FX.SingleDay && st.FX.Reason == "" && st.FX.Day == e.ReportDate.Format("2006-01-02") {
				merged.StatementByDay[key] = st
			}
		}
	}
	return merged
}

// EquityDayTotals projects the account-keyed statement equity rows onto
// their calendar days for the capital replay; the statement pool was
// already filtered to the reconciliation scope before the merge.
func EquityDayTotals(rows map[string]flexstmt.EquityRow) map[string]float64 {
	if len(rows) == 0 {
		return nil
	}
	out := make(map[string]float64, len(rows))
	for _, row := range rows {
		out[row.ReportDate.Format("2006-01-02")] = row.TotalBase
	}
	return out
}
