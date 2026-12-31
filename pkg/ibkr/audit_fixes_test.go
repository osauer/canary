// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"testing"
)

func TestShouldRetryHistoricalDoesNotRetryPacingOrNotEntitled(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  *HistoricalRequestError
		want bool
	}{
		{"pacing", &HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:Historical data request pacing violation"}, false},
		{"no permissions", &HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:No market data permissions for ISLAND STK"}, false},
		{"unknown contract", &HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:Unknown contract"}, false},
		{"no data other route", &HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:HMDS query returned no data: AAPL@SMART Trades"}, true},
	}
	for _, tc := range cases {
		if got := shouldRetryHistorical(tc.err); got != tc.want {
			t.Errorf("%s: shouldRetryHistorical = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAcquireBriefQuoteDoesNotCancelExternalSubscription(t *testing.T) {
	t.Parallel()
	c := NewConnector(nil)
	c.subscriptions["SPY"] = &Subscription{Symbol: "SPY", ReqID: 101, externalReaders: 1}
	c.reqIDMap[101] = "SPY"

	release, err := c.AcquireBriefQuote(context.Background(), "SPY", nil)
	if err != nil {
		t.Fatalf("AcquireBriefQuote existing: %v", err)
	}
	release()

	c.subMu.RLock()
	sub, ok := c.subscriptions["SPY"]
	c.subMu.RUnlock()
	if !ok || sub == nil || sub.ReqID != 101 {
		t.Fatalf("AcquireBriefQuote release tore down an external subscriber's line: ok=%v sub=%+v", ok, sub)
	}
	if sub.briefReaders != 0 {
		t.Fatalf("briefReaders = %d, want 0 after release", sub.briefReaders)
	}
}
