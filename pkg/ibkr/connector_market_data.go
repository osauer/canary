// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Subscription holds the latest values for one streaming market-data request.
type Subscription struct {
	exactContract                         Contract
	exactSession                          ConnectorSessionBinding
	optionRisk                            *OptionRiskMeasurement
	LastAt, BidAt, AskAt, MarkAt, CloseAt time.Time
	Symbol                                string
	// SessionEpoch is set for exact-session subscriptions. Zero identifies a
	// legacy/shared subscription that cannot satisfy broker-write authority.
	SessionEpoch uint64
	// Right is the normalized option right for option-leg subscriptions.
	Right     string
	ReqID     int
	Fields    []string
	LastPrice float64
	Bid       float64
	Ask       float64
	// MarkPrice is tick 37, which may be the only price for some indices.
	MarkPrice      float64
	BidSize        int64
	AskSize        int64
	Volume         int64
	VolumeObserved bool
	VolumeAt       time.Time
	AvgVolume      int64
	// OpenInt is the option open interest at this contract: tick 27
	// (callOpenInterest) for CALL legs, tick 28 (putOpenInterest) for
	// PUT legs. The gateway also emits a zero-valued companion tick for
	// the opposite right, so only the tick matching Right is committed.
	// OpenIntObserved distinguishes "gateway sent zero OI for this right"
	// from "gateway has not delivered the matching OI tick yet".
	OpenInt         int64
	OpenIntObserved bool
	// ShortableShares is wire tick 89 (a tickSize), delivered for the
	// generic-tick-236 request; ShortableObserved distinguishes a real zero.
	ShortableShares   int64
	ShortableObserved bool
	// ShortableTickAt is when this process last received shortable-share tick 89.
	ShortableTickAt time.Time
	PrevClose       float64
	Open            float64
	High            float64
	Low             float64
	// Week-range highs/lows arrive via generic tick 165.
	Week13Low  float64
	Week13High float64
	Week26Low  float64
	Week26High float64
	Week52Low  float64
	Week52High float64
	// LastTradeTime is the Unix timestamp carried by tick-string type 45 or 88.
	LastTradeTime time.Time
	// LastTickAt is when this process last received a tick message from the
	// gateway on this subscription. Unlike LastTime it is never seeded at
	// subscribe time and never advanced by subscription bookkeeping, so a
	// zero value means no tick has arrived, and it tells a live receipt apart
	// from subscription bookkeeping.
	LastTickAt time.Time
	// LastPriceTickAt is when this process last accepted a positive price tick
	// from the gateway on this subscription. It is never seeded at subscribe
	// time and does not advance for blank or rejected price payloads, size,
	// volume, IV, or last-trade-time ticks. RTVolume advances it only when that
	// payload carries a positive last price. It is an arrival instant, not when the
	// broker value was struck; frozen data can arrive now with an older trade time.
	LastPriceTickAt time.Time
	// IV is the option implied volatility tick (generic tick 106), present
	// only when requested, stored as a fraction such as 0.30.
	IV float64
	// bidYield, askYield and lastYield are a bond's yield ticks (bond.go);
	// nil until the gateway sends one.
	bidYield, askYield, lastYield *float64
	// LastTime is the subscription re-request staleness clock.
	LastTime time.Time
	Observed bool // true once we receive any tick for this reqID
	// RejectCh receives a [SubscriptionRejection] when the gateway returns
	// a terminal error for this reqID (codes 200, 320, 321, 322, 354,
	// 10197) — "the subscription will never produce ticks" semantics.
	// Buffered one; the receipt producer never blocks on a full channel.
	RejectCh chan SubscriptionRejection
	// Option readers share one line until the final matching reader leaves.
	optionReaders int
	optionSession ConnectorSessionBinding
	// BriefQuote readers share an existing line without tearing it down when
	// another subscriber (externalReaders > 0) holds it.
	briefReaders    int
	externalReaders int
	// readCurrency is the currency a symbol subscription was sent in, after
	// the read route settled it (routeListingForRead): a held Hong Kong
	// listing quoted by bare symbol prices in HKD, whatever the symbol's
	// default said.
	readCurrency string
	// replaySpec records the wire form of this subscription so the 1101
	// backend-recovery path can re-issue it: IBKR code 1101 means the
	// TWS<->IBKR link was restored with server-side subscriptions LOST,
	// so the old reqID will not tick again. Nil for exact-session subscriptions.
	replaySpec *mdReplaySpec
	// replayedAfter10197 bounds competing-session recovery to one replay.
	replayedAfter10197 bool
	delayedFallback    bool
	delayedTicks       bool
	liveRetryTimer     *time.Timer
	liveRetryAt        time.Time // when liveRetryTimer re-probes the live feed
	previousQuote      *Subscription
	previousDataType   int
	// rejectedReqID records the reqID the gateway reported dead via a
	// terminal subscription error such as 200, 354, or 10197: the server
	// tears the ticker down itself, so a wire CancelMarketData for that
	// exact reqID only draws error 300 "Can't find EId". Stored as the
	// reqID (not a bool) so a refresh or recovery that re-issues the
	// subscription under a new reqID naturally re-arms the cancel. See
	// wireCancelNeeded.
	rejectedReqID int
	// fallbackRefusal is the 354 that moved this line to the delayed feed.
	// MarketDataAbsences discloses it once the line serves a delayed price and
	// no suppressing absence record names the key, as after a farm-impairment
	// veto; it never gates a request.
	fallbackRefusal *marketDataAbsence
}

// wireCancelNeeded reports whether sub still names a gateway-side
// subscription that needs a wire CancelMarketData on teardown. False when
// the gateway already killed this exact reqID via a terminal rejection —
// the rate-limiter slot is released separately (idempotently) in that
// case, never skipped (a slot-leak lesson).
func wireCancelNeeded(sub *Subscription) bool {
	return sub != nil && sub.ReqID != 0 && sub.ReqID != sub.rejectedReqID
}

// SubscriptionRejection records a terminal IBKR error for a market-data
// subscription. Message is untrusted broker text.
type SubscriptionRejection struct {
	Code    int
	Message string
}

// terminalSubscriptionErrorCodes is the set of IBKR error codes that
// guarantee the subscription will never produce ticks. The error handler
// pushes a [SubscriptionRejection] on these codes so in-flight pollers
// can abort within milliseconds.
//
//   - 200   "No security definition has been found for the request"
//   - 320   "Server error when reading request" (bad ticker/exchange)
//   - 321   "Server error when validating request"
//   - 322   "Error processing request" (duplicate ticker ID)
//   - 354   "Requested market data is not subscribed" (entitlement gap)
//   - 10197 "Competing live session blocks live data" — handler also
//     forces delayed mode and replays a shared subscription because the
//     original reqID is dead.
func isTerminalSubscriptionError(code int) bool {
	switch code {
	case 200, 320, 321, 322, 354, 10197:
		return true
	}
	return false
}

