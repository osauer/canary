// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A held option is last priced when its own market closed, while its stock
// goes on trading before the open and after the close. The positions read
// values each option at that stock price (rpc.OptionValueAtStock) so the
// owner sees, before the option's market opens, about what the line is worth
// there. It is a model estimate and says so; it decides nothing.

const (
	// optionValueAtStockModel names the method: Black-Scholes for a European
	// option with no rate and no dividend, as the gamma reads use it.
	optionValueAtStockModel = "black_scholes_european_no_rate_no_dividend"
	// optionValueAtStockModelCalibrated is the same method with its
	// volatility solved from the option's own mark at the stock's regular
	// close, so the model returns the mark there and the reported change
	// holds only the stock's move and the time passed.
	optionValueAtStockModelCalibrated = "black_scholes_european_calibrated_to_last_mark"
	// optionStockQuoteMaxAge bounds how long a remembered stock price may
	// value an option. Off-hours prints are sparse, so the bound is on when
	// the read took the quote, not on the trade's own time, which the block
	// carries.
	optionStockQuoteMaxAge = 10 * time.Minute

	optionValueNoVolatility = "no volatility reading for this option"
	optionValueExpired      = "the option is past its expiry"
	optionValueNoContract   = "the option's strike, right or expiry is not readable"
	optionValueNoModelValue = "the model returned no value at this stock price"
)

// optionStockQuote is one stock price a positions read took: the last trade,
// the broker's time of it and where that fell against the regular session.
type optionStockQuote struct {
	price float64
	at    time.Time
	phase string
	// regularClose and regularCloseAt are the stock's last regular-session
	// close and its time, the price the option's mark was struck beside;
	// zero when the quote did not carry them.
	regularClose   float64
	regularCloseAt time.Time
}

type optionStockQuoteCache struct {
	mu   sync.Mutex
	rows map[string]optionStockQuoteEntry
}

type optionStockQuoteEntry struct {
	quote  optionStockQuote
	readAt time.Time
}

// optionStockQuoteFrom reads the last-trade price of a stock quote with its
// trade clock; a close-only fallback or a quote without a trade time is not
// a price the stock traded at.
func optionStockQuoteFrom(q rpc.Quote) (optionStockQuote, bool) {
	if q.QuotePrice == nil || !positiveFinite(*q.QuotePrice) || q.TradeAt.IsZero() || q.TradePhase == "" {
		return optionStockQuote{}, false
	}
	out := optionStockQuote{price: *q.QuotePrice, at: q.TradeAt, phase: q.TradePhase}
	if q.RegularClose != nil && positiveFinite(*q.RegularClose) && !q.RegularCloseAt.IsZero() {
		out.regularClose, out.regularCloseAt = *q.RegularClose, q.RegularCloseAt
	}
	return out, true
}

func (s *Server) rememberOptionStockQuote(key string, q rpc.Quote, now time.Time) {
	if s == nil || key == "" {
		return
	}
	quote, ok := optionStockQuoteFrom(q)
	s.marketCaches.optionStockQuotes.mu.Lock()
	defer s.marketCaches.optionStockQuotes.mu.Unlock()
	if !ok {
		delete(s.marketCaches.optionStockQuotes.rows, key)
		return
	}
	if s.marketCaches.optionStockQuotes.rows == nil {
		s.marketCaches.optionStockQuotes.rows = map[string]optionStockQuoteEntry{}
	}
	s.marketCaches.optionStockQuotes.rows[key] = optionStockQuoteEntry{quote: quote, readAt: now}
}

func (s *Server) optionStockQuoteFor(key string, now time.Time) (optionStockQuote, bool) {
	s.marketCaches.optionStockQuotes.mu.Lock()
	defer s.marketCaches.optionStockQuotes.mu.Unlock()
	e, ok := s.marketCaches.optionStockQuotes.rows[key]
	if !ok || now.Sub(e.readAt) > optionStockQuoteMaxAge {
		return optionStockQuote{}, false
	}
	return e.quote, true
}

