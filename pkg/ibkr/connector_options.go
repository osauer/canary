// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

func (c *Connector) subscribeOption(ctx context.Context, underlying, tradingClass, expiryYMD string, strike float64, right string) (string, int, error) {
	if !c.isConnected() {
		return "", 0, ErrIBKRUnavailable
	}
	upperUnderlying := strings.ToUpper(underlying)
	upperClass := strings.ToUpper(strings.TrimSpace(tradingClass))
	if upperClass == "" {
		upperClass = upperUnderlying
	}
	key := optionMarketDataKeyForClass(upperUnderlying, upperClass, expiryYMD, right, strike)

	contract := Contract{
		Symbol:       upperUnderlying,
		SecType:      "OPT",
		Exchange:     "SMART",
		PrimaryExch:  optionUnderlyingPrimaryExchangeHint(upperUnderlying),
		Currency:     "USD",
		Expiry:       expiryYMD,
		Strike:       strike,
		Right:        strings.ToUpper(right),
		Multiplier:   100,
		TradingClass: upperClass,
	}

	binding, ready := c.CaptureSession()
	if !ready {
		return "", 0, ErrIBKRUnavailable
	}
	conn := binding.connection

	if conn.applyCachedOptionContract(&contract) {
		normalizeResolvedOptionMarketDataContract(&contract)
	} else {
		// Index options and other non-direct paths still resolve ConID before
		// reqMktData. SPX/SPXW in particular needs this cache-backed path to
		// preserve its classed contract identity.
		if err := conn.resolveOptionContract(ctx, &contract, 5*time.Second); err != nil {
			return "", 0, fmt.Errorf("resolve option %s %s %.2f%s: %w",
				contract.Symbol, contract.Expiry, contract.Strike, contract.Right, err)
		}
		normalizeResolvedOptionMarketDataContract(&contract)
	}

	// Generic ticks mirror RequestOptionsMarketData: 100=opt volume,
	// 101=opt open interest, 104=hist vol, 106=opt implied vol. For
	// individual OPT subscriptions the canonical per-strike IV source
	// is the OPTION_COMPUTATION model tick (msg 21, tickType 13) which
	// handleOptionComputation routes into optIV[OPRA_key] — readable
	// via OptionIV; 106 is documented for STK/IND (the 30-day
	// chain-averaged IV of the underlying) and is not reliably
	// delivered for option contracts, so callers must not depend on
	// subscriptions[…].IV for per-strike values. We still ask for 106
	// because it's harmless and the gateway occasionally fills it on
	// recently-traded contracts, but OptionIV is the source of truth.
	// OI ticks can be one-shot and arrive immediately after reqMktData.
	// Register the reqID before the wire send so ticks 27/28 cannot race
	// ahead of the connector routing maps.
	reqID, err := conn.requestMarketDataWithContractForEpoch(ctx, contract, OptionSubscriptionGenericTicks, false, false, binding.epoch, func(reqID int) func() {
		subscriptionRight := strings.ToUpper(strings.TrimSpace(contract.Right))
		if subscriptionRight != "" {
			subscriptionRight = subscriptionRight[:1]
		}
		c.subMu.Lock()
		c.reqIDMap[reqID] = key
		c.subscriptions[key] = &Subscription{
			Symbol:        key,
			Right:         subscriptionRight,
			ReqID:         reqID,
			LastTime:      time.Now(),
			RejectCh:      make(chan SubscriptionRejection, 1),
			optionReaders: 1, optionSession: binding, SessionEpoch: binding.epoch,
		}
		c.subMu.Unlock()
		// Route option-computation ticks (msg 21, live types 10/11/13 and
		// delayed types 80/81/83) for this
		// reqID into optIV / optQuoteMid keyed by the OPRA chain key. This is the
		// same handler path SubscribeOptionIV uses for ATM IV; per-strike chain
		// renders just need a different key so multiple strikes coexist.
		c.optMu.Lock()
		// A new wire request must prove its own observation. Cache values survive
		// ordinary unsubscribe so other readers can inspect the last row, but
		// reusing them here would let a fresh gamma fan-out accept yesterday's
		// model tick before this reqID produced anything.
		delete(c.optIV, key)
		delete(c.optIVDataType, key)
		delete(c.optQuoteBid, key)
		delete(c.optQuoteAsk, key)
		delete(c.optPrevClose, key)
		delete(c.optGreeks, key)
		delete(c.optGreeksSeen, key)
		delete(c.optUnderlyingPx, key)
		c.optReqIDs[reqID] = key
		c.optMu.Unlock()
		return func() {
			c.removePreparedOptionSubscription(key, reqID)
		}
	})
	if err != nil {
		return "", 0, err
	}
	return key, reqID, nil
}