// mdReplaySpec captures the exact wire-request shape of a shared market-data
// subscription. symbol=="" selects the routed-contract form; a non-empty
// primaryExch selects the primary-exchange form of the bare-symbol request.
type mdReplaySpec struct {
	contract     Contract
	genericTicks string
	symbol       string
	primaryExch  string
}

type mdReplayEntry struct {
	key      string
	sub      *Subscription
	oldReqID int
	spec     mdReplaySpec
}

func (c *Connector) replayMarketDataSubscriptions(origin ConnectorSessionBinding) (replayed, dropped int) {
	var entries []mdReplayEntry
	c.subMu.RLock()
	for key, sub := range c.subscriptions {
		if sub == nil || sub.SessionEpoch != 0 || sub.ReqID == 0 || sub.replaySpec == nil {
			continue
		}
		if sub.rejectedReqID == sub.ReqID {
			// The gateway already tore this ticker down terminally; the
			// demand paths own any retry decision.
			continue
		}
		entries = append(entries, mdReplayEntry{key: key, sub: sub, oldReqID: sub.ReqID, spec: *sub.replaySpec})
	}
	c.subMu.RUnlock()

	for _, e := range entries {
		if origin.connection == nil || !c.SessionCurrent(origin) {
			// Socket bounced mid-replay; the successor session rebuilds
			// everything from scratch via invalidateUnstampedConnectorObservations.
			return replayed, dropped
		}
		// The backend has already dropped this ticker. Reuse the common replay
		// path, retaining delayed mode and its observation clocks when applicable.
		c.subMu.Lock()
		if c.subscriptions[e.key] != e.sub || e.sub.ReqID != e.oldReqID {
			c.subMu.Unlock()
			continue
		}
		e.sub.rejectedReqID = e.oldReqID
		mode := 0
		if e.sub.delayedFallback {
			mode = 4
		}
		c.subMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.replaceSharedQuote(ctx, origin, e.key, e.sub, e.oldReqID, mode)
		cancel()
		if err != nil {
			c.removeSharedQuoteRequest(e.key, e.sub, e.oldReqID)
			dropped++
			c.logWarn("Failed to replay market data for %s after 1101 (%v); dropped for demand re-subscribe", e.key, err)
			continue
		}

		replayed++
	}
	return replayed, dropped
}

// recoverSharedMarketDataAfter10197 replays the one shared subscription that
// triggered IBKR's competing-session transition. Error 10197 kills the
// original reqID, while reqMarketDataType(3) applies only to later requests;
// without this replay the first symbol stays empty and only subsequent symbols
// receive delayed ticks. The existing RejectCh stays attached so an in-flight
// quote or gamma poll continues across the new reqID instead of fast-aborting.
//
// The boolean reports ownership of a replayable shared subscription. Once true,
// this method always completes the old request's lifecycle: success adopts the
// replacement, while failure signals the original poller with typed 10197.
func (c *Connector) recoverSharedMarketDataAfter10197(origin ConnectorSessionBinding, reqID int, message string) bool {
	entry, ok := c.sharedMarketDataReplayEntry(reqID)
	if !ok {
		return false
	}

	// The gateway has already killed oldReqID. Release its slot before
	// acquiring the replacement, and stamp it server-dead so a concurrent
	// teardown never sends the futile cancel that would draw error 300.
	c.markSubscriptionRejected(entry.oldReqID)
	if origin.connection != nil {
		origin.connection.releaseMarketDataSlotAtEpoch(entry.oldReqID, origin.epoch)
	}

	contract, genericTicks, err := marketDataReplayRequest(entry.spec)
	if err != nil || origin.connection == nil || !c.SessionCurrent(origin) {
		c.pushSubscriptionRejection(entry.oldReqID, 10197, message)
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	adopted := false
	newReqID, requestErr := origin.connection.requestSharedMarketDataWithContractForEpoch(
		ctx, contract, genericTicks, origin.epoch,
		func(newReqID int) func() {
			c.subMu.Lock()
			current := c.subscriptions[entry.key]
			if current == entry.sub && current.ReqID == entry.oldReqID {
				delete(c.reqIDMap, entry.oldReqID)
				c.reqIDMap[newReqID] = entry.key
				resetSubscriptionObservations(current)
				current.ReqID = newReqID
				current.LastTime = time.Now()
				adopted = true
			}
			c.subMu.Unlock()

			return func() {
				if !adopted {
					return
				}
				c.subMu.Lock()
				current := c.subscriptions[entry.key]
				if current == entry.sub && current.ReqID == newReqID {
					delete(c.reqIDMap, newReqID)
					c.reqIDMap[entry.oldReqID] = entry.key
					current.ReqID = entry.oldReqID
					current.rejectedReqID = entry.oldReqID
				}
				c.subMu.Unlock()
			}
		},
	)
	if requestErr == nil && newReqID != 0 && adopted {
		c.logInfo("Replayed market data for %s under delayed mode after IBKR 10197", entry.key)
		return true
	}
	if requestErr == nil && newReqID != 0 {
		// The replacement was not adopted, so no record names it: a cancel
		// that fails here stays owed.
		_ = origin.connection.releaseMarketDataLineForEpoch(context.Background(), newReqID, origin.epoch)
	}
	c.pushSubscriptionRejection(entry.oldReqID, 10197, message)
	c.logWarn("Failed to replay market data for %s after IBKR 10197; leaving it unavailable", entry.key)
	return true
}

func (c *Connector) sharedMarketDataReplayEntry(reqID int) (mdReplayEntry, bool) {
	if reqID <= 0 {
		return mdReplayEntry{}, false
	}
	c.subMu.Lock()
	defer c.subMu.Unlock()
	key := c.reqIDMap[reqID]
	sub := c.subscriptions[key]
	if key == "" || sub == nil || sub.ReqID != reqID || sub.SessionEpoch != 0 || sub.replaySpec == nil || sub.replayedAfter10197 {
		return mdReplayEntry{}, false
	}
	sub.replayedAfter10197 = true
	return mdReplayEntry{key: key, sub: sub, oldReqID: reqID, spec: *sub.replaySpec}, true
}

func marketDataReplayRequest(spec mdReplaySpec) (Contract, string, error) {
	if spec.symbol == "" {
		if strings.TrimSpace(spec.contract.Symbol) == "" {
			return Contract{}, "", errors.New("market-data replay contract has no symbol")
		}
		genericTicks := spec.genericTicks
		if genericTicks == "" && !isBondMarketDataContract(spec.contract) {
			genericTicks = sharedGenericTicks
		}
		return spec.contract, genericTicks, nil
	}

	symbol := strings.ToUpper(strings.TrimSpace(spec.symbol))
	if symbol == "" {
		return Contract{}, "", errors.New("market-data replay symbol is empty")
	}
	secType, exchange, currency, primaryExchange := classifySymbol(symbol)
	if spec.primaryExch != "" {
		primaryExchange = spec.primaryExch
	}
	localSymbol, tradingClass := contractDisplayHints(symbol, secType)
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	contract := Contract{
		Symbol: wireSymbol, SecType: secType, Exchange: exchange,
		PrimaryExch: primaryExchange, Currency: currency,
		LocalSymbol: localSymbol, TradingClass: tradingClass,
	}
	if contract.SecType == "STK" && spec.primaryExch == "" {
		contract.PrimaryExch = ""
	}
	return contract, sharedGenericTicks, nil
}

type retiredMarketDataSubscription struct {
	connection *Connection
	epoch      uint64
	reqID      int
	cancel     bool
}

func (retired retiredMarketDataSubscription) run() {
	if retired.connection == nil || retired.reqID <= 0 {
		return
	}
	if retired.cancel {
		// Epoch-bound cancellation either writes on the originating socket or
		// returns a definite stale refusal. It always releases only that epoch's
		// slot, never a successor's reused reqID. The record is already
		// dropped, so a cancel that fails stays owed.
		_ = retired.connection.releaseMarketDataLineForEpoch(context.Background(), retired.reqID, retired.epoch)
		return
	}
	retired.connection.releaseMarketDataSlotAtEpoch(retired.reqID, retired.epoch)
}

func (c *Connector) detachSubscription(symbol string) func() {
	if symbol == "" {
		return nil
	}
	upper := strings.ToUpper(symbol)

	// Lift the cancel target under the lock and return the cancel as a post
	// action that runs after release — that path goes through the rate
	// limiter (up to 30 s) and the connection's transport lock, neither of
	// which should run while subMu is held: every other subscription reader
	// (the tick handlers, MarketDataSnapshot) blocks on subMu.
	c.subMu.Lock()
	var cancelReqID, releaseReqID int
	var subscriptionEpoch uint64
	if sub, ok := c.subscriptions[upper]; ok {
		subscriptionEpoch = sub.SessionEpoch
		// Same wire-cancel exception as UnsubscribeMarketData: a reqID
		// the gateway already reported dead only draws error 300 on
		// cancel — release its slot instead (idempotent).
		if wireCancelNeeded(sub) {
			cancelReqID = sub.ReqID
		} else {
			releaseReqID = sub.ReqID
		}
		if sub.liveRetryTimer != nil {
			sub.liveRetryTimer.Stop()
		}
		delete(c.subscriptions, upper)
	}
	for reqID, sym := range c.reqIDMap {
		if strings.EqualFold(sym, upper) {
			delete(c.reqIDMap, reqID)
		}
	}
	c.subMu.Unlock()

	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	epoch := uint64(0)
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	if subscriptionEpoch != 0 {
		epoch = subscriptionEpoch
	}

	c.optMu.Lock()
	for reqID, sym := range c.optReqIDs {
		if strings.EqualFold(sym, upper) {
			delete(c.optReqIDs, reqID)
		}
	}
	c.optMu.Unlock()

	retired := retiredMarketDataSubscription{connection: conn, epoch: epoch}
	switch {
	case cancelReqID != 0:
		retired.reqID, retired.cancel = cancelReqID, true
	case releaseReqID != 0:
		retired.reqID = releaseReqID
	default:
		return nil
	}
	return retired.run
}

// SetMarketDataType requests the market-data mode for subsequent requests:
// 1=live, 2=frozen, 3=delayed, and 4=delayed-frozen. A live request is reduced
// to delayed mode when the connection has detected a competing live session.
// It returns an error when no broker connection is active or the write fails.
func (c *Connector) SetMarketDataType(dataType int) error {
	if c == nil {
		return fmt.Errorf("IBKR connector not available")
	}
	c.marketDataModeMu.Lock()
	defer c.marketDataModeMu.Unlock()
	return c.setMarketDataType(dataType)
}

func (c *Connector) setMarketDataType(dataType int) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !conn.IsConnected() {
		return fmt.Errorf("IBKR connection not available")
	}
	if dataType == 1 && conn.HasCompetingLiveSession() {
		connectorLogger.Warnf("%s: Live market data blocked by competing session; forcing delayed mode", c.name)
		dataType = 3
	}
	return conn.SetMarketDataType(dataType)
}

