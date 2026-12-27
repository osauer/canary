// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
)

type marketDataSlot struct {
	epoch    uint64
	acquired time.Time
	owner    string
	// cancelOwed marks a line whose cancel is still to be sent
	// (settleMarketDataCancel).
	cancelOwed bool
}

// logMarketDataSlotCensus reports bounded owner/age counts, never contracts or
// request IDs. One record per minute is enough to diagnose persistent holders.
func (c *Connection) logMarketDataSlotCensus() {
	now := time.Now()
	c.marketDataSlotsMu.Lock()
	defer c.marketDataSlotsMu.Unlock()
	if now.Sub(c.marketDataCensusAt) < time.Minute {
		return
	}
	c.marketDataCensusAt = now
	owners := map[string]int{}
	var oldest time.Duration
	// owed counts lines whose cancel has not reached the Gateway yet.
	owed := 0
	for _, slot := range c.marketDataSlots {
		owners[slot.owner]++
		oldest = max(oldest, now.Sub(slot.acquired))
		if slot.cancelOwed {
			owed++
		}
	}
	marketLogger.Warnf("market data pool saturated: holders=%d owners=%v oldest=%s cancel_owed=%d", len(c.marketDataSlots), owners, oldest.Round(time.Second), owed)
}

// acquireMarketDataSlot acquires a market data slot and records the holding
// reqID so subsequent releases (by error or by Cancel) are idempotent.
func (c *Connection) acquireMarketDataSlot(ctx context.Context, reqID int, owner ...string) error {
	label := "unknown"
	if len(owner) != 0 {
		label = owner[0]
	}
	return c.acquireMarketDataSlotForEpoch(ctx, reqID, c.BrokerSessionEpoch(), label)
}

func (c *Connection) acquireMarketDataSlotForEpoch(ctx context.Context, reqID int, epoch uint64, owner string) error {
	if c.rateLimiter == nil {
		return nil
	}
	if c.rateLimiter.marketDataSubs.Count() == cap(c.rateLimiter.marketDataSubs.ch) {
		c.logMarketDataSlotCensus()
	}
	if err := c.rateLimiter.marketDataSubs.acquireUntil(ctx, c.marketDataAdmissionEnded(c.outboundSessionState.Load())); err != nil {
		return err
	}
	c.marketDataSlotsMu.Lock()
	err := ctx.Err()
	if err == nil && c.BrokerSessionEpoch() != epoch {
		err = fmt.Errorf("broker socket generation changed during market-data slot admission")
	}
	if err == nil {
		if _, exists := c.marketDataSlots[reqID]; exists {
			err = fmt.Errorf("market-data request already owns a slot")
		}
	}
	if err != nil {
		c.marketDataSlotsMu.Unlock()
		c.rateLimiter.ReleaseMarketDataSlot()
		return err
	}
	c.marketDataSlots[reqID] = marketDataSlot{epoch: epoch, acquired: time.Now(), owner: owner}
	c.marketDataSlotsMu.Unlock()
	return nil
}

// errMarketDataAdmissionEnded refuses a request whose session ended while it
// waited for a market-data line.
var errMarketDataAdmissionEnded = errors.New("broker session ended while the request waited for a market-data line")

// closedMarketDataAdmission is the admission of a session that has ended.
var closedMarketDataAdmission = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// marketDataAdmissionEnded returns a channel that closes when the outbound
// session generation admitted ends. A line held on a session is released by
// its holder or, on a Connection that reconnects, wholesale at the reconnect
// (invalidateUnstampedObservationAuthority). The daemon redials on a new
// Connection instead, so the old pool is never drained and a request parked
// on it would wait for as long as its context lives: once the
// dealer-gamma refresh, whose context has no deadline, was parked on a full
// pool when the 16:30:48 redial replaced the connection, and no gamma was
// computed until the daemon restarted. It is the line pool's counterpart of
// withSessionTransport. A request that arrives with no live session (the
// state's low bit) is refused at once: no line can be requested then.
func (c *Connection) marketDataAdmissionEnded(admitted uint64) <-chan struct{} {
	c.marketDataSlotsMu.Lock()
	defer c.marketDataSlotsMu.Unlock()
	if admitted&1 != 0 || c.outboundSessionState.Load() != admitted {
		return closedMarketDataAdmission
	}
	if c.marketDataAdmission == nil {
		c.marketDataAdmission = make(chan struct{})
	}
	return c.marketDataAdmission
}

