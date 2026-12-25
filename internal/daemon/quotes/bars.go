// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func needsFallback(q *rpc.Quote) bool {
	if q == nil {
		return false
	}
	return q.Price == nil &&
		q.Bid == nil &&
		q.Ask == nil &&
		q.Last == nil &&
		q.Mark == nil
}

func needsClosedMarketContext(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil || marketIsOpen(q, market) {
		return false
	}
	if q.Last != nil {
		return false
	}
	return q.Mark != nil || q.PrevClose != nil || q.Bid != nil || q.Ask != nil
}

func needsContext(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil {
		return false
	}
	if needsFallback(q) || needsClosedMarketContext(q, market) {
		return true
	}
	if marketIsOpen(q, market) {
		return false
	}
	return q.RegularClose == nil ||
		q.DayHigh == nil ||
		q.DayLow == nil ||
		q.Week52High == nil ||
		q.Week52Low == nil ||
		q.AvgVolume == nil
}

// BarsMarket names the calendar whose daily bars a quote needs, if
// any. A US cash index has no session calendar of its own, but outside the
// US equity session IBKR's close tick on it is that day's own close, so its
// change read zero (VIX 0.00%). Its regular close and the close
// before it then come from the daily bars, dated by the US equity close, as
// an ETF's do. Inside the session its quote is current and needs none.
func BarsMarket(q *rpc.Quote, market marketcal.Market, hasSessionMarket bool) (marketcal.Market, bool) {
	if needsBars(q, market, hasSessionMarket) {
		return market, true
	}
	if q != nil && !hasSessionMarket && isUSCashIndex(q.Contract) && q.RegularClose == nil &&
		!marketIsOpen(q, marketcal.MarketUSEquity) {
		return marketcal.MarketUSEquity, true
	}
	return market, false
}

func isUSCashIndex(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "IND") && strings.EqualFold(strings.TrimSpace(c.Currency), "USD")
}

func needsBars(q *rpc.Quote, market marketcal.Market, hasSessionMarket bool) bool {
	if !hasSessionMarket {
		return needsFallback(q)
	}
	return needsContext(q, market)
}

// BarsValidUntil is when a market's completed-session bars stop
// being current. During a session they are kept a minute, since the last bar
// is still moving. For fifteen minutes after a close they are kept only until
// that settle window ends, so the new session's bar is read once it is final.
// Otherwise they stand until the next regular close. An unknown calendar
// yields zero.
func BarsValidUntil(market marketcal.Market, now time.Time) time.Time {
	if market == "" {
		return time.Time{}
	}
	last, current, ok := marketcal.LastCompletedSession(now, market)
	if !ok {
		return time.Time{}
	}
	if current.IsOpen {
		return now.Add(time.Minute)
	}
	if settled := last.Close.Add(15 * time.Minute); now.Before(settled) {
		return settled
	}
	next := current.Close
	if !next.After(now) && current.NextClose != nil {
		next = *current.NextClose
	}
	if !next.After(now) {
		return time.Time{}
	}
	return next
}

// FetchBars reads the settled daily bars of the contract a quote names, by bare
// symbol when its exact contract fails and the symbol can be re-routed.
func FetchBars(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, timeout time.Duration, lookbackDays int) ([]ibkrlib.HistoricalBar, error) {
	if c == nil || q == nil || q.Symbol == "" {
		return nil, fmt.Errorf("quote missing symbol")
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, barsTimeout(timeout))
	defer cancel()
	bars, err := c.FetchHistoricalDailyBarsWithContract(fallbackCtx, historicalContract(q), lookbackDays, 0)
	if err != nil && retriesBySymbol(q.Contract.SecType, err) {
		bars, err = c.FetchHistoricalDailyBars(fallbackCtx, q.Symbol, lookbackDays, 0)
	}
	return dailybars.Settled(bars, q.Contract.Exchange, q.Contract.PrimaryExch, time.Now()), err
}

// retriesBySymbol reports whether a failed routed history read is
// worth repeating by bare symbol. The symbol classifier knows a few indices
// and otherwise assumes a SMART-routed stock, so it can only re-route a
// stock; and a broker that has just said it has no definition for the
// contract, or a name marked inactive, is not asked the same question twice.
func retriesBySymbol(secType string, err error) bool {
	if secType = strings.ToUpper(strings.TrimSpace(secType)); secType != "" && secType != "STK" {
		return false
	}
	return !errors.Is(err, ibkrlib.ErrContractNoDefinition) && !errors.Is(err, ibkrlib.ErrSymbolInactive)
}