// BeginDelayedMarketDataFallback temporarily changes subsequent market-data
// requests to IBKR delayed mode and force-refreshes symbol's rejected shared
// subscription. It is intentionally narrow: callers must have already
// observed a typed entitlement rejection and must release the returned lease
// after the bounded retry. Entitlement observations remain in-memory only.
//
// IBKR returns live data even when type 3 was requested if the account is
// entitled to it. Otherwise it returns delayed ticks and names them through
// the per-request marketDataType notice. The lease restores the daemon's
// frozen-aware type-2 default unless this exact connection has since reported
// a competing live session, in which case delayed mode remains binding.
func (c *Connector) BeginDelayedMarketDataFallback(ctx context.Context, symbol string) (func(), error) {
	if c == nil {
		return nil, fmt.Errorf("IBKR connector not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, fmt.Errorf("market-data fallback symbol is required")
	}

	conn, release, err := c.beginDelayedMarketDataMode(ctx)
	if err != nil {
		return nil, err
	}

	// Code 354 is a verdict on the rejected request, not on the delayed
	// request we are about to make. Rearm only that typed absence; every other
	// remembered symbol and every non-354 cause stays untouched.
	var rearmedAbsence *marketDataAbsence
	c.absenceMu.Lock()
	if absent, ok := c.mktDataAbsent[symbol]; ok && absent.code == 354 {
		copy := absent
		rearmedAbsence = &copy
		delete(c.mktDataAbsent, symbol)
	}
	c.absenceMu.Unlock()
	restoreRearmedAbsence := func() {
		if rearmedAbsence == nil {
			return
		}
		c.absenceMu.Lock()
		if _, replaced := c.mktDataAbsent[symbol]; !replaced {
			c.mktDataAbsent[symbol] = *rearmedAbsence
		}
		c.absenceMu.Unlock()
	}

	if _, err := c.ensureMarketDataSubscription(ctx, symbol, nil, 0, true); err != nil {
		restoreRearmedAbsence()
		release()
		return nil, fmt.Errorf("refresh %s under delayed market data: %w", symbol, err)
	}
	c.mu.RLock()
	current := c.conn
	c.mu.RUnlock()
	if current != conn {
		restoreRearmedAbsence()
		release()
		return nil, fmt.Errorf("IBKR connection changed during delayed market-data fallback")
	}
	return release, nil
}

// beginDelayedMarketDataMode switches the connection to IBKR delayed mode
// (type 3) for subsequent requests and holds the mode lock until release,
// which restores the frozen-aware default unless a competing live session
// has since been reported. The connection it switched is returned so the
// caller can notice a reconnect under the lease.
func (c *Connector) beginDelayedMarketDataMode(ctx context.Context) (*Connection, func(), error) {
	if err := c.lockMarketDataMode(ctx); err != nil {
		return nil, nil, err
	}
	c.mu.RLock()
	conn := c.conn
	ready := c.ready
	c.mu.RUnlock()
	if !ready || conn == nil || !conn.IsConnected() {
		c.marketDataModeMu.Unlock()
		return nil, nil, fmt.Errorf("IBKR connection not available")
	}
	if err := conn.SetMarketDataType(3); err != nil {
		c.marketDataModeMu.Unlock()
		return nil, nil, fmt.Errorf("request delayed market data: %w", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.RLock()
			current := c.conn
			c.mu.RUnlock()
			if current == conn {
				if err := conn.restoreFrozenMarketDataTypeUnlessCompeting(); err != nil {
					connectorLogger.Warnf("%s: Failed to restore frozen-aware market data after delayed fallback: %v", c.name, err)
				}
			}
			c.marketDataModeMu.Unlock()
		})
	}
	return conn, release, nil
}