// endMarketDataAdmission wakes every request waiting for a line on the
// outbound session generation that was just revoked.
func (c *Connection) endMarketDataAdmission() {
	c.marketDataSlotsMu.Lock()
	if c.marketDataAdmission != nil {
		close(c.marketDataAdmission)
		c.marketDataAdmission = nil
	}
	c.marketDataSlotsMu.Unlock()
}

// releaseMarketDataSlot releases a market data slot iff this reqID currently
// holds one. Error handlers and CancelMarketData both call this for the same
// reqID; the bookkeeping makes the call idempotent so the underlying semaphore
// never over-releases.
func (c *Connection) releaseMarketDataSlot(reqID int) {
	c.releaseMarketDataSlotAtEpoch(reqID, 0)
}

// releaseMarketDataSlotAtEpoch releases reqID only when its slot belongs to
// epoch. A zero epoch is the compatibility form for a current synchronous
// caller. Exact stale cleanup uses a nonzero epoch so a retired subscription
// can never release a successor socket's reused request ID.
func (c *Connection) releaseMarketDataSlotAtEpoch(reqID int, epoch uint64) {
	if c.rateLimiter == nil {
		return
	}
	c.marketDataSlotsMu.Lock()
	slot, held := c.marketDataSlots[reqID]
	if held && (epoch == 0 || slot.epoch == epoch) {
		delete(c.marketDataSlots, reqID)
	} else {
		held = false
	}
	c.marketDataSlotsMu.Unlock()
	if held {
		c.rateLimiter.ReleaseMarketDataSlot()
	}
}

func (c *Connection) registerStartAPIFailure() time.Duration {
	c.startAPIMu.Lock()
	defer c.startAPIMu.Unlock()

	c.startAPIFailures++
	c.lastStartAPIFailure = time.Now()

	switch {
	case c.startAPIFailures == 1:
		return 2 * time.Second
	case c.startAPIFailures == 2:
		return 5 * time.Second
	case c.startAPIFailures <= 4:
		return 15 * time.Second
	case c.startAPIFailures <= 6:
		return 30 * time.Second
	default:
		return time.Minute
	}
}

func (c *Connection) resetStartAPIFailure() {
	c.startAPIMu.Lock()
	c.startAPIFailures = 0
	c.lastStartAPIFailure = time.Time{}
	c.sessionStartErr, c.sessionStartRead = nil, 0
	c.startAPIMu.Unlock()
}

// Public API methods

// SetMarketDataType sets the market data type (live, delayed, etc.)
func (c *Connection) SetMarketDataType(dataType int) error {
	if dataType < 1 || dataType > 4 {
		return fmt.Errorf("invalid market data type %d", dataType)
	}
	return c.setMarketDataTypeAtEpoch(dataType, c.BrokerSessionEpoch())
}

// restoreFrozenMarketDataTypeUnlessCompeting restores frozen mode when safe.
func (c *Connection) restoreFrozenMarketDataTypeUnlessCompeting() error {
	c.competingMu.RLock()
	defer c.competingMu.RUnlock()
	if c.competingLiveSession {
		return nil
	}
	return c.SetMarketDataType(2)
}

func (c *Connection) setMarketDataTypeAtEpoch(dataType int, epoch uint64) error {
	msg := c.encodeMsg(reqMarketDataType, 1, dataType)
	return c.sendMessageWithTypeContextForEpochGuarded(context.Background(), msg, RequestTypeGeneral, epoch, true, nil)
}

// MarketDataType returns the current market data type for a reqID.
// 1=RealTime, 2=Frozen, 3=Delayed, 4=DelayedFrozen. 0 if unknown.
func (c *Connection) MarketDataType(reqID int) int {
	dataType, _ := c.marketDataTypeSettled(reqID)
	return dataType
}

// liveFeedSettle is how long a line called live can still be corrected. On a
// closed market the gateway calls many new lines live and then frozen, 420 ms
// later at the slowest seen; the last price can come before or after that. US
// stocks it never corrects: only the market calendar tells their last price
// from a live one.
const liveFeedSettle = 500 * time.Millisecond

