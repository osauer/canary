// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Seams for tests in other packages. Production code never calls them.

// KeepQuoteForTest keeps q as the last quote read for a contract id, now.
func (d *Directory) KeepQuoteForTest(conID int, q rpc.BondQuote) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.quotes == nil {
		d.quotes = map[int]bondQuoteEntry{}
	}
	d.quotes[conID] = bondQuoteEntry{quote: q, at: d.clock()}
}

// IdentifierForTest completes a made-up ISIN (11 characters) or CUSIP (8)
// with its check digit.
func IdentifierForTest(prefix string) string {
	for d := range 10 {
		if id := prefix + strconv.Itoa(d); ibkrlib.ValidISIN(id) || ibkrlib.ValidCUSIP(id) {
			return id
		}
	}
	panic("no check digit completes " + prefix)
}

// FetchForTest adapts a test source that returns no lookup trace.
func FetchForTest(f func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error)) func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error) {
	return func(ctx context.Context, r ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, *ibkrlib.BondLookupTrace, error) {
		lines, err := f(ctx, r)
		return lines, nil, err
	}
}

// LineForTest is a zero-coupon line issued 91 days before it matures. Its
// size rules follow the units: one bond of 1,000 face for USD and EUR (a
// Bubill's line reads min_size 1, as proven), 1,000 of face in steps of
// 1,000 elsewhere. A USD line is a Treasury bill, which IBKR lists as BILL; a
// EUR line is a Bubill or BTF resolved as BOND.
func LineForTest(conID int, id, ccy string, maturity time.Time) ibkrlib.BondContractDetails {
	line := ibkrlib.BondContractDetails{ConID: conID, Symbol: "SYNTHB", SecType: "BOND", CUSIPField: id, Currency: ccy,
		Maturity: maturity.Format("20060102"), IssueDate: maturity.AddDate(0, 0, -91).Format("20060102"), Exchange: "SMART",
		MinTick: 0.0001, MinSize: 1000, SizeIncrement: 1000, Complete: true, SecIDs: map[string]string{}}
	switch ccy {
	case "USD":
		line.MinSize, line.SizeIncrement, line.SecType = 1, 1, "BILL"
	case "EUR":
		line.MinSize, line.SizeIncrement = 1, 1
	}
	if ibkrlib.ValidISIN(id) {
		line.SecIDs["ISIN"] = id
	} else {
		line.SecIDs["CUSIP"] = id
	}
	// Broker-owned synthetic hours: weekday windows, including the preview
	// rig's May clock and the sweep planner's September clock.
	line.TimeZoneID = "UTC"
	var windows []string
	for _, start := range []time.Time{time.Date(2026, 5, 25, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)} {
		for i := range 8 {
			day := start.AddDate(0, 0, i)
			if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
				continue
			}
			open, close := "0700", "1530"
			if ccy == "USD" {
				open, close = "1200", "2100"
			}
			windows = append(windows, day.Format("20060102")+":"+open+"-"+close)
		}
	}
	line.LiquidHours = strings.Join(windows, ";")
	return line
}

func QuoteForTest(ask float64) rpc.BondQuote {
	bid := ask - 0.02
	return rpc.BondQuote{Bid: &bid, Ask: &ask, BidYield: new(4.1), DataType: "live", Fresh: true, PriceConvention: rpc.BondPriceConventionPer100}
}