// BeginDelayedHistoricalData puts the connection in IBKR delayed mode for a
// history read the broker refused for want of a market data permission: in
// delayed mode IBKR serves an exchange's bars to an account without its
// subscription, and a daily close is the same bar twenty minutes later. The
// caller reads under the lease and releases it; no quote subscription is
// touched (the account has no Xetra subscription; the trend fund's line
// reads delayed).
func (c *Connector) BeginDelayedHistoricalData(ctx context.Context) (func(), error) {
	if c == nil {
		return nil, fmt.Errorf("IBKR connector not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, release, err := c.beginDelayedMarketDataMode(ctx)
	return release, err
}

func (c *Connector) lockMarketDataMode(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if c.marketDataModeMu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// MarketDataTypeForSymbol returns the latest gateway data-type notice for the
// symbol's active subscription: 1=live, 2=frozen, 3=delayed,
// 4=delayed-frozen, or 0 when the subscription or notice is absent.
func (c *Connector) MarketDataTypeForSymbol(symbol string) int {
	dataType, _ := c.SettledMarketDataType(symbol)
	return dataType
}

// SettledMarketDataType is MarketDataTypeForSymbol, and whether that notice can
// be relied on. The gateway can call a new line live and correct it to frozen a
// moment later, after its price has arrived; until that moment has passed a
// live notice is not settled.
func (c *Connector) SettledMarketDataType(symbol string) (dataType int, settled bool) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub := c.subscriptions[strings.ToUpper(symbol)]
	if sub == nil || sub.ReqID == 0 {
		return 0, true
	}
	if sub.previousQuote != nil && sub.LastPriceTickAt.IsZero() {
		return sub.previousDataType, true
	}
	return c.subscriptionFeed(sub)
}

func (c *Connector) subscriptionDataType(sub *Subscription) int {
	dataType, _ := c.subscriptionFeed(sub)
	return dataType
}

func (c *Connector) subscriptionFeed(sub *Subscription) (dataType int, settled bool) {
	notice, settled := 0, true
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn != nil {
		notice, settled = conn.marketDataTypeSettled(sub.ReqID)
	}
	if sub.delayedTicks && notice != 3 && notice != 4 {
		return 3, true
	}
	return notice, settled
}

// MarketDataKeyForContract returns the normalized cache and subscription key
// for an explicitly routed market-data contract. An unrouted stock uses its
// upper-case symbol only when it has no positive ConID; routed or exact
// contracts join symbol, security type, exchange, primary exchange, currency,
// local symbol, and trading class with "|", followed by CONID for exact
// identities. It returns an empty string when Symbol is empty.
func MarketDataKeyForContract(contract Contract) string {
	symbol := strings.ToUpper(strings.TrimSpace(contract.Symbol))
	if symbol == "" {
		return ""
	}
	secType := strings.ToUpper(strings.TrimSpace(contract.SecType))
	if secType == "" {
		secType = "STK"
	}
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	currency := strings.ToUpper(strings.TrimSpace(contract.Currency))
	localSymbol := strings.ToUpper(strings.TrimSpace(contract.LocalSymbol))
	tradingClass := strings.ToUpper(strings.TrimSpace(contract.TradingClass))
	if secType == "STK" &&
		contract.ConID <= 0 &&
		exchange == "" &&
		primary == "" &&
		currency == "" &&
		localSymbol == "" &&
		tradingClass == "" {
		return symbol
	}
	parts := []string{symbol, secType, exchange, primary, currency, localSymbol, tradingClass}
	if contract.ConID > 0 {
		parts = append(parts, "CONID:"+strconv.Itoa(contract.ConID))
	}
	return strings.Join(parts, "|")
}

// DefaultMarketDataKeyForSymbol returns the same normalized route key used by
// the symbol-only subscription path after applying package routing defaults.
// It returns an empty string for a blank symbol.
func DefaultMarketDataKeyForSymbol(symbol string) string {
	upper := strings.ToUpper(strings.TrimSpace(symbol))
	if upper == "" {
		return ""
	}
	secType, exchange, currency, primary := classifySymbol(upper)
	wireSymbol := dualClassWireSymbol(upper)
	if base, _, ok := FxPair(upper); ok {
		wireSymbol = base
	}
	return MarketDataKeyForContract(Contract{
		Symbol:      wireSymbol,
		SecType:     secType,
		Exchange:    exchange,
		PrimaryExch: primary,
		Currency:    currency,
	})
}

func normalizeMarketDataContract(contract Contract) Contract {
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	if contract.SecType == "" {
		contract.SecType = "STK"
	}
	contract.Exchange = strings.ToUpper(strings.TrimSpace(contract.Exchange))
	contract.PrimaryExch = strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	contract.LocalSymbol = strings.TrimSpace(contract.LocalSymbol)
	contract.TradingClass = strings.TrimSpace(contract.TradingClass)
	if contract.Exchange == "" {
		contract.Exchange = "SMART"
	}
	return contract
}

// sharedGenericTicks is the wire generic-tick set requested for shared
// streaming subscriptions (OI, vol/IV, misc stats, mark price, RTVolume,
// shortable).
const sharedGenericTicks = "100,101,104,106,165,221,233,236"

// SubscribeMarketData ensures a symbol-keyed streaming subscription exists.
// Repeating the call for the same normalized symbol is a no-op, including from
// concurrent callers. ctx must be non-nil and bounds acquisition of a
// market-data slot. fields is retained as subscription metadata; the wire tick
// set is selected by the Connector. The slice is not copied and must not be
// mutated while subscribed. When disconnected, the method records a local
// subscription with no live request. Use [Connector.UnsubscribeMarketData] for
// cleanup.
func (c *Connector) SubscribeMarketData(ctx context.Context, symbol string, fields []string) error {
	_, err := c.subscribeMarketData(ctx, symbol, fields, externalQuoteReader)
	return err
}

// subscribeMarketData is SubscribeMarketData for one kind of reader. It
// returns the line the reader was counted on, nil when none holds it.
func (c *Connector) subscribeMarketData(ctx context.Context, symbol string, fields []string, reader quoteReader) (*Subscription, error) {
	symbol = strings.ToUpper(symbol)
	if reason, inactive := c.inactiveReason(symbol); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping SubscribeMarketData for inactive symbol %s (%s)", symbol, reason)
		return nil, ErrSymbolInactive
	}
	defaultRouteKey := DefaultMarketDataKeyForSymbol(symbol)
	if defaultRouteKey != "" && defaultRouteKey != symbol {
		if reason, inactive := c.inactiveReason(defaultRouteKey); inactive {
			if reason == "" {
				reason = "inactive"
			}
			c.logDebug("Skipping SubscribeMarketData for inactive route %s (%s)", defaultRouteKey, reason)
			return nil, ErrSymbolInactive
		}
	}

	// An unresolved symbol inside its definition-miss backoff must not fall
	// through to the bare reqMktData path below: that wire request draws its
	// own code-200 answer per call, which is the retry-loop shape the backoff
	// exists to stop. A cached contract means the miss is stale — let it pass.
	if !c.hasActiveContract(symbol) {
		if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
			c.logDebug("Skipping SubscribeMarketData for %s (%v)", symbol, missErr)
			return nil, missErr
		}
	}
	c.subMu.Lock()
	if sub, exists := c.subscriptions[symbol]; exists {
		sub.addQuoteReader(reader)
		reqID := sub.ReqID
		c.subMu.Unlock()
		marketDataLogger.Debugf("%s: SubscribeMarketData(%s) is a no-op; existing subscription reqID=%d", c.name, symbol, reqID)
		return sub, nil
	}
	c.subMu.Unlock()

	spec := mdReplaySpec{symbol: symbol}
	if c.conn != nil && c.conn.IsConnected() {
		contract, ready := c.prepareContract(ctx, symbol, 2*time.Second, true)
		contract, ready = c.waitForContractDetails(ctx, symbol, contract, ready)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !ready && contract.ConID == 0 {
			if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
				return nil, missErr
			}
		}
		if ready {
			spec = mdReplaySpec{contract: contract, genericTicks: sharedGenericTicks}
		} else {
			spec.primaryExch = contract.PrimaryExch
		}
	}
	return c.subscribeSharedQuote(ctx, symbol, fields, spec, reader)
}