// marketDataTypeSettled is MarketDataType, and whether the notice can be relied
// on: a line called live within liveFeedSettle cannot.
func (c *Connection) marketDataTypeSettled(reqID int) (dataType int, settled bool) {
	c.mktDataTypeMu.RLock()
	defer c.mktDataTypeMu.RUnlock()
	dataType = c.mktDataType[reqID]
	return dataType, dataType != 1 || time.Since(c.mktLiveSince[reqID]) >= liveFeedSettle
}

func (c *Connection) recordHeartbeatAtEpoch(epoch uint64, heartbeatNano int64) bool {
	if c == nil || heartbeatNano <= 0 {
		return false
	}
	c.inboundEpochMu.RLock()
	defer c.inboundEpochMu.RUnlock()
	if epoch != c.BrokerSessionEpoch() {
		return false
	}
	c.lastHeartbeatNano.Store(heartbeatNano)
	return true
}

func (c *Connection) processMarketDataTypeAtEpoch(fields []string, epoch uint64) bool {
	if len(fields) < 4 {
		return false
	}
	rid, err := strconv.Atoi(fields[2])
	if err != nil {
		return false
	}
	dt, err := strconv.Atoi(fields[3])
	if err != nil {
		return false
	}
	c.inboundEpochMu.RLock()
	defer c.inboundEpochMu.RUnlock()
	if epoch != c.BrokerSessionEpoch() {
		return false
	}
	c.mktDataTypeMu.Lock()
	if dt == 1 && c.mktDataType[rid] != 1 {
		c.mktLiveSince[rid] = time.Now()
	}
	c.mktDataType[rid] = dt
	c.mktDataTypeMu.Unlock()
	ibkrLogger.Debugf("[cid=%d] MarketDataType notice: reqID=%d, type=%d", c.config.ClientID, rid, dt)
	return true
}

// RequestMarketData subscribes to market data for a symbol within ctx.
func (c *Connection) RequestMarketData(ctx context.Context, symbol string) (int, error) {
	secType, exchange, currency, primaryExchange := classifySymbol(symbol)
	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	// For equities IBKR expects primary exchange blank unless explicitly requested.
	if contract.SecType == "STK" {
		contract.PrimaryExch = ""
	}

	return c.RequestMarketDataWithContract(ctx, contract, "100,101,104,106,165,221,233,236", false, false)
}

// RequestMarketDataWithContract issues reqMktData for contract within ctx.
func (c *Connection) RequestMarketDataWithContract(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool) (int, error) {
	return c.requestMarketDataWithContract(ctx, contract, genericTicks, snapshot, regulatorySnap, nil)
}

func (c *Connection) requestMarketDataWithContract(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, beforeSend func(reqID int) func()) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketData"); err != nil {
		return 0, err
	}
	if contract.Symbol == "" {
		return 0, fmt.Errorf("contract symbol is required for market data")
	}
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	if err := ensureASCII("symbol", contract.Symbol); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	// Copy the contract to avoid caller mutations affecting queued send.
	contractCopy := contract
	c.registerReqAlias(ctx, reqID, contractCopy)

	fields := c.buildReqMktDataFields(contractCopy, reqID, genericTicks, snapshot, regulatorySnap)
	msg := c.encodeMsg(fields...)

	owner := "quote"
	if contract.SecType == "OPT" {
		owner = "option_quote"
	}
	if err := c.acquireMarketDataSlot(ctx, reqID, owner); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	var cleanup func()
	if beforeSend != nil {
		cleanup = beforeSend(reqID)
	}

	marketLogger.Debugf("Requesting market data for %s (ReqID: %d, SecType: %s, Exchange: %s, Primary: %s, ConID: %d)",
		contractCopy.Symbol, reqID, contractCopy.SecType, contractCopy.Exchange, contractCopy.PrimaryExch, contractCopy.ConID)

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeMarketData); err != nil {
		if cleanup != nil {
			cleanup()
		}
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request market data: %w", err)
	}

	return reqID, nil
}

// requestMarketDataWithContractForEpoch is the exact-socket form used by
// broker-write previews. It binds both request-ID allocation and the final
// transport check to expectedEpoch, preventing reconnect-crossing requests.
func (c *Connection) requestMarketDataWithContractForEpoch(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, expectedEpoch uint64, beforeSend func(reqID int) func()) (int, error) {
	return c.requestMarketDataWithContractForEpochMode(ctx, contract, genericTicks, snapshot, regulatorySnap, expectedEpoch, true, 0, beforeSend)
}