func historicalContract(q *rpc.Quote) ibkrlib.Contract {
	if q == nil {
		return ibkrlib.Contract{}
	}
	c := ibkrlib.Contract{
		ConID:        q.Contract.ConID,
		Symbol:       q.Contract.Symbol,
		SecType:      q.Contract.SecType,
		Exchange:     q.Contract.Exchange,
		PrimaryExch:  q.Contract.PrimaryExch,
		Currency:     q.Contract.Currency,
		LocalSymbol:  q.Contract.LocalSymbol,
		TradingClass: q.Contract.TradingClass,
	}
	if c.Symbol == "" {
		c.Symbol = q.Symbol
	}
	if c.SecType == "" {
		c.SecType = "STK"
	}
	switch strings.ToLower(strings.TrimSpace(q.Contract.Market)) {
	case "de", "germany", "xetra", "ibis":
		if c.Exchange == "" {
			c.Exchange = "SMART"
		}
		if c.PrimaryExch == "" {
			c.PrimaryExch = "IBIS"
		}
		if c.Currency == "" {
			c.Currency = "EUR"
		}
	case "uk", "london", "lse":
		if c.Exchange == "" {
			c.Exchange = "SMART"
		}
		if c.PrimaryExch == "" {
			c.PrimaryExch = "LSE"
		}
		if c.Currency == "" {
			c.Currency = "GBP"
		}
	}
	return c
}

func barsTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 5 * time.Second
	}
	if timeout > 5*time.Second {
		return 5 * time.Second
	}
	return timeout
}

// FillFromBars fills what the ticks left out from daily bars: the regular close,
// the close before it, the day's range, the 52-week range and volume.
func FillFromBars(q *rpc.Quote, market marketcal.Market, bars []ibkrlib.HistoricalBar) {
	if q == nil || len(bars) == 0 {
		return
	}
	last := bars[len(bars)-1]
	if last.Close <= 0 {
		return
	}
	regularClose := last.Close
	q.RegularClose = &regularClose
	if t := CloseForBar(market, last, q.AsOf); !t.IsZero() {
		q.RegularCloseAt = t
	}
	hasQuote := q.Last != nil || q.Mark != nil || q.Bid != nil || q.Ask != nil
	if hasQuote {
		q.PrevClose = &regularClose
	}
	if q.Last == nil && q.Bid == nil && q.Ask == nil {
		price := regularClose
		q.Price = &price
		q.PriceSource = "historical_close"
		q.DataType = rpc.MarketDataFrozen
		q.PriceAt = q.RegularCloseAt
	}
	if last.High > 0 && q.DayHigh == nil {
		v := last.High
		q.DayHigh = &v
	}
	if last.Low > 0 && q.DayLow == nil {
		v := last.Low
		q.DayLow = &v
	}
	if last.Volume > 0 && q.Volume == nil {
		v := last.Volume
		q.Volume = &v
	}
	if len(bars) >= 2 {
		prev := bars[len(bars)-2].Close
		if prev > 0 {
			q.PriorRegularClose = &prev
			if !hasQuote {
				q.PrevClose = &prev
			}
		}
	}
	if lo, hi := barRange(bars, 252); lo > 0 && hi > 0 && (q.Week52Low == nil || q.Week52High == nil) {
		q.Week52Low = &lo
		q.Week52High = &hi
	}
	if avg := averageVolume(bars, 30); avg > 0 && q.AvgVolume == nil {
		q.AvgVolume = &avg
	}
}

func closeForDate(market marketcal.Market, date string, at time.Time) time.Time {
	date = normalizeHistoricalDate(date)
	if date == "" && !at.IsZero() {
		date = at.Format("2006-01-02")
	}
	if date == "" {
		return time.Time{}
	}
	return marketcal.SessionClose(market, date)
}

// CloseForBar is the market's close on a bar's date, else the bar's own time.
func CloseForBar(market marketcal.Market, bar ibkrlib.HistoricalBar, at time.Time) time.Time {
	if t := closeForDate(market, bar.Date, at); !t.IsZero() {
		return t
	}
	if !bar.Time.IsZero() {
		if t := closeForDate(market, bar.Time.Format("2006-01-02"), at); !t.IsZero() {
			return t
		}
		return bar.Time
	}
	return time.Time{}
}

func normalizeHistoricalDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if fields := strings.Fields(raw); len(fields) > 0 {
		raw = fields[0]
	}
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return raw
}

// barRange is the lowest low and highest high of the last n bars, or of all when
// there are fewer.
func barRange(bars []ibkrlib.HistoricalBar, n int) (float64, float64) {
	if n <= 0 || len(bars) < n {
		n = len(bars)
	}
	start := len(bars) - n
	var lo, hi float64
	for _, b := range bars[start:] {
		if b.Low > 0 && (lo == 0 || b.Low < lo) {
			lo = b.Low
		}
		if b.High > hi {
			hi = b.High
		}
	}
	return lo, hi
}

// averageVolume is the mean volume of those of the last n bars that traded.
func averageVolume(bars []ibkrlib.HistoricalBar, n int) int64 {
	if n <= 0 || len(bars) < n {
		n = len(bars)
	}
	start := len(bars) - n
	var sum int64
	var count int64
	for _, b := range bars[start:] {
		if b.Volume <= 0 {
			continue
		}
		sum += b.Volume
		count++
	}
	if count == 0 {
		return 0
	}
	return sum / count
}
