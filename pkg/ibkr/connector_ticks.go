// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// handleTickPrice processes tick price updates.
// Accepts [msgID, version, reqID, tickType, price, ...] and updates the
// associated subscription (bid/ask/last) and freshness timestamp.
func (c *Connector) handleTickPrice(fields []string) {
	// Format: [msgID, version, reqID, tickType, price, ...]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	priceStr := strings.TrimSpace(fields[4])
	// Parse reqID with validation. strconv.Atoi is ~10× cheaper than
	// fmt.Sscanf on this per-tick hot path (no reflection, no format
	// machinery) — the field is a small ASCII integer.
	reqID, err := strconv.Atoi(reqIDStr)
	if err != nil || reqID == 0 {
		marketDataLogger.Warnf("Invalid reqID in tick price: %q (error: %v)", reqIDStr, err)
		return
	}

	// Find the symbol for this request ID
	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()

	// Parse tickType with validation
	tickType, err := strconv.Atoi(tickTypeStr)
	if err != nil {
		if exists {
			marketDataLogger.Warnf("Invalid tickType in tick price for reqID %d: %q (error: %v)", reqID, tickTypeStr, err)
		}
		return
	}

	// Handle empty price payload (IBKR sends blank string for stale ticks)
	if priceStr == "" {
		if exists {
			c.subMu.Lock()
			if sub, ok := c.subscriptions[symbol]; ok {
				sub.LastTime = time.Now()
				sub.LastTickAt = sub.LastTime
			}
			c.subMu.Unlock()
		}
		return
	}

	// Parse price with validation
	price, err := strconv.ParseFloat(priceStr, 64)
	if err != nil {
		if exists {
			marketDataLogger.Warnf("Invalid price in tick price for reqID %d: %q (error: %v)", reqID, priceStr, err)
		}
		return
	}

	if !exists {
		// Unknown reqID - might be from previous session or automatic subscription
		// ReqID 6 appears to be an automatic subscription from IBKR for account positions
		if reqID != 6 {
			marketDataLogger.Debugf("Received tick for unknown reqID %d", reqID)
		}
		return
	}

	// If this tick belongs to an option reqID, capture the option quote
	// caches and the option subscription snapshot. Do not fall through to
	// the regular path: gamma fan-outs can touch thousands of option legs,
	// and the regular path logs every important bid/ask tick.
	c.optMu.RLock()
	optSym, isOptionReq := c.optReqIDs[reqID]
	c.optMu.RUnlock()
	if isOptionReq {
		c.recordOptionTickPrice(optSym, tickType, price)
		return
	}

	// Log all market data for debugging with comprehensive tick type mapping
	tickTypeName, isImportantTick := tickPriceName(tickType)
	if tickType == 225 {
		marketDataLogger.Infof("%s AUCTION DATA received (tick 225): %.2f", symbol, price)
	}

	// Log important ticks only if price > 0
	if (isImportantTick || tickType == 225) && price > 0 {
		marketDataLogger.Debugf("%s %s: %.2f", symbol, tickTypeName, price)
	}
	c.recordTickPrice(reqID, symbol, tickType, price)
}

// recordOptionTickPrice stores an option contract's price tick in its
// subscription and in the per-contract quote caches. A price that is not
// positive only refreshes the subscription's tick time.
func (c *Connector) recordOptionTickPrice(optSym string, tickType int, price float64) {
	c.subMu.Lock()
	if sub, ok := c.subscriptions[optSym]; ok {
		observedAt := time.Now()
		sub.LastTime = observedAt
		sub.LastTickAt = observedAt
		if price > 0 {
			sub.LastPriceTickAt = observedAt
			stampDisplayPrice(sub, tickType, observedAt)
			sub.Observed = true
			switch tickType {
			case 1, 66:
				sub.Bid = price
			case 2, 67:
				sub.Ask = price
			case 4, 68:
				sub.LastPrice = price
			case 9, 75:
				sub.PrevClose = price
			case 37:
				sub.MarkPrice = price
			}
		}
	}
	c.subMu.Unlock()

	if price > 0 {
		c.optMu.Lock()
		switch tickType {
		case 1, 66:
			c.optQuoteBid[optSym] = price
		case 2, 67:
			c.optQuoteAsk[optSym] = price
		case 9, 75:
			// Per-contract previous close (the option's own prior settle,
			// NOT the underlying's). Used for option-level daily P&L
			// attribution; without this, callers fall back to the
			// underlying's prev close which is meaningless for an option.
			c.optPrevClose[optSym] = price
		}
		c.optMu.Unlock()
	}
}

