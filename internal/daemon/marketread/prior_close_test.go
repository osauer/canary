// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketread

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
)

// Without a daily bar, a leader's prior close comes from the quote's previous
// close, and says so; its prior low stays unavailable.
func TestMarketReadLeaderPriorCloseFromTheQuote(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(3)
	m.leader("AAA", new(102.0), new(101.8))
	m.src.Leaders[0].Daily = nil
	row := m.read(now).Leaders.Rows[0]
	if row.PriorClose == nil || *row.PriorClose != 100 || row.PriorCloseSource != "quote_previous_close" || row.PriorLow != nil {
		t.Fatalf("prior close from the quote: %+v", row)
	}
	m.leader("BBB", new(102.0), new(101.8))
	if row := m.read(now).Leaders.Rows[1]; row.PriorCloseSource != "daily_bar" {
		t.Errorf("prior close from the daily bar: %+v", row)
	}
}

// Before the open the index's last price is the prior close; it carries the
// prior session's close time, never the time it was read.
func TestMarketReadPriorCloseIsNotStampedWithTheReadTime(t *testing.T) {
	m := newReadMarket(t)
	before := m.session.Open.Add(-time.Hour)
	m.src.SPXQuote = &broker.BriefQuote{Last: 95, Close: 95, ObservedAt: before}
	r := m.read(before)
	if r.Index.Last == nil || !r.Index.LastAt.Equal(m.prior.Close) || r.Index.LastSource != "prior_close" {
		t.Errorf("pre-market index last: %v at %s (%s)", r.Index.Last, r.Index.LastAt, r.Index.LastSource)
	}
	// A trade time from the broker is carried as it is.
	traded := m.session.Open.Add(10 * time.Minute)
	m.src.SPXQuote = &broker.BriefQuote{Last: 96, Close: 95, ObservedAt: traded.Add(time.Minute), TradeAt: traded}
	if r := m.read(m.at(3)); !r.Index.LastAt.Equal(traded) || r.Index.LastSource != "trade" {
		t.Errorf("index last with a trade time: %s (%s)", r.Index.LastAt, r.Index.LastSource)
	}
}