// requestSharedMarketDataWithContractForEpoch is the reconnect-safe form used
// when a shared read subscription must be re-issued on its originating socket.
// Unlike broker-write evidence, a shared subscription may be replayed after reconnect.
func (c *Connection) requestSharedMarketDataWithContractForEpoch(ctx context.Context, contract Contract, genericTicks string, expectedEpoch uint64, beforeSend func(reqID int) func()) (int, error) {
	return c.requestMarketDataWithContractForEpochMode(ctx, contract, genericTicks, false, false, expectedEpoch, false, 0, beforeSend)
}

func (c *Connection) requestMarketDataWithContractForEpochMode(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, expectedEpoch uint64, requireExactContract bool, dataType int, beforeSend func(reqID int) func()) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketData"); err != nil {
		return 0, err
	}
	if requireExactContract && contract.ConID <= 0 && !isExplicitSessionFXContract(contract) {
		return 0, fmt.Errorf("exact market-data contract requires positive ConID or explicit CASH/IDEALPRO pair")
	}
	if contract.Symbol == "" {
		return 0, fmt.Errorf("contract symbol is required for market data")
	}
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	if err := ensureASCII("symbol", contract.Symbol); err != nil {
		return 0, err
	}
	reqID, epoch, err := c.reserveNextRequestIDForEpoch(expectedEpoch)
	if err != nil {
		return 0, err
	}
	if _, err := c.claimRequestIDForEpoch(reqID, epoch); err != nil {
		return 0, err
	}
	contractCopy := contract
	c.registerReqAlias(ctx, reqID, contractCopy)
	msg := c.encodeMsg(c.buildReqMktDataFields(contractCopy, reqID, genericTicks, snapshot, regulatorySnap)...)
	owner := "epoch_quote"
	if contract.SecType == "OPT" {
		owner = "option_quote"
	}
	if err := c.acquireMarketDataSlotForEpoch(ctx, reqID, expectedEpoch, owner); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	var cleanup func()
	if beforeSend != nil {
		cleanup = beforeSend(reqID)
	}
	if err := c.sendMessageWithMarketDataMode(ctx, msg, RequestTypeMarketData, expectedEpoch, true, nil, dataType); err != nil {
		if cleanup != nil {
			cleanup()
		}
		c.releaseMarketDataSlotAtEpoch(reqID, expectedEpoch)
		return 0, fmt.Errorf("failed to request exact market data: %w", err)
	}
	return reqID, nil
}

func (c *Connection) buildReqMktDataFields(contract Contract, reqID int, genericTicks string, snapshot bool, regulatorySnap bool) []any {
	// All fields required for serverVersion >= 124
	// Per official IBKR API reqMktData message version 11

	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}

	multiplierField := ""
	if contract.Multiplier != 0 {
		multiplierField = strconv.Itoa(contract.Multiplier)
	}

	fields := []any{
		reqMktData,
		11, // message version
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField,
		contract.Right,
		multiplierField,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
	}

	if contract.SecType == "BAG" {
		fields = append(fields, 0) // combo legs count
	}

	fields = append(fields,
		false, // deltaNeutral
		genericTicks,
		snapshot,
		regulatorySnap,
		"", // mktDataOptions (chart options)
	)

	return fields
}

// RequestHistoricalData submits an HMDS request for historical data and
// honors ctx while waiting for rate-limiter admission. The beforeSend
// callback is invoked after the reqID is allocated but before the message is
// sent, allowing callers to register tracking state safely. The parameter
// list past whatToShow mirrors the reqHistoricalData wire message
// field-for-field (useRTH, includeExpired, formatDate, keepUpToDate).
func (c *Connection) RequestHistoricalData(ctx context.Context, contract Contract, endDateTime, duration, barSize, whatToShow string, useRTH bool, includeExpired bool, formatDate int, keepUpToDate bool, beforeSend func(int)) (int, error) {
	return c.requestHistoricalDataWithIDGuard(ctx, contract, endDateTime, duration, barSize, whatToShow, useRTH, includeExpired, formatDate, keepUpToDate, nil, beforeSend)
}