// tickPriceName names a price tick type for the log, and reports whether it
// is one of the bid, ask, last and mark ticks that are logged.
func tickPriceName(tickType int) (name string, important bool) {
	switch tickType {
	case 1:
		return "bid", true
	case 2:
		return "ask", true
	case 4:
		return "last", true
	case 6:
		return "high", false
	case 7:
		return "low", false
	case 9:
		return "close", false
	case 14:
		return "open", false
	case 15:
		return "low_13_weeks", false
	case 16:
		return "high_13_weeks", false
	case 17:
		return "low_26_weeks", false
	case 18:
		return "high_26_weeks", false
	case 19:
		return "low_52_weeks", false
	case 20:
		return "high_52_weeks", false
	case 37:
		return "mark_price", true
	case 66:
		return "delayed_bid", true
	case 67:
		return "delayed_ask", true
	case 68:
		return "delayed_last", true
	case 72:
		return "delayed_high", false
	case 73:
		return "delayed_low", false
	case 75:
		return "delayed_close", false
	case 76:
		return "delayed_open", false
	case 221:
		return "mark_price_slow", false
	case 225:
		return "auction_data", false
	case 232:
		return "last_yield", false
	case 233:
		return "rt_volume", false
	default:
		return fmt.Sprintf("tick_%d", tickType), false
	}
}

// recordTickPrice stores a price tick in the subscription it was requested
// for. A tick for a request the subscription has since replaced is dropped; a
// bond's yield is kept apart from its prices; a price that is not positive and
// finite only refreshes the tick time.
func (c *Connector) recordTickPrice(reqID int, symbol string, tickType int, price float64) {
	c.subMu.Lock()
	defer c.subMu.Unlock()

	sub, exists := c.subscriptions[symbol]
	if !exists || sub.ReqID != reqID {
		return
	}
	// A bond's yield arrives as a price tick; it is never a price.
	if isBondYieldTick(tickType) {
		sub.recordBondYield(tickType, price)
		sub.LastTime = time.Now()
		sub.LastTickAt = sub.LastTime
		return
	}

	// Validate price before updating: reject zero and negative prices to prevent
	// overwriting valid prices with "no quote available" indicators from IBKR.
	// Exception: Very small but positive prices (e.g., 0.0001 for penny stocks) are allowed.
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		// Update LastTime to show we received a tick, but don't update the price
		sub.LastTime = time.Now()
		sub.LastTickAt = sub.LastTime
		return
	}

	quotePrice := c.noteQuoteTickLocked(sub, symbol, tickType)
	setTickPrice(sub, tickType, price)
	observedAt := time.Now()
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
	if quotePrice {
		sub.LastPriceTickAt = observedAt
	}
	stampDisplayPrice(sub, tickType, observedAt)
}

// noteQuoteTickLocked updates what is known of the subscription's data
// (observed, delayed, live again) from a valid price tick, and reports whether
// the tick is a quote price. The caller holds subMu.
func (c *Connector) noteQuoteTickLocked(sub *Subscription, symbol string, tickType int) (quotePrice bool) {
	// Statistics such as a 52-week high cannot establish a usable quote or
	// finish a live probe. Retain the previous priced observation until then.
	switch tickType {
	case 1, 2, 4, 9, 37, 66, 67, 68, 75:
		quotePrice = true
		sub.Observed = true
		sub.previousQuote = nil
	}
	if tickType >= 66 && tickType <= 76 {
		sub.delayedTicks = true
	}
	if quotePrice && sub.delayedFallback {
		c.recordDelayedQuoteAvailable(symbol)
	}
	if quotePrice && !sub.delayedTicks && c.subscriptionDataType(sub) == 1 {
		sub.fallbackRefusal = nil
		c.absenceMu.Lock()
		delete(c.mktDataAbsent, symbol)
		c.absenceMu.Unlock()
		if sub.liveRetryTimer != nil {
			sub.liveRetryTimer.Stop()
		}
	}
	return quotePrice
}

