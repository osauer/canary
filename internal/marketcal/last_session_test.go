// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import "testing"

// An empty date is no date: it must not read as today's close.
func TestSessionCloseNeedsADate(t *testing.T) {
	for _, date := range []string{"", "  ", "not a date"} {
		if got := SessionClose(MarketUSEquity, date); !got.IsZero() {
			t.Errorf("SessionClose(%q) = %s, want none", date, got)
		}
	}
	if got := SessionClose(MarketUSEquity, "2026-12-23"); got.IsZero() {
		t.Error("a trading day has no close")
	}
}