// SubscribeMarketDataWithContract ensures a streaming subscription exists for
// an explicitly routed contract and returns its [MarketDataKeyForContract] key.
// Repeating the same route is a no-op. ctx must be non-nil and bounds slot
// acquisition. fields is retained as metadata; the Connector selects the wire
// tick set. The slice is not copied and must not be mutated while subscribed.
// When disconnected, it records a local subscription with ReqID zero.
func (c *Connector) SubscribeMarketDataWithContract(ctx context.Context, contract Contract, fields []string) (string, error) {
	contract = normalizeMarketDataContract(contract)
	contract = c.hydrateExplicitMarketDataContract(contract)
	key := MarketDataKeyForContract(contract)
	if key == "" {
		return "", fmt.Errorf("contract symbol is required for market data")
	}
	if err := c.routedSubscribeGate(key); err != nil {
		return key, err
	}
	// The gates run first, and again on a changed route: a suppressed subscribe
	// asks the broker nothing, and a listing's own route has its own verdict.
	contract = c.routeListingForRead(contract)
	if routed := MarketDataKeyForContract(contract); routed != key {
		key = routed
		if err := c.routedSubscribeGate(key); err != nil {
			return key, err
		}
	}

	ticks := sharedGenericTicks
	if isBondMarketDataContract(contract) {
		ticks = ""
	}
	_, err := c.subscribeSharedQuote(ctx, key, fields, mdReplaySpec{contract: contract, genericTicks: ticks}, externalQuoteReader)
	return key, err
}

// SubscribeMarketDataWithContractForSession creates a short-lived,
// non-sharing subscription for one exact positive-ConID contract, or one
// explicit CASH/IDEALPRO currency pair, on binding's physical socket. The
// unique key prevents a symbol/route cache entry from a different contract or
// socket satisfying broker-write evidence.
func (c *Connector) SubscribeMarketDataWithContractForSession(ctx context.Context, binding ConnectorSessionBinding, contract Contract, fields []string) (string, error) {
	if c == nil || !c.SessionCurrent(binding) {
		return "", fmt.Errorf("%w before exact quote request", ErrSessionChanged)
	}
	contract = normalizeMarketDataContract(contract)
	if contract.ConID <= 0 && !isExplicitSessionFXContract(contract) {
		return "", fmt.Errorf("exact quote contract requires positive ConID or explicit CASH/IDEALPRO pair")
	}
	baseKey := MarketDataKeyForContract(contract)
	if baseKey == "" {
		return "", fmt.Errorf("contract symbol is required for market data")
	}
	key := baseKey + exactQuoteKeyMarker + strconv.FormatUint(c.exactQuoteSeq.Add(1), 10)
	conn := binding.connection
	cleanupPrepared := func(reqID int) {
		c.subMu.Lock()
		if sub := c.subscriptions[key]; sub != nil && sub.ReqID == reqID && sub.SessionEpoch == binding.epoch {
			delete(c.subscriptions, key)
		}
		if c.reqIDMap[reqID] == key {
			delete(c.reqIDMap, reqID)
		}
		c.subMu.Unlock()
	}
	wireContract := contract
	normalizeResolvedOptionMarketDataContract(&wireContract)
	genericTicks := OptionSubscriptionGenericTicks + ",165,221,233,236"
	if isBondMarketDataContract(wireContract) {
		// The stock and option tick lists are not defined for bonds.
		genericTicks = ""
	}
	reqID, err := conn.requestMarketDataWithContractForEpoch(ctx, wireContract, genericTicks, false, false, binding.epoch, func(reqID int) func() {
		c.subMu.Lock()
		c.reqIDMap[reqID] = key
		c.subscriptions[key] = &Subscription{
			Symbol: key, ReqID: reqID, Fields: fields, LastTime: time.Now(), SessionEpoch: binding.epoch,
			exactContract: wireContract, exactSession: binding,
			RejectCh: make(chan SubscriptionRejection, 1),
		}
		c.subMu.Unlock()
		return func() { cleanupPrepared(reqID) }
	})
	if err != nil {
		return "", err
	}
	if !c.SessionCurrent(binding) {
		cleanupPrepared(reqID)
		binding.connection.releaseMarketDataSlotAtEpoch(reqID, binding.epoch)
		return "", fmt.Errorf("%w during exact quote request", ErrSessionChanged)
	}
	return key, nil
}