// setTickPrice writes the price to the subscription field its tick type names.
//
// Tick types: 1=bid, 2=ask, 4=last, 6=high, 7=low, 9=close, 14=open.
// Delayed subscriptions use 66/67/68/72/73/75/76 for the same fields.
// Close (9) is yesterday's regular-session close — the anchor for
// change-vs-prev-close. IBKR sends it automatically once per reqMktData,
// regardless of generic-tick flags.
//
// Tick types 15-20 (week-range highs/lows) only arrive when the
// streaming subscribe asked for generic tick 165 (Misc Stats). They are
// load-bearing for the scan-row 52w column; without them the column
// would be silently blank for symbols that didn't have an explicit
// historical-bars fetch.
func setTickPrice(sub *Subscription, tickType int, price float64) {
	switch tickType {
	case 1, 66:
		sub.Bid = price
	case 2, 67:
		sub.Ask = price
	case 4, 68:
		sub.LastPrice = price
	case 6, 72:
		sub.High = price
	case 7, 73:
		sub.Low = price
	case 9, 75:
		sub.PrevClose = price
	case 14, 76:
		sub.Open = price
	case 15:
		sub.Week13Low = price
	case 16:
		sub.Week13High = price
	case 17:
		sub.Week26Low = price
	case 18:
		sub.Week26High = price
	case 19:
		sub.Week52Low = price
	case 20:
		sub.Week52High = price
	case 37:
		// Mark price — see Subscription.MarkPrice. For indices this is
		// often the only price tick the gateway sends.
		sub.MarkPrice = price
	}
}

// handleTickGeneric processes generic tick updates. The wire tick ids
// differ from the generic-tick REQUEST list ids: requesting generic tick
// 106 delivers wire tick 24 (chain-averaged option implied vol of the
// underlying), and requesting generic tick 236 delivers wire tick 46
// (shortable difficulty level) plus wire tick 89 (shortable share count,
// a tickSize — see handleTickSize). An earlier revision matched the
// request ids (106/236) here, which never appear as wire tick types, so
// both surfaces were silently dead: quote IV stayed null and borrow
// inventory reported "unknown" for every symbol.
// Wire tick 46 is deliberately not handled: its 0–3 difficulty float
// cannot feed the share-count thresholds, and storing it as a share
// count would fire false Borrow-scarce flags.
func (c *Connector) handleTickGeneric(fields []string) {
	// Expected format: [msgID, version, reqID, tickType, value]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	valueStr := fields[4]

	reqID, _ := strconv.Atoi(reqIDStr)
	tickType, _ := strconv.Atoi(tickTypeStr)
	val, _ := strconv.ParseFloat(valueStr, 64)

	// Map reqID to underlying symbol
	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()
	if !exists {
		return
	}

	switch {
	case tickType == 24 && val > 0:
		// 24 = Option Implied Volatility (averaged across the chain — the
		// "IV of the underlying" that retail platforms display), delivered
		// for the generic-tick-106 request.
		iv := val
		if iv > 1.5 { // normalize percent inputs
			iv = iv / 100.0
		}
		c.optMu.Lock()
		c.optIV[symbol] = iv
		// Generic tick 24 is not a per-contract model-computation tick. Clear
		// any prior 13/83 source stamp together with the overwritten value so
		// clock-sensitive callers cannot misclassify it as model IV.
		delete(c.optIVDataType, symbol)
		c.optMu.Unlock()
		// Also write to the per-symbol subscription so MarketDataSnapshot sees
		// it without having to consult the option-IV cache separately.
		c.subMu.Lock()
		if sub, ok := c.subscriptions[symbol]; ok {
			sub.IV = iv
			sub.LastTime = time.Now()
			sub.LastTickAt = sub.LastTime
		}
		c.subMu.Unlock()
	}
}