// requestHistoricalDataWithIDGuard is the narrow internal form used when a
// caller needs an additional request-ID ownership guard around the shared
// monotonic broker namespace. The guard is bounded; it never guesses from
// broker prose or silently sends an id that the caller rejected.
func (c *Connection) requestHistoricalDataWithIDGuard(ctx context.Context, contract Contract, endDateTime, duration, barSize, whatToShow string, useRTH bool, includeExpired bool, formatDate int, keepUpToDate bool, requestIDAllowed func(int) bool, beforeSend func(int)) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestHistoricalData"); err != nil {
		return 0, err
	}

	// Defensive assertion: Prevent byte-shift MART/BOE errors by blocking conID=0 requests
	// at the protocol encoder level. This is the third layer of defense (after guards in
	// FetchHistoricalDailyBars:2532 and fetchHistoricalWithContract:2668).
	if contract.ConID == 0 {
		ibkrLogger.Errorf("[cid=%d] PROTOCOL VIOLATION: attempted historical request with conID=0 for symbol=%s exchange=%s (would cause MART byte-shift error at IBKR gateway)",
			c.config.ClientID, contract.Symbol, contract.Exchange)
		return 0, fmt.Errorf("PROTOCOL VIOLATION: attempted historical request with conID=0 for symbol=%s exchange=%s (would cause MART byte-shift error at IBKR gateway)",
			contract.Symbol, contract.Exchange)
	}

	duration = normalizeHistoricalDuration(duration)

	reqID, err := c.reserveRequestID(requestIDAllowed)
	if err != nil {
		return 0, err
	}

	multiplier := ""
	if contract.Multiplier != 0 {
		multiplier = strconv.Itoa(contract.Multiplier)
	}

	// Handle strike field: IB API expects empty string (not "0") for non-option contracts
	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}

	fields := make([]any, 0, 34)
	fields = append(fields,
		reqHistoricalData,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField, // use empty string for stocks/indices, actual value for options
		contract.Right,
		multiplier,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass, // Always sent (MIN_SERVER_VER_TRADING_CLASS=68 < 124)
	)

	fields = append(fields, includeExpired)
	if contract.SecIDType != "" || contract.SecID != "" {
		fields = append(fields, contract.SecIDType, contract.SecID)
	}

	fields = append(fields,
		endDateTime,
		barSize,    // IBKR API encodes barSizeSetting before durationStr (see twsapi v10)
		duration,   // durationStr follows barSizeSetting
		useRTH,     // useRTH flag is encoded before whatToShow
		whatToShow, // whatToShow string must follow useRTH
		formatDate,
	)

	if contract.SecType == "BAG" {
		fields = append(fields, 0) // combo legs count (unsupported)
	}

	// Always sent for serverVersion >= 124
	fields = append(fields, keepUpToDate)

	// Always sent (MIN_SERVER_VER_LINKING=70 < 124)
	fields = append(fields, "") // chart options (unused)

	msg := c.encodeMsg(fields...)

	// Enhanced diagnostics: Log contract details when wire hex logging is enabled
	// This helps diagnose byte-shift issues (MART/BOE errors)
	if c.logWireHex {
		wireLogger.Debugf("[cid=%d] Historical reqID=%d conID=%d symbol=%s exchange=%s primary=%s fields=%d msgLen=%d",
			c.config.ClientID, reqID, contract.ConID, contract.Symbol, contract.Exchange, contract.PrimaryExch, len(fields), len(msg))
	}

	if beforeSend != nil {
		beforeSend(reqID)
	}

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeHistorical); err != nil {
		return 0, fmt.Errorf("failed to request historical data: %w", err)
	}

	return reqID, nil
}

// normalizeHistoricalDuration coerces legacy day-based durations into IBKR-compliant
// year tokens above the 365-day limit, preventing IBKR error 321.
func normalizeHistoricalDuration(duration string) string {
	parts := strings.Fields(strings.TrimSpace(duration))
	if len(parts) != 2 {
		return duration
	}

	value, err := strconv.Atoi(parts[0])
	if err != nil || value <= 0 {
		return duration
	}

	unit := strings.ToUpper(parts[1])
	switch unit {
	case "D", "DAY", "DAYS":
		if value > 365 {
			return formatHistoricalDuration(value)
		}
		return fmt.Sprintf("%d D", value)
	default:
		return duration
	}
}

// CancelHistoricalData cancels an active historical request and honors ctx
// while waiting for rate-limiter admission.
func (c *Connection) CancelHistoricalData(ctx context.Context, reqID int) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("historical request ID must be a positive signed 32-bit integer")
	}
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	msg := c.encodeMsg(cancelHistoricalData, 1, reqID)
	return c.sendMessageWithTypeContext(ctx, msg, RequestTypeHistorical)
}