// fillOptionValueAtStock sets AtStockPrice on each option row from its
// stock's row when the stock is held too, else from the underlying quote the
// read took for an option-only name.
func (s *Server) fillOptionValueAtStock(stocks, options []rpc.PositionView, now time.Time) {
	if s == nil || len(options) == 0 {
		return
	}
	held := map[string]optionStockQuote{}
	for _, row := range stocks {
		if !rpc.PositionQuotesAsStock(row) {
			continue
		}
		key := prevCloseContractKey(rpc.ContractParams{Symbol: row.Symbol, SecType: "STK", Currency: row.Currency})
		if quote, ok := optionStockQuoteFrom(rpc.Quote{QuotePrice: row.QuotePrice, TradeAt: row.TradeAt, TradePhase: row.TradePhase, RegularClose: row.RegularClose, RegularCloseAt: row.RegularCloseAt}); ok && key != "" {
			held[key] = quote
		}
	}
	for i := range options {
		p := &options[i]
		_, key := optionUnderlyingCloseContract(*p)
		if key == "" {
			continue
		}
		quote, ok := held[key]
		if !ok {
			quote, ok = s.optionStockQuoteFor(key, now)
		}
		if ok {
			p.AtStockPrice = optionValueAtStock(*p, quote, now)
		}
	}
}

// optionValueAtStock values one held option at an off-hours stock price. It
// answers nil while the stock's last trade is in the regular session, where
// the option's own mark is the value, and when there is no stock price.
func optionValueAtStock(row rpc.PositionView, stock optionStockQuote, now time.Time) *rpc.OptionValueAtStock {
	if stock.phase != "pre_market" && stock.phase != "post_market" {
		return nil
	}
	// The expiry close and the session phases are the US equity option's.
	if !positiveFinite(stock.price) || normCcy(row.Currency) != "USD" {
		return nil
	}
	out := &rpc.OptionValueAtStock{StockPrice: stock.price, StockPriceAt: stock.at, StockPhase: stock.phase}
	isCall, isPut := row.Right == "C", row.Right == "P"
	expiry, ok := optionExpiryClose(row.Expiry)
	if !ok || !positiveFinite(row.Strike) || (!isCall && !isPut) {
		out.Unavailable = optionValueNoContract
		return out
	}
	years := expiry.Sub(now).Hours() / (365 * 24)
	if years <= 0 {
		out.Unavailable = optionValueExpired
		return out
	}
	if row.IV == nil || !positiveFinite(*row.IV) {
		out.Unavailable = optionValueNoVolatility
		return out
	}
	vol, model := *row.IV, optionValueAtStockModel
	if solved := optionVolatilityAtClose(row, stock, expiry, isCall); solved > 0 {
		vol, model = solved, optionValueAtStockModelCalibrated
	}
	value := gammastore.BSCallPrice(stock.price, row.Strike, years, vol, 0, 0)
	if isPut {
		// Put-call parity with no rate and no dividend.
		value = value - stock.price + row.Strike
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		out.Unavailable = optionValueNoModelValue
		return out
	}
	out.Value, out.Model, out.IV = &value, model, &vol
	if positiveFinite(row.Mark) {
		change := value - row.Mark
		mult := row.Multiplier
		if mult <= 0 {
			mult = 100
		}
		money := row.Quantity * float64(mult) * change
		out.Change, out.ChangeMoney = &change, &money
	}
	return out
}

// optionVolatilityAtClose solves the volatility at which the model returns
// the option's mark at the stock's regular close, or 0 when the mark, the
// close or a solution is missing.
func optionVolatilityAtClose(row rpc.PositionView, stock optionStockQuote, expiry time.Time, isCall bool) float64 {
	if !positiveFinite(row.Mark) || !positiveFinite(stock.regularClose) || stock.regularCloseAt.IsZero() {
		return 0
	}
	// The mark belongs to the last session that closed. A close the broker
	// still reports from the session before it (it rolls some time after the
	// bell) is not the price the mark was struck beside.
	last, ok := lastUSStockClose(stock.at)
	if !ok || last.Sub(stock.regularCloseAt).Abs() > time.Minute {
		return 0
	}
	years := expiry.Sub(stock.regularCloseAt).Hours() / (365 * 24)
	if years <= 0 {
		return 0
	}
	return gammastore.BSImpliedVolatility(row.Mark, stock.regularClose, row.Strike, years, 0, 0, isCall)
}

// lastUSStockClose is the close of the last regular US stock session that
// ended at or before at, looking back over a week of closed days.
func lastUSStockClose(at time.Time) (time.Time, bool) {
	cal := marketcal.New()
	for back := range 8 {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, at.AddDate(0, 0, -back))
		if err != nil {
			return time.Time{}, false
		}
		if !session.Close.IsZero() && !session.Close.After(at) {
			return session.Close, true
		}
	}
	return time.Time{}, false
}

// optionExpiryClose is 16:00 New York on the option's expiry date, the close
// a US equity option stops trading at.
func optionExpiryClose(expiry string) (time.Time, bool) {
	if len(expiry) < 8 {
		return time.Time{}, false
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation("20060102", expiry[:8], loc)
	if err != nil {
		return time.Time{}, false
	}
	return day.Add(16 * time.Hour), true
}