// handleOptionComputation processes IBKR option computation ticks (msgID 21),
// which provide implied volatility, greeks, and theoretical prices for option
// contracts.
//
// Wire format for IBKR server version ≥ MIN_SERVER_VER_PRICE_BASED_VOLATILITY
// (= 165):
//
//	[msgID, reqID, tickType, tickAttrib, impliedVol, delta, optPrice,
//	 pvDividend, gamma, vega, theta, underlyingPrice]
//
// The connection enforces serverVersion ≥ 124 (`minServerVersionRequired`),
// and current TWS / IB Gateway builds report 200+, so callers always see
// this layout. fields[1]=reqID, fields[2]=tickType, fields[3]=tickAttrib
// (option-computation flags; not consumed yet).
func (c *Connector) handleOptionComputation(fields []string) {
	// New format has 12 fields (legacy had 12 too, but the meaning shifted).
	// The trailing space in IBKR's wire-encoded frame can produce a 13th
	// empty token after Split; accept ≥ 12.
	if len(fields) < 12 {
		return
	}

	reqID, err := strconv.Atoi(fields[1])
	if err != nil {
		return
	}
	tickType, err := strconv.Atoi(fields[2])
	if err != nil {
		return
	}

	parseFloat := func(s string) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return math.NaN()
		}
		return v
	}

	// fields[3] is tickAttrib (option computation flags); not consumed yet.
	impliedVol := parseFloat(fields[4])
	delta := parseFloat(fields[5])
	optionPrice := parseFloat(fields[6])
	gamma := parseFloat(fields[8])
	vega := parseFloat(fields[9])
	theta := parseFloat(fields[10])
	underlyingPrice := parseFloat(fields[11])

	c.optMu.Lock()
	symbol, exists := c.optReqIDs[reqID]
	if !exists {
		c.optMu.Unlock()
		return
	}

	switch tickType {
	case 10, 80: // live/delayed bid computation
		if optionPrice > 0 {
			c.optQuoteBid[symbol] = optionPrice
		}
	case 11, 81: // live/delayed ask computation
		if optionPrice > 0 {
			c.optQuoteAsk[symbol] = optionPrice
		}
	case 13, 83: // live/delayed model computation — canonical source for greeks
		if impliedVol > 0 {
			if impliedVol > 1.5 {
				impliedVol /= 100.0
			}
			c.optIV[symbol] = impliedVol
			if tickType == 83 {
				c.optIVDataType[symbol] = OptionModelDataTypeDelayed
			} else {
				c.optIVDataType[symbol] = OptionModelDataTypeLive
			}
		}
		// IBKR sends a NaN/sentinel-tagged Greeks row when the model hasn't
		// priced the contract yet (typical for far OTM / illiquid OOH). We
		// only commit Greeks once at least one component is sane — never
		// fabricate zeros where the model abstained.
		g, ok := c.optGreeks[symbol]
		if !ok {
			g = Greeks{}
		}
		seen := c.optGreeksSeen[symbol]
		if saneGreek(delta, 1.05) { // delta bounded by 1; tiny slack for binomial drift
			g.Delta, seen.Delta = delta, true
		}
		if saneGreek(gamma, 10) {
			g.Gamma, seen.Gamma = gamma, true
		}
		if saneGreek(theta, 1e6) {
			g.Theta, seen.Theta = theta, true
		}
		if saneGreek(vega, 1e6) {
			g.Vega, seen.Vega = vega, true
		}
		if g != (Greeks{}) {
			c.optGreeks[symbol] = g
		}
		if seen != (GreekComponents{}) {
			if c.optGreeksSeen == nil {
				c.optGreeksSeen = make(map[string]GreekComponents)
			}
			c.optGreeksSeen[symbol] = seen
		}
		if !math.IsNaN(underlyingPrice) && underlyingPrice > 0 && underlyingPrice < 1e9 {
			c.optUnderlyingPx[symbol] = underlyingPrice
		}
	}

	c.optMu.Unlock()
}