// RequestSecDefOptParams issues msg 78 (reqSecDefOptParams) to enumerate the
// option chain (expirations + strikes) for an underlying. The IBKR wire format
// (verified against ibapi.client.EClient.reqSecDefOptParams) has no version
// field — six total fields: msgID, reqID, underlyingSymbol, futFopExchange
// (empty for STK options), underlyingSecType, underlyingConId. The beforeSend
// callback runs after the reqID is allocated but before the message hits the
// wire so callers can register their per-request handler atomically.
func (c *Connection) RequestSecDefOptParams(underlyingSymbol, futFopExchange, underlyingSecType string, underlyingConId int, beforeSend func(int)) (int, error) {
	return c.requestSecDefOptParamsContext(context.Background(), underlyingSymbol, futFopExchange, underlyingSecType, underlyingConId, beforeSend)
}

func (c *Connection) requestSecDefOptParamsContext(ctx context.Context, underlyingSymbol, futFopExchange, underlyingSecType string, underlyingConId int, beforeSend func(int)) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if underlyingConId == 0 {
		return 0, fmt.Errorf("reqSecDefOptParams: underlying conID required")
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	msg := c.encodeMsg(
		reqSecDefOptParams,
		reqID,
		underlyingSymbol,
		futFopExchange,
		underlyingSecType,
		underlyingConId,
	)

	if beforeSend != nil {
		beforeSend(reqID)
	}

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeGeneral); err != nil {
		return 0, fmt.Errorf("failed to request sec def opt params: %w", err)
	}
	return reqID, nil
}

// RequestMarketDataWithPrimary subscribes to market data with an explicit
// primary-exchange hint, with ctx bounding contract resolution.
func (c *Connection) RequestMarketDataWithPrimary(ctx context.Context, symbol string, primaryExchange string) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketDataWithPrimary"); err != nil {
		return 0, err
	}
	if err := ensureASCII("symbol", symbol); err != nil {
		return 0, err
	}
	if err := ensureASCII("primary exchange", primaryExchange); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	// Determine security type and base exchange based on symbol
	secType, exchange, currency, primaryHint := classifySymbol(symbol)
	if primaryExchange == "" {
		primaryExchange = primaryHint
	}

	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	msg := c.encodeMsg(c.buildReqMktDataFields(contract, reqID, "100,101,104,106,165,221,233,236", false, false)...)

	if err := c.acquireMarketDataSlot(ctx, reqID, "primary_quote"); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	marketLogger.Debugf("Requesting market data for %s (ReqID: %d, SecType: %s, Exch: %s, Primary: %s)",
		symbol, reqID, secType, exchange, contract.PrimaryExch)

	if err := c.sendMessageWithType(msg, RequestTypeMarketData); err != nil {
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request market data: %w", err)
	}
	return reqID, nil
}

// RequestOptionsMarketData subscribes to market data for an option contract.
// ctx cancellation aborts the contract-resolution round trip, which would
// otherwise block up to 5 s × N exchange attempts even if the caller has
// already given up.
func (c *Connection) RequestOptionsMarketData(ctx context.Context, symbol string, expiry string, strike float64, right string) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestOptionsMarketData"); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	secType := "OPT"
	exchange := "SMART"
	primaryExchange := "CBOE"
	if hint := optionUnderlyingPrimaryExchangeHint(symbol); hint != "" {
		primaryExchange = hint
	}
	currency := "USD"

	expiryFormatted := expiry
	if len(expiry) == 10 && strings.Contains(expiry, "-") {
		expiryFormatted = strings.ReplaceAll(expiry, "-", "")
	}

	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	contract := Contract{
		Symbol:       symbol,
		SecType:      secType,
		Expiry:       expiryFormatted,
		Strike:       strike,
		Right:        strings.ToUpper(right),
		Multiplier:   100,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	if err := c.resolveOptionContract(ctx, &contract, 5*time.Second); err != nil {
		return 0, fmt.Errorf("resolve option contract failed: %w", err)
	}
	normalizeResolvedOptionMarketDataContract(&contract)

	msg := c.encodeMsg(c.buildReqMktDataFields(contract, reqID, "100,101,104,106,221,236", false, false)...)

	if err := c.acquireMarketDataSlot(ctx, reqID, "option_quote"); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}

	marketLogger.Infof("Requesting options market data for %s %s %.2f %s (ReqID: %d)",
		symbol, expiryFormatted, strike, right, reqID)

	if err := c.sendMessageWithType(msg, RequestTypeMarketData); err != nil {
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request options market data: %w", err)
	}

	return reqID, nil
}