func isExplicitSessionFXContract(contract Contract) bool {
	return contract.ConID == 0 &&
		strings.EqualFold(strings.TrimSpace(contract.SecType), "CASH") &&
		strings.EqualFold(strings.TrimSpace(contract.Exchange), "IDEALPRO") &&
		strings.TrimSpace(contract.Symbol) != "" &&
		strings.TrimSpace(contract.Currency) != "" &&
		!strings.EqualFold(strings.TrimSpace(contract.Symbol), strings.TrimSpace(contract.Currency))
}

// UnsubscribeMarketDataForSession removes only the exact subscription created
// on binding and emits a cancel solely when that physical socket is still
// current. A retired cleanup can never cancel a successor subscription.
func (c *Connector) UnsubscribeMarketDataForSession(ctx context.Context, binding ConnectorSessionBinding, key string) error {
	c.subMu.Lock()
	sub := c.subscriptions[key]
	if sub == nil || sub.SessionEpoch != binding.epoch {
		c.subMu.Unlock()
		return nil
	}
	delete(c.subscriptions, key)
	if c.reqIDMap[sub.ReqID] == key {
		delete(c.reqIDMap, sub.ReqID)
	}
	c.subMu.Unlock()
	if !c.SessionCurrent(binding) {
		binding.connection.releaseMarketDataSlotAtEpoch(sub.ReqID, binding.epoch)
		return nil
	}
	return binding.connection.releaseMarketDataLineForEpoch(ctx, sub.ReqID, binding.epoch)
}

// routedSubscribeGate refuses a routed subscribe the broker has already answered.
func (c *Connector) routedSubscribeGate(key string) error {
	if reason, inactive := c.inactiveReason(key); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping routed SubscribeMarketData for %s (%s)", key, reason)
		return ErrSymbolInactive
	}
	// A routed subscribe can carry a position-derived ConID the broker no
	// longer resolves (delisting): the request itself then draws code 200 on
	// every poll cycle with no contract-details fetch involved, so the
	// definition-miss backoff must gate this path too.
	if missErr := c.contractResolutionMissFor(key); missErr != nil {
		c.logDebug("Skipping routed SubscribeMarketData for %s (%v)", key, missErr)
		return missErr
	}
	return nil
}

func (c *Connector) hydrateExplicitMarketDataContract(contract Contract) Contract {
	if contract.ConID != 0 || contract.Symbol == "" {
		return contract
	}
	detail := c.cachedContractDetail(contract.Symbol)
	if detail == nil || detail.ConID == 0 || !cachedDetailCanRoute(*detail, contract) {
		return contract
	}
	candidate := contract
	if !c.applyContractDetail(*detail, &candidate) {
		return contract
	}
	normalizeEquityRouting(&candidate, contract.PrimaryExch, detail.ValidExchanges)
	if explicitContractRouteMatches(contract, candidate) {
		return candidate
	}
	return contract
}

func explicitContractRouteMatches(requested, candidate Contract) bool {
	if requested.Currency != "" && candidate.Currency != "" && !strings.EqualFold(requested.Currency, candidate.Currency) {
		return false
	}
	reqExchange := strings.ToUpper(strings.TrimSpace(requested.Exchange))
	reqPrimary := strings.ToUpper(strings.TrimSpace(requested.PrimaryExch))
	candExchange := strings.ToUpper(strings.TrimSpace(candidate.Exchange))
	candPrimary := strings.ToUpper(strings.TrimSpace(candidate.PrimaryExch))
	if reqPrimary != "" {
		return reqPrimary == candPrimary || reqPrimary == candExchange
	}
	if reqExchange == "" || reqExchange == "SMART" {
		return true
	}
	return reqExchange == candExchange || reqExchange == candPrimary
}

// EnsureMarketDataSubscription creates a live symbol subscription or refreshes
// one whose last observed tick is at least staleAfter old. A staleAfter value
// of zero or less disables age-based refresh. The boolean reports whether a new
// wire request was sent. ctx must be non-nil and bounds market-data slot
// acquisition; unavailable, inactive, entitlement, and request failures are
// returned.
func (c *Connector) EnsureMarketDataSubscription(ctx context.Context, symbol string, fields []string, staleAfter time.Duration) (bool, error) {
	return c.ensureMarketDataSubscription(ctx, symbol, fields, staleAfter, false)
}