// saneGreek rejects NaN and IBKR's MaxFloat-style sentinel values that fire
// when the gateway emits a Greeks row before the model has priced the
// contract. bound is an asset-class-aware upper magnitude.
func saneGreek(v, bound float64) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	if math.Abs(v) > bound {
		return false
	}
	return true
}

// SubscriptionRejectCh returns the terminal-rejection channel for a tracked
// subscription key. The channel may receive at most one pending rejection and
// is not closed when the subscription ends. It returns nil when the key is not
// tracked or rejection signaling is unavailable; a nil channel can be used
// directly in a select to disable that case.
func (c *Connector) SubscriptionRejectCh(key string) <-chan SubscriptionRejection {
	if key == "" {
		return nil
	}
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub, ok := c.subscriptions[strings.ToUpper(key)]
	if !ok || sub == nil {
		return nil
	}
	return sub.RejectCh
}

// pushSubscriptionRejection signals fast-abort to any in-flight poller
// watching this reqID's subscription. Non-blocking: the channel is
// buffered 1 and we drop on a full buffer so the error-handler goroutine
// never stalls. The drop is benign — the consumer's first read already
// carries the abort signal, and the specific code/message of subsequent
// rejections does not matter to the poller (every terminal code means
// "this subscription will never produce ticks").
//
// Looked up via reqIDMap (the same lookup handleIBKRError already does
// for recovery routing). Subscriptions created without a channel (test
// fixtures, scaffolding) silently no-op.
func (c *Connector) pushSubscriptionRejection(reqID, code int, message string) {
	if reqID <= 0 || !isTerminalSubscriptionError(code) {
		return
	}
	c.subMu.RLock()
	var ch chan SubscriptionRejection
	if sym, ok := c.reqIDMap[reqID]; ok {
		if sub, ok := c.subscriptions[sym]; ok && sub != nil {
			ch = sub.RejectCh
		}
	}
	c.subMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- SubscriptionRejection{Code: code, Message: message}:
	default:
	}
}

// handleTickSize processes tick size updates
func (c *Connector) handleTickSize(fields []string) {
	// Format: [msgID, version, reqID, tickType, size]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	sizeStr := fields[4]

	reqID, _ := strconv.Atoi(reqIDStr)
	tickType, _ := strconv.Atoi(tickTypeStr)
	size, ok := parseTickSize(c.ServerVersion(), tickType, sizeStr)
	if !ok {
		return
	}

	// Update subscription data based on tick type
	c.subMu.Lock()
	defer c.subMu.Unlock()

	symbol, exists := c.reqIDMap[reqID]
	if !exists {
		return
	}

	sub, exists := c.subscriptions[symbol]
	if !exists || sub.ReqID != reqID {
		return
	}

	// Mark observed on any size tick.
	sub.Observed = true
	observedAt := time.Now()

	// IBKR tick types: 0=BID_SIZE, 3=ASK_SIZE, 8=VOLUME (cumulative day total).
	// 21=average volume, delivered by the Misc Stats generic-tick bundle (165).
	// Delayed subscriptions use 69/70/74 for bid size / ask size / volume.
	// 5=LAST_SIZE is intentionally dropped — too noisy and not surfaced.
	// 27=callOpenInterest, 28=putOpenInterest. On option-leg subscriptions,
	// the gateway emits a zero-valued companion tick for the opposite right,
	// so only the tick matching Subscription.Right may commit OpenInt. On
	// right-less stock/ETF subscriptions these ticks are aggregate option OI;
	// no consumer reads that value from this slot, so dropping it is deliberate.
	switch tickType {
	case 0, 69:
		sub.BidSize = size
	case 3, 70:
		sub.AskSize = size
	case 8, 74:
		if size < 0 {
			return
		}
		sub.Volume = size
		sub.VolumeObserved = true
		sub.VolumeAt = observedAt
	case 21:
		sub.AvgVolume = size
	case 27:
		if sub.Right == "C" {
			sub.OpenInt = size
			sub.OpenIntObserved = true
		}
	case 28:
		if sub.Right == "P" {
			sub.OpenInt = size
			sub.OpenIntObserved = true
		}
	case 89:
		// Shortable share count, delivered for the generic-tick-236
		// request (TWS build 974+). Feeds the borrow-inventory market-
		// event flags. ShortableObserved means "a share COUNT landed" —
		// never the tick-46 difficulty level, whose 0–3 float would read
		// as ≤1000 shares and fire false Borrow-scarce flags.
		sub.ShortableShares = size
		sub.ShortableObserved = true
		sub.ShortableTickAt = observedAt
	}
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
}