func (c *Connector) removePreparedOptionSubscription(key string, reqID int) {
	c.subMu.Lock()
	if c.reqIDMap[reqID] == key {
		delete(c.reqIDMap, reqID)
	}
	if sub, ok := c.subscriptions[key]; ok && sub.ReqID == reqID {
		delete(c.subscriptions, key)
	}
	c.subMu.Unlock()
	c.optMu.Lock()
	if c.optReqIDs[reqID] == key {
		delete(c.optReqIDs, reqID)
	}
	c.optMu.Unlock()
}

// OptionMarketDataKey returns the normalized in-memory cache key used for an
// option line: the upper-cased underlying, the last six digits of expiryYMD
// (dashes ignored), the right, and the strike in its shortest decimal form.
// Whole-dollar strikes read as before ("100"); a fractional strike keeps its
// decimals ("102.5"), so it never shares a line with a whole-dollar neighbour.
func OptionMarketDataKey(underlying, expiryYMD, right string, strike float64) string {
	upperUnderlying := strings.ToUpper(strings.TrimSpace(underlying))
	upperRight := strings.ToUpper(strings.TrimSpace(right))
	expiryKey := strings.ReplaceAll(strings.TrimSpace(expiryYMD), "-", "")
	if len(expiryKey) > 6 {
		expiryKey = expiryKey[len(expiryKey)-6:]
	}
	// Rounding to 1e-4 first absorbs binary noise in a strike parsed or
	// computed from a decimal, so one listed strike always maps to one key.
	return upperUnderlying + "_" + expiryKey + upperRight + strconv.FormatFloat(math.Round(strike*1e4)/1e4, 'f', -1, 64)
}

func optionMarketDataKeyForClass(underlying, tradingClass, expiryYMD, right string, strike float64) string {
	base := OptionMarketDataKey(underlying, expiryYMD, right, strike)
	upperUnderlying := strings.ToUpper(strings.TrimSpace(underlying))
	upperClass := strings.ToUpper(strings.TrimSpace(tradingClass))
	if upperClass == "" || upperClass == upperUnderlying {
		return base
	}
	return upperUnderlying + "_" + upperClass + strings.TrimPrefix(base, upperUnderlying)
}

// PrewarmOptionChain resolves and caches option contracts for each expiry in a
// symbol and trading-class pair. It returns one result per expiry with cache
// counts, duration, and any error. The call returns nil when disconnected; ctx
// and timeout bound the underlying bulk requests. Later [Connector.SubscribeOption]
// calls can reuse the resolved contract identities.
func (c *Connector) PrewarmOptionChain(
	ctx context.Context,
	symbol string,
	expiries []string,
	tradingClass string,
	timeout time.Duration,
) []PrewarmOptionChainResult {
	if !c.isConnected() {
		return nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil
	}
	return conn.PrewarmOptionChain(ctx, symbol, expiries, tradingClass, timeout)
}

// OptionIV returns the last valid implied volatility as a fraction. False means
// no observation has been cached; the method performs no broker request.
func (c *Connector) OptionIV(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optIV[symbol]
	return v, ok
}

// OptionIVWithDataType returns the last valid implied-volatility observation
// and model-tick source type. Callers requiring provenance must reject type zero.
func (c *Connector) OptionIVWithDataType(symbol string) (iv float64, dataType int, ok bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	iv, ok = c.optIV[symbol]
	if !ok {
		return 0, 0, false
	}
	return iv, c.optIVDataType[symbol], true
}

// OptionGreeks returns the last valid model-computation Greeks for an option key.
// False means no component has been observed and must not be treated as zero.
func (c *Connector) OptionGreeks(symbol string) (Greeks, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	g, ok := c.optGreeks[symbol]
	return g, ok
}

// GreekComponents says which Greeks a model tick has delivered for an option
// key. A Greek the broker sent as a sentinel stays false, and its value in
// [Greeks] is then zero by default, not an observation.
type GreekComponents struct {
	Delta, Gamma, Theta, Vega bool
}

