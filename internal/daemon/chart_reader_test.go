// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// testCharts is a reader without a store, a broker or a session, that writes
// what it logs from level on to log.
func testCharts(log io.Writer, level string) *chartReader {
	h := &chartReader{
		Cache:       &marketDataCache{},
		Route:       routeForTest,
		ContractIDs: true,
		Fetch: func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
			return nil, ibkrlib.ErrIBKRUnavailable
		},
		HoldSession: func() func() bool { return func() bool { return false } },
		JoinsOutage: func(string) bool { return false },
		BarFarmDown: func() bool { return false },
	}
	if log != nil {
		logCharts(h, log, level)
	}
	return h
}

func logCharts(h *chartReader, log io.Writer, level string) {
	at := func(name string) func(string, ...any) {
		levels := []string{"debug", "info", "warn"}
		rank := func(l string) int { return strings.Index(strings.Join(levels, " "), l) }
		return func(format string, args ...any) {
			if rank(name) >= rank(level) {
				fmt.Fprintf(log, "level=%s msg=%q\n", strings.ToUpper(name), fmt.Sprintf(format, args...))
			}
		}
	}
	h.Debugf, h.Infof, h.Warnf = at("debug"), at("info"), at("warn")
}

// routeForTest routes a stock where nothing else is named, as the daemon does
// for a US listing.
func routeForTest(in rpc.ContractParams) (ibkrlib.Contract, rpc.ContractParams, bool, error) {
	c := in
	c.Symbol, c.SecType, c.Exchange, c.Currency = strings.ToUpper(strings.TrimSpace(c.Symbol)), strings.ToUpper(c.SecType), strings.ToUpper(c.Exchange), strings.ToUpper(c.Currency)
	if c.SecType == "" {
		c.SecType = "STK"
	}
	return ibkrlib.Contract{ConID: c.ConID, Symbol: c.Symbol, SecType: c.SecType, Exchange: c.Exchange, PrimaryExch: c.PrimaryExch, Currency: c.Currency, LocalSymbol: c.LocalSymbol, TradingClass: c.TradingClass, Expiry: c.Expiry}, c, true, nil
}

// fetchMarketHistory composes acquisition and selection around the broker reader;
// the reader owns exact contract resolution and session continuity.
func fetchMarketHistory(ctx context.Context, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error)) (*rpc.MarketHistoryResult, error) {
	return readMarketHistoryBars(ctx, routeForTest, p, tailDays, now, fetch, false)
}
