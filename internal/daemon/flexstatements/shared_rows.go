// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"reflect"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// sharedRows holds one copy of each distinct trade and conversion rate
// the retained statements state. Year-to-date reports repeat the rows of every
// earlier report, so without it memory grows with the number of files times
// the length of the year. The lists are keyed by record ID and hold every
// version the files state: rows are shared only when every field is equal, so
// a corrected row stays beside the one it corrects.
type sharedRows struct {
	trades  map[string][]*flexstmt.Trade
	fxRates map[string][]*flexstmt.FXRate
}

func newSharedRows() *sharedRows {
	return &sharedRows{trades: map[string][]*flexstmt.Trade{}, fxRates: map[string][]*flexstmt.FXRate{}}
}

// share points the statements' rows at the retained copies and retains the
// rows it has not seen. Statements already shared are read, never written:
// earlier readers still hold them.
func (r *sharedRows) share(statements []flexstmt.Statement) {
	for _, statement := range statements {
		for i, row := range statement.Trades {
			if known := sharedRow(r.trades, row.RecordID, row); known != row {
				statement.Trades[i] = known
			}
		}
		for i, row := range statement.FXRates {
			if known := sharedRow(r.fxRates, row.RecordID, row); known != row {
				statement.FXRates[i] = known
			}
		}
	}
}

func sharedRow[T any](retained map[string][]*T, id string, row *T) *T {
	for _, known := range retained[id] {
		if known == row || reflect.DeepEqual(known, row) {
			return known
		}
	}
	retained[id] = append(retained[id], row)
	return row
}