// OptionGreeksObserved is [Connector.OptionGreeks] with the components the
// broker actually delivered, so a reader can tell an unobserved Greek from a
// zero one. False means no component has been observed.
func (c *Connector) OptionGreeksObserved(symbol string) (Greeks, GreekComponents, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	seen, ok := c.optGreeksSeen[symbol]
	if !ok {
		return Greeks{}, GreekComponents{}, false
	}
	return c.optGreeks[symbol], seen, true
}

// OptionUnderlyingPrice returns the underlying price embedded in the latest
// option model-computation tick. False means no valid price has been observed.
func (c *Connector) OptionUnderlyingPrice(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optUnderlyingPx[symbol]
	return v, ok
}

// OptionQuoteBidAsk returns the last observed bid and ask for an option key.
// It performs no broker request and does not itself determine freshness.
func (c *Connector) OptionQuoteBidAsk(symbol string) (bid, ask float64, ok bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	b, hasB := c.optQuoteBid[symbol]
	a, hasA := c.optQuoteAsk[symbol]
	if !hasB && !hasA {
		return 0, 0, false
	}
	return b, a, true
}

// OptionPrevClose returns the option contract's previous regular-session close.
func (c *Connector) OptionPrevClose(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optPrevClose[symbol]
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

// CancelOptionIV best-effort cancels an option-IV request; unknown IDs are no-ops.
func (c *Connector) CancelOptionIV(reqID int) {
	if reqID == 0 {
		return
	}
	c.optMu.Lock()
	_, isOption := c.optReqIDs[reqID]
	delete(c.optReqIDs, reqID)
	c.optMu.Unlock()
	if !isOption {
		return
	}
	c.subMu.Lock()
	delete(c.reqIDMap, reqID)
	conn := c.conn
	c.subMu.Unlock()
	if conn != nil && conn.IsConnected() {
		if err := conn.CancelMarketData(reqID); err != nil {
			marketDataLogger.Debugf("%s: CancelOptionIV(reqID=%d): %v", c.name, reqID, err)
		}
	}
}

// SubscribeOptionIV starts option market data keyed by normalized underlying.
func (c *Connector) SubscribeOptionIV(ctx context.Context, symbol string, expiry time.Time, strike float64, right string) (int, error) {
	return c.subscribeOptionIV(ctx, symbol, expiry, strike, right, strings.ToUpper(symbol))
}

// SubscribeOptionIVKeyed starts option market data keyed by exact contract.
func (c *Connector) SubscribeOptionIVKeyed(ctx context.Context, symbol string, expiry time.Time, strike float64, right string) (int, string, error) {
	expStr := expiry.UTC().Format("20060102")
	key := OptionMarketDataKey(symbol, expStr, right, strike)
	reqID, err := c.subscribeOptionIV(ctx, symbol, expiry, strike, right, key)
	if err != nil {
		return 0, "", err
	}
	return reqID, key, nil
}

func (c *Connector) subscribeOptionIV(ctx context.Context, symbol string, expiry time.Time, strike float64, right, routeKey string) (int, error) {
	symbol = strings.ToUpper(symbol)
	if routeKey == "" {
		routeKey = symbol
	}
	if _, inactive := c.inactiveReason(symbol); inactive {
		c.logDebug("Skipping option IV subscription for inactive symbol %s", symbol)
		return 0, ErrSymbolInactive
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !conn.IsConnected() {
		return 0, fmt.Errorf("IBKR connection not available")
	}

	// Format expiry as YYYYMMDD
	expStr := expiry.UTC().Format("20060102")
	reqID, err := conn.RequestOptionsMarketData(ctx, symbol, expStr, strike, strings.ToUpper(right))
	if err != nil {
		return 0, err
	}

	// Map reqID to the requested route key so we can attribute IV updates.
	c.subMu.Lock()
	c.reqIDMap[reqID] = routeKey
	c.subMu.Unlock()
	c.optMu.Lock()
	c.optReqIDs[reqID] = routeKey
	c.optMu.Unlock()

	c.logInfo("Subscribed option IV for %s %s %.2f %s (ReqID: %d, key: %s)", symbol, expStr, strike, right, reqID, routeKey)
	return reqID, nil
}
