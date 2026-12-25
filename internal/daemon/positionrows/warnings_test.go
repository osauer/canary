// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package positionrows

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
