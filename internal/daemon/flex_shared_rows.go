// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// flexSharedRows holds one copy of each distinct trade and conversion rate
// the retained statements state. Year-to-date reports repeat the rows of every
// earlier report, so without it memory grows with the number of files times
// the length of the year. The lists are keyed by record ID and hold every
// version the files state: rows are shared only when every field is equal, so
// a corrected row stays beside the one it corrects.
type flexSharedRows struct {
	trades  map[string][]*flexstmt.Trade
	fxRates map[string][]*flexstmt.FXRate
}

func newFlexSharedRows() *flexSharedRows {
	return &flexSharedRows{trades: map[string][]*flexstmt.Trade{}, fxRates: map[string][]*flexstmt.FXRate{}}
}

// share points the statements' rows at the retained copies and retains the
// rows it has not seen. Statements already shared are read, never written:
// earlier readers still hold them.
func (r *flexSharedRows) share(statements []flexstmt.Statement) {
	for _, statement := range statements {
		for i, row := range statement.Trades {
			if known := sharedFlexRow(r.trades, row.RecordID, row); known != row {
				statement.Trades[i] = known
			}
		}
		for i, row := range statement.FXRates {
			if known := sharedFlexRow(r.fxRates, row.RecordID, row); known != row {
				statement.FXRates[i] = known
			}
		}
	}
}

func sharedFlexRow[T any](retained map[string][]*T, id string, row *T) *T {
	for _, known := range retained[id] {
		if known == row || reflect.DeepEqual(known, row) {
			return known
		}
	}
	retained[id] = append(retained[id], row)
	return row
}
