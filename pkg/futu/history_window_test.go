// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package futu

import (
	"strings"
	"testing"
	"time"

	trdcommon "github.com/osauer/canary/v5/pkg/futu/internal/pb/trd_common"
)

// A market without a zone of its own refuses a bounded window rather than
// guess one, and still takes an unbounded one. Every zone in the table loads.
func TestHistoryWindowsNeedAKnownZone(t *testing.T) {
	at := time.Date(2026, 11, 5, 14, 30, 0, 0, time.UTC)
	header := func(market trdcommon.TrdMarket) []*trdcommon.TrdHeader {
		return []*trdcommon.TrdHeader{{TrdMarket: new(int32(market))}}
	}
	for market := range marketZones {
		if _, err := historyWindows(header(market), at, at); err != nil {
			t.Errorf("%s: %v", market, err)
		}
	}
	for _, market := range []trdcommon.TrdMarket{trdcommon.TrdMarket_TrdMarket_Futures, trdcommon.TrdMarket_TrdMarket_Futures_Simulate_US, trdcommon.TrdMarket_TrdMarket_Crypto, 9999} {
		if _, err := historyWindows(header(market), at, time.Time{}); err == nil || !strings.Contains(err.Error(), "time zone") {
			t.Errorf("%s: err = %v, want a time zone refusal", market, err)
		}
		windows, err := historyWindows(header(market), time.Time{}, time.Time{})
		if err != nil || len(windows) != 1 || windows[0].GetBeginTime() != "" || windows[0].GetEndTime() != "" {
			t.Errorf("%s without bounds: %+v %v", market, windows, err)
		}
	}
}