// ensureMarketDataSubscription is the implementation behind the public
// staleness refresh and the entitlement-scoped delayed fallback. When
// resetObservations is true, stale prices and per-request state are cleared
// before the replacement wire request, so the caller cannot mistake the prior
// request's cached tick for evidence produced under the new data mode.
func (c *Connector) ensureMarketDataSubscription(ctx context.Context, symbol string, fields []string, staleAfter time.Duration, resetObservations bool) (bool, error) {
	symbol = strings.ToUpper(symbol)
	if reason, inactive := c.inactiveReason(symbol); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping EnsureMarketDataSubscription for inactive symbol %s (%s)", symbol, reason)
		return false, ErrSymbolInactive
	}
	if absErr := c.marketDataAbsenceFor(symbol); absErr != nil {
		c.logDebug("Skipping EnsureMarketDataSubscription for %s (%v)", symbol, absErr)
		return false, absErr
	}
	c.subMu.Lock()
	var (
		existed       bool
		oldReqID      int
		oldWireCancel bool
		oldConn       *Connection
	)
	if sub, exists := c.subscriptions[symbol]; exists {
		if !resetObservations && (staleAfter <= 0 || time.Since(sub.LastTime) < staleAfter) {
			c.subMu.Unlock()
			// Already subscribed and fresh enough
			return false, nil
		}
		existed = true
		if sub.ReqID != 0 {
			oldReqID = sub.ReqID
			oldWireCancel = wireCancelNeeded(sub)
			oldConn = c.conn
			// Reset subscription metadata so the new request can cleanly
			// re-register. The cancelled id leaves the map too: a 200 or
			// 354 TWS had queued for it must not be read as the
			// replacement's verdict.
			delete(c.reqIDMap, sub.ReqID)
			sub.ReqID = 0
			sub.Observed = false
			// Drain any stale rejection left by the previous reqID so
			// the next poller doesn't fast-abort on it.
			if sub.RejectCh != nil {
				select {
				case <-sub.RejectCh:
				default:
				}
			} else {
				sub.RejectCh = make(chan SubscriptionRejection, 1)
			}
		}
		if resetObservations {
			resetSubscriptionObservations(sub)
		}
	}
	c.subMu.Unlock()

	// Cancel any stale line and hydrate/request outside c.subMu so the single
	// IBKR TCP reader goroutine is never blocked behind contract hydration or
	// rate-limited wire I/O.
	if oldReqID != 0 && oldConn != nil {
		if oldConn.IsConnected() && oldWireCancel {
			if err := oldConn.releaseMarketDataLineForEpoch(ctx, oldReqID, oldConn.BrokerSessionEpoch()); err != nil {
				marketDataLogger.Warnf("%s: Failed to cancel stale market data for %s (ReqID: %d): %v", c.name, symbol, oldReqID, err)
			}
		} else {
			oldConn.releaseMarketDataSlot(oldReqID)
		}
	}

	if !c.IsReady() {
		return false, fmt.Errorf("IBKR connection not ready")
	}

	contract, hasDetail := c.prepareContract(ctx, symbol, 2*time.Second, true)
	contract, hasDetail = c.waitForContractDetails(ctx, symbol, contract, hasDetail)
	if contract.SecType == "STK" && !hasDetail && contract.ConID == 0 {
		contract.PrimaryExch = ""
	}
	hydrated := hasDetail || contract.ConID != 0
	if !hydrated {
		if late := c.awaitContractDetail(ctx, symbol, contractHydrationGrace); late != nil {
			if c.applyContractDetail(*late, &contract) && contract.ConID != 0 {
				hydrated = true
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !hydrated {
		return false, fmt.Errorf("contract details pending for %s", symbol)
	}
	contract = c.routeListingForRead(contract)
	sentCurrency := contract.Currency

	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !c.IsReady() {
		return false, fmt.Errorf("IBKR connection not ready")
	}
	reqID, err := conn.RequestMarketDataWithContract(ctx, contract, "100,101,104,106,165,221,233,236", false, false)
	if err != nil {
		if existed {
			marketDataLogger.Warnf("%s: Failed to refresh market data for %s: %v", c.name, symbol, err)
		} else {
			marketDataLogger.Warnf("%s: Failed to request market data for %s: %v", c.name, symbol, err)
		}
		return false, err
	}

	var releaseDuplicate bool
	c.subMu.Lock()
	if sub, exists := c.subscriptions[symbol]; exists {
		if sub.ReqID != 0 {
			releaseDuplicate = true
		} else {
			c.reqIDMap[reqID] = symbol
			sub.ReqID = reqID
			sub.readCurrency = sentCurrency
			sub.LastTime = time.Now()
		}
	} else if existed {
		// Unsubscribed concurrently while refreshing.
		releaseDuplicate = true
	} else {
		c.reqIDMap[reqID] = symbol
		c.subscriptions[symbol] = &Subscription{
			Symbol:       symbol,
			ReqID:        reqID,
			Fields:       fields,
			LastTime:     time.Now(),
			RejectCh:     make(chan SubscriptionRejection, 1),
			readCurrency: sentCurrency,
		}
	}
	c.subMu.Unlock()

	if releaseDuplicate {
		if conn.IsConnected() {
			_ = conn.releaseMarketDataLineForEpoch(context.Background(), reqID, conn.BrokerSessionEpoch())
		} else {
			conn.releaseMarketDataSlot(reqID)
		}
		return false, nil
	}
	if existed {
		marketDataLogger.Debugf("%s: Refreshed market data subscription for %s (ReqID: %d)", c.name, symbol, reqID)
	} else {
		marketDataLogger.Debugf("%s: Subscribed to market data for %s (ReqID: %d)", c.name, symbol, reqID)
	}
	return true, nil
}

func resetSubscriptionObservations(sub *Subscription) {
	if sub == nil {
		return
	}
	sub.LastPrice = 0
	sub.Bid = 0
	sub.Ask = 0
	sub.MarkPrice = 0
	sub.BidSize = 0
	sub.AskSize = 0
	sub.Volume = 0
	sub.VolumeObserved = false
	sub.VolumeAt = time.Time{}
	sub.AvgVolume = 0
	sub.OpenInt = 0
	sub.OpenIntObserved = false
	sub.ShortableShares = 0
	sub.ShortableObserved = false
	sub.ShortableTickAt = time.Time{}
	sub.PrevClose = 0
	sub.Open = 0
	sub.High = 0
	sub.Low = 0
	sub.Week13Low = 0
	sub.Week13High = 0
	sub.Week26Low = 0
	sub.Week26High = 0
	sub.Week52Low = 0
	sub.Week52High = 0
	sub.bidYield, sub.askYield, sub.lastYield = nil, nil, nil
	sub.LastAt = time.Time{}
	sub.BidAt = time.Time{}
	sub.AskAt = time.Time{}
	sub.MarkAt = time.Time{}
	sub.CloseAt = time.Time{}
	sub.LastTradeTime = time.Time{}
	sub.LastTickAt = time.Time{}
	sub.LastPriceTickAt = time.Time{}
	sub.IV = 0
	sub.LastTime = time.Time{}
	sub.Observed = false
	sub.delayedTicks = false
	sub.rejectedReqID = 0
}

// UnsubscribeMarketData drops the streaming reader of the normalized symbol or
// route key. When no brief-quote or other option reader still holds the line,
// it removes the line from the local subscription cache and best-effort
// cancels its live broker request. It is idempotent when no matching
// subscription exists. For routed subscriptions,
// pass the key returned by [Connector.SubscribeMarketDataWithContract].
func (c *Connector) UnsubscribeMarketData(symbol string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return c.UnsubscribeMarketDataContext(ctx, symbol)
}

// UnsubscribeMarketDataContext removes a shared cache entry and best-effort
// cancels on its originating session. It does not hold the cache mutex during
// wire I/O. The caller owns the cancellation deadline.
func (c *Connector) UnsubscribeMarketDataContext(ctx context.Context, symbol string) error {
	return c.unsubscribeMarketData(ctx, symbol, nil, nil)
}

func (c *Connector) unsubscribeMarketData(ctx context.Context, symbol string, binding *ConnectorSessionBinding, expected *Subscription) error {
	return c.unsubscribeQuoteReader(ctx, symbol, binding, expected, externalQuoteReader)
}

// UnsubscribeSharedMarketDataForSession releases a shared line only if binding still
// names the cache generation. Retired callers cannot remove a successor line.
func (c *Connector) UnsubscribeSharedMarketDataForSession(ctx context.Context, binding ConnectorSessionBinding, symbol string) error {
	return c.unsubscribeMarketData(ctx, symbol, &binding, nil)
}

// unsubscribeQuoteReader drops one reader of a line and removes the line,
// cancelling it on the wire, when no reader is left. The count and the
// removal are one lock hold.
func (c *Connector) unsubscribeQuoteReader(ctx context.Context, symbol string, binding *ConnectorSessionBinding, expected *Subscription, reader quoteReader) error {
	symbol = strings.ToUpper(symbol)
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	var epoch uint64
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	c.subMu.Lock()
	if binding != nil {
		if !c.SessionCurrent(*binding) {
			c.subMu.Unlock()
			return nil
		}
		conn = binding.connection
		epoch = binding.epoch
	}
	sub, exists := c.subscriptions[symbol]
	if !exists || expected != nil && sub != expected {
		c.subMu.Unlock()
		return nil
	}
	if reader == briefQuoteReader {
		if sub.briefReaders > 0 {
			sub.briefReaders--
		}
		if sub.briefReaders > 0 || sub.externalReaders > 0 || sub.optionReaders > 0 {
			c.subMu.Unlock()
			return nil
		}
	} else {
		if sub.optionReaders > 1 {
			sub.optionReaders--
			c.subMu.Unlock()
			return nil
		}
		if sub.briefReaders > 0 {
			sub.externalReaders = 0
			c.subMu.Unlock()
			return nil
		}
	}
	if sub.optionSession.connection != nil {
		conn, epoch = sub.optionSession.connection, sub.optionSession.epoch
	}
	if sub.liveRetryTimer != nil {
		sub.liveRetryTimer.Stop()
	}
	delete(c.subscriptions, symbol)
	if c.reqIDMap[sub.ReqID] == symbol {
		delete(c.reqIDMap, sub.ReqID)
	}
	reqID, wire := sub.ReqID, wireCancelNeeded(sub)
	// Keep admission closed until the retired option route is removed. A
	// replacement socket may reuse this request ID for the same option key.
	c.optMu.Lock()
	if c.optReqIDs[reqID] == symbol {
		delete(c.optReqIDs, reqID)
	}
	c.optMu.Unlock()
	c.subMu.Unlock()
	if sub.optionSession.connection != nil && !c.SessionCurrent(sub.optionSession) {
		conn.releaseMarketDataSlotAtEpoch(reqID, epoch)
		return nil
	}
	if conn != nil && conn.IsConnected() && reqID != 0 {
		if wire {
			return conn.releaseMarketDataLineForEpoch(ctx, reqID, epoch)
		}
		conn.releaseMarketDataSlotAtEpoch(reqID, epoch)
	}
	return nil
}

// AcquireBriefQuote ensures a market-data subscription exists for symbol
// without disturbing a shared line held by another subscriber (such as
// marketlines.Manager or display). The returned release function unsubscribes only when
// no external subscriber and no other brief reader remain.
//
// The reader is counted under the same lock hold that finds or records the
// line, and release decides and removes it under one lock hold too: a brief
// reader that saw another subscriber's line as its own, or a release racing
// a new subscriber, had cancelled a stream still in use.
func (c *Connector) AcquireBriefQuote(ctx context.Context, symbol string, fields []string) (func(), error) {
	if c == nil {
		return func() {}, ErrIBKRUnavailable
	}
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	c.subMu.Lock()
	sub := c.subscriptions[sym]
	if sub != nil {
		sub.addQuoteReader(briefQuoteReader)
	}
	c.subMu.Unlock()
	var err error
	if sub == nil {
		if c.briefQuoteOpenHook != nil {
			c.briefQuoteOpenHook()
		}
		sub, err = c.subscribeMarketData(ctx, sym, fields, briefQuoteReader)
	}
	if sub == nil {
		return func() {}, err
	}
	return sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.unsubscribeQuoteReader(ctx, sym, nil, sub, briefQuoteReader)
	}), err
}

