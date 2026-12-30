// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestFlagClosedOptionSessionUsesTheOfficialCalendar(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	options := []rpc.PositionView{{Symbol: "SYNTH", Expiry: "20261016", Right: "C", Strike: 100}}

	// Thanksgiving 2026: a weekday the holiday-blind clock helper calls open.
	FlagClosedOptionSession(options, time.Date(2026, time.November, 26, 12, 0, 0, 0, newYork))
	if !HasWarning(options[0].WarningDetails, "options_closed") {
		t.Fatal("holiday session must carry the options_closed warning")
	}

	open := []rpc.PositionView{{Symbol: "SYNTH", Expiry: "20261016", Right: "C", Strike: 100}}
	FlagClosedOptionSession(open, time.Date(2026, time.August, 13, 12, 0, 0, 0, newYork))
	if HasWarning(open[0].WarningDetails, "options_closed") {
		t.Fatal("regular open session must not flag options_closed")
	}
}

// A worthless stock the broker offers to take over says how to hand it in; any
// other zero-value stock still asks for the broker's records.
func TestFlagZeroValueStocksSaysWhatTheHolderCanDo(t *testing.T) {
	const (
		handIn    = "The broker offers to buy the whole position for USD 1. To accept, place a closing order for the full quantity in TWS and sign the broker's worthless-securities agreement there. The sale cannot be undone."
		reconcile = "Reconcile the holding with broker records before using it in risk or protection workflows."
	)
	for name, tc := range map[string]struct {
		row  rpc.PositionView
		want string
	}{
		"dollar-for-lot primary exchange": {rpc.PositionView{Symbol: "SYNZ", SecType: "STK", PrimaryExch: "DOLLR4LOT", Quantity: 100}, handIn},
		"other primary exchange":          {rpc.PositionView{Symbol: "SYNY", SecType: "STK", PrimaryExch: "NYSE", Quantity: 100}, reconcile},
		"no venue":                        {rpc.PositionView{Symbol: "SYNX", SecType: "STK", Quantity: 100}, reconcile},
	} {
		t.Run(name, func(t *testing.T) {
			rows := []rpc.PositionView{tc.row}
			FlagZeroValueStocks(rows)
			if len(rows[0].WarningDetails) != 1 {
				t.Fatalf("warnings %+v, want one", rows[0].WarningDetails)
			}
			w := rows[0].WarningDetails[0]
			if w.Code != "zero_value_stock_position" || w.Action != tc.want {
				t.Fatalf("code %q action %q, want action %q", w.Code, w.Action, tc.want)
			}
		})
	}
}