// handleTickString processes IBKR tick-string updates. Tick type 45 carries
// the last timestamp as Unix seconds; tick type 233 (RTVolume) carries a
// semicolon-delimited real-time volume payload whose cumulative-volume field
// is the most reliable intraday volume source for some live subscriptions.
func (c *Connector) handleTickString(fields []string) {
	if len(fields) < 5 {
		return
	}
	reqID, err := strconv.Atoi(fields[2])
	if err != nil {
		return
	}
	tickType, err := strconv.Atoi(fields[3])
	if err != nil {
		return
	}
	value := strings.TrimSpace(fields[4])
	if value == "" {
		return
	}

	c.subMu.Lock()
	defer c.subMu.Unlock()
	symbol, exists := c.reqIDMap[reqID]
	if !exists {
		return
	}
	sub, ok := c.subscriptions[symbol]
	if !ok || sub.ReqID != reqID {
		return
	}
	priceObserved := false
	switch tickType {
	case 45, 88:
		sec, err := strconv.ParseInt(value, 10, 64)
		if err != nil || sec <= 0 {
			return
		}
		sub.LastTradeTime = time.Unix(sec, 0)
	case 233:
		last, volume, ts, ok := parseRTVolumeTick(value, c.ServerVersion())
		if !ok {
			return
		}
		if last > 0 {
			sub.LastPrice = last
			priceObserved = true
		}
		if volume > 0 {
			sub.Volume = volume
		}
		if !ts.IsZero() {
			sub.LastTradeTime = ts
		}
	default:
		return
	}
	observedAt := time.Now()
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
	if priceObserved {
		sub.LastPriceTickAt = observedAt
	}
	sub.Observed = true
}

func parseRTVolumeTick(value string, serverVersion int) (last float64, volume int64, ts time.Time, ok bool) {
	parts := strings.Split(value, ";")
	if len(parts) < 4 {
		return 0, 0, time.Time{}, false
	}
	last, _ = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if v, parsed := parseTickSize(serverVersion, 8, strings.TrimSpace(parts[3])); parsed {
		volume = v
	}
	rawTime := strings.TrimSpace(parts[2])
	if rawTime != "" {
		if n, err := strconv.ParseInt(rawTime, 10, 64); err == nil && n > 0 {
			if n > 10_000_000_000 {
				ts = time.UnixMilli(n)
			} else {
				ts = time.Unix(n, 0)
			}
		}
	}
	return last, volume, ts, last > 0 || volume > 0 || !ts.IsZero()
}

// parseTickSize reads the broker's decimal quantity without guessing a scale
// from its magnitude. Protocol 203 can report shares or lots according to the
// TWS setting; neither the server version nor a large value proves the unit.
// The existing integer read model truncates fractional quantities toward zero.
func parseTickSize(_, _ int, raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 128 {
		return 0, false
	}
	if size, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return size, size >= 0
	}
	// Enough precision for every accepted mantissa, including values near
	// MaxInt64. Float64 conversion can round a valid decimal across that bound.
	decimal, _, err := big.ParseFloat(raw, 10, 512, big.ToZero)
	if err != nil || decimal.IsInf() || decimal.Sign() < 0 || decimal.Cmp(big.NewFloat(0x1p63)) >= 0 {
		return 0, false
	}
	size, _ := decimal.Int64()
	return size, true
}