// CancelMarketData cancels the market-data subscription identified by reqID.
func (c *Connection) CancelMarketData(reqID int) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("market-data request ID must be a positive signed 32-bit integer")
	}
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	return c.cancelMarketDataForEpoch(context.Background(), reqID, c.BrokerSessionEpoch())
}

func (c *Connection) cancelMarketDataForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("market-data request ID must be a positive signed 32-bit integer")
	}
	msg := c.encodeMsg(cancelMktData, 1, reqID)
	err := c.sendMessageWithTypeContextForEpoch(ctx, msg, RequestTypeMarketDataCancel, epoch, true)
	if err == nil {
		c.releaseMarketDataSlotAtEpoch(reqID, epoch)
	}
	return err
}

// releaseMarketDataLineForEpoch is cancelMarketDataForEpoch for a caller that
// has already dropped its record of the line: nobody else can cancel it, so a
// cancel that fails stays owed (settleMarketDataCancel). A caller that keeps
// its record on failure must not use it, or the late cancel would silence a
// line that caller still serves.
func (c *Connection) releaseMarketDataLineForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	err := c.cancelMarketDataForEpoch(ctx, reqID, epoch)
	if err != nil && reqID > 0 && reqID <= maxProtoInt32 {
		c.settleMarketDataCancel(c.encodeMsg(cancelMktData, 1, reqID), reqID, epoch)
	}
	return err
}

// marketDataCancelRetry is the first wait before a cancel that could not be
// sent is tried again; it doubles up to marketDataCancelRetryMax. Engineering
// pacing for a debt the connection owes the Gateway, not a limit on anything.
const (
	marketDataCancelRetry    = time.Second
	marketDataCancelRetryMax = 30 * time.Second
)

// settleMarketDataCancel keeps a cancel that could not be sent owed until it
// is sent or its session ends. Callers cancel once, most within a release
// window of a few seconds, and by then have dropped their record of the line,
// so a cancel that missed its window was never tried again: the Gateway kept
// streaming the line, its pool slot stayed held, and each such line was gone
// until the next redial. Lines nobody reads then fill the pool and their ticks
// keep the reader busy. On three days the full pool held 45 to 71
// option lines; the log could not say how many were orphans. The slot stays
// held while the cancel
// is owed, because the Gateway still counts the line. A reconnect on this
// Connection releases every slot itself, and the Gateway drops every line of
// a closed socket.
func (c *Connection) settleMarketDataCancel(msg []byte, reqID int, epoch uint64) {
	c.marketDataSlotsMu.Lock()
	slot, held := c.marketDataSlots[reqID]
	owed := held && slot.epoch == epoch && !slot.cancelOwed
	if owed {
		slot.cancelOwed = true
		c.marketDataSlots[reqID] = slot
	}
	c.marketDataSlotsMu.Unlock()
	if !owed {
		return
	}
	ended := c.marketDataAdmissionEnded(c.outboundSessionState.Load())
	wait := c.cancelRetryWait
	if wait <= 0 {
		wait = marketDataCancelRetry
	}
	go func() {
		// The retries end with the session: its sends are refused from then on.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-ended:
				cancel()
			case <-ctx.Done():
			}
		}()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if c.BrokerSessionEpoch() != epoch {
				return
			}
			// A 200 or 354 for the line may have released the slot
			// meanwhile; then nothing is owed any more.
			c.marketDataSlotsMu.Lock()
			slot, held := c.marketDataSlots[reqID]
			c.marketDataSlotsMu.Unlock()
			if !held || slot.epoch != epoch || !slot.cancelOwed {
				return
			}
			// Background lane: cancels that failed together must not queue
			// ahead of an order when they are tried again.
			if err := c.sendMessageWithTypeContextForEpoch(WithRequestPriority(ctx, PriorityBackground), msg, RequestTypeMarketDataCancel, epoch, true); err == nil {
				c.releaseMarketDataSlotAtEpoch(reqID, epoch)
				return
			}
			wait = min(2*wait, marketDataCancelRetryMax)
			// Up to a quarter more, so they do not all come due at once.
			timer.Reset(wait + time.Duration(rand.Int64N(int64(wait/4)+1)))
		}
	}()
}