// MarketDataForSymbol returns a detached point-in-time copy of one symbol's
// cached market data without copying the entire subscription map.
func (c *Connector) MarketDataForSymbol(symbol string) (*MarketData, bool) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub, ok := c.subscriptions[symbol]
	if !ok || sub == nil {
		return nil, false
	}
	return c.snapshotSubscriptionLocked(symbol, sub), true
}

// MarketDataSnapshot returns a detached point-in-time copy of all locally
// tracked streaming subscriptions. The returned map and MarketData values may
// be mutated by the caller. Zero fields can represent data not yet observed.
// Timestamp carries the subscription's bookkeeping clock, which is seeded at
// subscribe time; LastTickAt is the any-tick liveness clock; LastPriceTickAt
// is the accepted-price observation clock. The latter two are zero until their
// respective tick class arrives. None guarantees broker-source freshness.
func (c *Connector) MarketDataSnapshot() map[string]*MarketData {
	c.subMu.RLock()
	defer c.subMu.RUnlock()

	data := make(map[string]*MarketData, len(c.subscriptions))
	for symbol, sub := range c.subscriptions {
		data[symbol] = c.snapshotSubscriptionLocked(symbol, sub)
	}
	return data
}

func (c *Connector) snapshotSubscriptionLocked(symbol string, sub *Subscription) *MarketData {
	dataType, settled := c.subscriptionFeed(sub)
	if sub.previousQuote != nil && sub.LastPriceTickAt.IsZero() {
		dataType, settled = sub.previousDataType, true
		sub = sub.previousQuote
	}
	return &MarketData{
		FeedType:        dataType,
		FeedPending:     !settled,
		Symbol:          symbol,
		Currency:        subscriptionCurrency(sub),
		Bid:             sub.Bid,
		Ask:             sub.Ask,
		Last:            sub.LastPrice,
		MarkPrice:       sub.MarkPrice,
		BidSize:         int(sub.BidSize),
		AskSize:         int(sub.AskSize),
		Volume:          sub.Volume,
		VolumeObserved:  sub.VolumeObserved,
		VolumeAt:        sub.VolumeAt,
		AvgVolume:       sub.AvgVolume,
		LastTickAt:      sub.LastTickAt,
		LastPriceTickAt: sub.LastPriceTickAt,
		LastAt:          sub.LastAt, BidAt: sub.BidAt, AskAt: sub.AskAt, MarkAt: sub.MarkAt, CloseAt: sub.CloseAt,
		LastTradeTime:     sub.LastTradeTime,
		OpenInt:           sub.OpenInt,
		OpenIntObserved:   sub.OpenIntObserved,
		ShortableShares:   sub.ShortableShares,
		ShortableObserved: sub.ShortableObserved,
		ShortableTickAt:   sub.ShortableTickAt,
		Close:             sub.PrevClose,
		Open:              sub.Open,
		High:              sub.High,
		Low:               sub.Low,
		Week13Low:         sub.Week13Low,
		Week13High:        sub.Week13High,
		Week26Low:         sub.Week26Low,
		Week26High:        sub.Week26High,
		Week52Low:         sub.Week52Low,
		Week52High:        sub.Week52High,
		IV:                sub.IV,
		BidYield:          cloneYield(sub.bidYield),
		AskYield:          cloneYield(sub.askYield),
		LastYield:         cloneYield(sub.lastYield),
		Timestamp:         sub.LastTime,
	}
}

// subscriptionCurrency is the currency a subscription's prices are in: the
// contract it was sent with, as the read route left it. Empty when unknown.
func subscriptionCurrency(sub *Subscription) string {
	switch {
	case sub.readCurrency != "":
		return sub.readCurrency
	case sub.replaySpec != nil && sub.replaySpec.contract.Currency != "":
		return sub.replaySpec.contract.Currency
	}
	return sub.exactContract.Currency
}
