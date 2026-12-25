// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	contractHydrationWait  = 2 * time.Second
	contractHydrationPoll  = 25 * time.Millisecond
	contractHydrationGrace = 5 * time.Second
)

// HistoricalBar represents one OHLC bar returned by IBKR historical market
// data. Prices and Average use the contract's price units; Volume is the
// broker-reported volume. Time is parsed best-effort and is zero when parsing
// fails, while Date always retains the original broker value.
type HistoricalBar struct {
	Time     time.Time
	Date     string
	Open     float64
	High     float64
	Low      float64
	Close    float64
	Volume   int64
	Average  float64
	BarCount int
}

const minServerVerHistoricalDataEnd = 196

type historicalResult struct {
	start string
	end   string
	bars  []HistoricalBar
	err   error
}

type historicalRequest struct {
	sentAt                     time.Time
	maxBars                    int
	intraday                   bool
	symbol                     string
	result                     chan historicalResult
	strictDaily                bool
	waitForEnd                 bool
	requestOwnsNoticeCollision bool
	connection                 *Connection
	epoch                      uint64
	requireEpoch               bool
	bufferedBars               []HistoricalBar
	bufferedErr                error
}

type historicalExactFlight struct {
	done        chan struct{}
	connection  *Connection
	epoch       uint64
	completedAt time.Time
	expiresAt   time.Time
	bars        []HistoricalBar
	route       Contract
	err         error
}

const (
	historicalIdenticalRequestCooldown = 15 * time.Second
	historicalFeeRateBackendTimeout    = 45 * time.Second
	historicalExactRouteBackendTimeout = 5 * time.Second
	historicalExactRouteSuccessTTL     = 30 * time.Minute
)

// Historical failure categories are connector-authored classifications. They
// intentionally contain no broker prose and let daemon callers map failures
// onto their typed cross-surface contract without stringifying an error.
const (
	HistoricalFailureNotEntitled         = "not_entitled"
	HistoricalFailureNoData              = "no_data"
	HistoricalFailurePacing              = "pacing"
	HistoricalFailureGatewayUnavailable  = "gateway_unavailable"
	HistoricalFailureContractUnavailable = "contract_unavailable"
	HistoricalFailureProtocolRejected    = "protocol_rejected"
	HistoricalFailureInvalidPayload      = "invalid_payload"
)

// HistoricalRequestError reports a broker error from a historical-data
// request. RetryAfter is zero when the connector has no retry delay to suggest,
// and Message is untrusted broker text.
type HistoricalRequestError struct {
	Code       int
	Message    string
	RetryAfter time.Duration
	Category   string
}

// Error returns the broker message when present, otherwise a code-based description.
func (e *HistoricalRequestError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Category != "" {
		return "historical data " + e.Category
	}
	return fmt.Sprintf("historical data error %d", e.Code)
}

// Is reports a code-200 history rejection as [ErrContractNoDefinition]: the
// broker cannot define the contract as described, the same verdict a
// contract-details miss carries, so callers classify both alike. The code
// alone decides, as the redacted form of this error keeps no message.
func (e *HistoricalRequestError) Is(target error) bool {
	return target == ErrContractNoDefinition && (e.Code == 200 || historicalUnknownContract(e))
}

// As projects the historical broker rejection onto [*BrokerError].
func (e *HistoricalRequestError) As(target any) bool {
	if e == nil || e.Code == 0 {
		return false
	}
	dst, ok := target.(**BrokerError)
	if !ok {
		return false
	}
	*dst = &BrokerError{
		Code:       e.Code,
		Message:    e.Message,
		Category:   e.Category,
		RetryAfter: e.RetryAfter,
		Err:        e,
	}
	return true
}

// historicalUnknownContract reports IBKR's code 162 "Unknown contract": the
// history service no longer knows the contract, the same verdict as a code
// 200 (seen with WHLR, asked six times every five minutes as a route
// failure).
func historicalUnknownContract(e *HistoricalRequestError) bool {
	return e != nil && e.Code == 162 && strings.Contains(strings.ToUpper(e.Message), "UNKNOWN CONTRACT")
}

// HistoricalDataValidationError reports a connector-authored validation
// failure. Reason is an allowlisted token and never includes broker payload.
type HistoricalDataValidationError struct {
	Reason string
}

// Error returns a fixed connector-authored description and the allowlisted
// reason token; it never returns raw broker payload text.
func (e *HistoricalDataValidationError) Error() string {
	if e == nil || e.Reason == "" {
		return "historical data validation failed"
	}
	return "historical data validation failed: " + e.Reason
}

// failPendingHistorical fails the historical request owning reqID, if
// any, mirroring handleIBKRError's histPending branch (162 keeps its
// pacing backoff, anything else resets it). Informational codes leave the
// request running. Returns true when reqID belonged to a pending
// historical request.
func (c *Connector) failPendingHistorical(reqID, code int, message string) bool {
	if code == 0 || code == -1 || (code >= 2100 && code < 2200) {
		return false
	}
	c.historicalMu.Lock()
	hr, ok := c.historicalReqs[reqID]
	c.historicalMu.Unlock()
	if !ok {
		return false
	}
	hErr := &HistoricalRequestError{Code: code, Message: message}
	switch code {
	case 162:
		if hErr.Message == "" {
			hErr.Message = "historical data pacing violation"
		}
		hErr.RetryAfter = c.nextHistoricalBackoff(hr.symbol)
	case 321:
		if hErr.Message == "" {
			hErr.Message = "historical data request failed validation"
		}
		c.resetHistoricalBackoff(hr.symbol)
	default:
		c.resetHistoricalBackoff(hr.symbol)
	}
	c.failHistoricalRequest(reqID, hErr)
	return true
}

func historicalTimeoutWithinContext(ctx context.Context, timeout time.Duration) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	if dl, ok := ctx.Deadline(); ok {
		remaining := time.Until(dl)
		if remaining <= 0 {
			return 0, context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	return timeout, nil
}

func (c *Connector) handleHistoricalData(fields []string) {
	if len(fields) < 2 {
		return
	}

	// For serverVersion >= 124, no version field in historical data messages
	// (We require minimum serverVersion 124, so version field never present)
	idx := 1

	if idx >= len(fields) {
		return
	}

	reqID, err := strconv.Atoi(fields[idx])
	if err != nil {
		return
	}
	idx++

	req := c.getHistoricalRequest(reqID)
	if req == nil {
		return
	}
	if req.requireEpoch && !c.HistoricalSessionCurrent(HistoricalSessionBinding{connector: c, connection: req.connection, epoch: req.epoch}) {
		c.failHistoricalRequest(reqID, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable})
		return
	}

	serverVersion := 0
	if c.conn != nil {
		serverVersion = c.conn.ServerVersion()
	}
	legacyFormat := false
	if serverVersion > 0 {
		legacyFormat = serverVersion < minServerVerHistoricalDataEnd
	} else if idx < len(fields) {
		// Auto-detect: if next field is non-numeric treat as legacy header
		if _, err := strconv.Atoi(fields[idx]); err != nil {
			legacyFormat = true
		}
	}

	start := ""
	end := ""
	if legacyFormat {
		start = safeField(fields, &idx)
		end = safeField(fields, &idx)
	}

	count := 0
	var countErr error
	if idx < len(fields) {
		if v, err := strconv.Atoi(fields[idx]); err == nil {
			count = v
		} else {
			countErr = err
		}
		idx++
	}
	if req.strictDaily && (countErr != nil || count < 0) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "invalid_bar_count"})
		return
	}
	if req.maxBars > 0 && count > req.maxBars {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "series_size_limit"})
		return
	}
	bars, parseErr := parseHistoricalBars(fields, &idx, count, req.strictDaily)
	if parseErr != nil {
		c.failHistoricalRequest(reqID, parseErr)
		return
	}
	if req.strictDaily && !historicalPayloadConsumed(fields, idx) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "trailing_payload"})
		return
	}

	result := historicalResult{
		start: start,
		end:   end,
		bars:  bars,
	}
	if req.waitForEnd && !legacyFormat {
		if err := c.bufferHistoricalResult(reqID, result); err != nil {
			c.failHistoricalRequest(reqID, err)
		}
		return
	}
	c.completeHistoricalRequest(reqID, result)
}

// The wire decoder retains one final empty field for the protocol NUL delimiter.
// Accept that delimiter only; additional empty or nonempty fields are corruption.
func historicalPayloadConsumed(fields []string, idx int) bool {
	return idx == len(fields) || (idx == len(fields)-1 && fields[idx] == "")
}

func parseHistoricalBars(fields []string, idx *int, count int, strictDaily bool) ([]HistoricalBar, error) {
	// Each bar needs eight fields. Validate before trusting a wire count as an
	// allocation size, including for legacy non-strict callers.
	if count < 0 {
		return nil, &HistoricalDataValidationError{Reason: "invalid_bar_count"}
	}
	if *idx < 0 || *idx > len(fields) || count > (len(fields)-*idx)/8 {
		return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
	}
	bars := make([]HistoricalBar, 0, count)
	for range count {
		if *idx >= len(fields) {
			if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
			}
			break
		}

		dateStr := fields[*idx]
		*idx++
		// Require six scalar fields (open, high, low, close, volume, average)
		// plus barCount.
		if *idx+6 >= len(fields) {
			if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
			}
			break
		}

		values := [6]float64{}
		for i := range values {
			if strictDaily {
				value, err := strconv.ParseFloat(strings.TrimSpace(fields[*idx]), 64)
				if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
					return nil, &HistoricalDataValidationError{Reason: "invalid_numeric"}
				}
				if i < 4 && value < 0 {
					return nil, &HistoricalDataValidationError{Reason: "invalid_ohlc"}
				}
				values[i] = value
			} else {
				values[i] = parseFloat(fields[*idx])
			}
			*idx++
		}
		openVal, highVal, lowVal, closeVal := values[0], values[1], values[2], values[3]
		if strictDaily && (highVal < lowVal || highVal < openVal || highVal < closeVal || lowVal > openVal || lowVal > closeVal) {
			return nil, &HistoricalDataValidationError{Reason: "incoherent_ohlc"}
		}

		barCount := 0
		if *idx < len(fields) {
			if value, err := strconv.Atoi(fields[*idx]); err == nil {
				barCount = value
			} else if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "invalid_bar_count"}
			}
			*idx++
		}

		barTime, timeErr := parseHistoricalTimestamp(dateStr)
		if strictDaily && timeErr != nil {
			return nil, &HistoricalDataValidationError{Reason: "invalid_daily_as_of"}
		}
		bars = append(bars, HistoricalBar{
			Time:     barTime,
			Date:     dateStr,
			Open:     openVal,
			High:     highVal,
			Low:      lowVal,
			Close:    closeVal,
			Volume:   int64(values[4]),
			Average:  values[5],
			BarCount: barCount,
		})
	}
	return bars, nil
}

func (c *Connector) handleHistoricalDataEnd(fields []string) {
	// Accept modern unversioned and legacy versioned end receipts. The wire
	// decoder retains the final delimiter; it is not an additional data field.
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	idx := 1
	switch len(fields) {
	case 4: // message, request, start, end
	case 5: // message, version, request, start, end
		if fields[1] != "6" {
			return
		}
		idx = 2
	default:
		return
	}

	reqID, err := strconv.Atoi(fields[idx])
	if err != nil {
		return
	}
	idx++
	if req := c.getHistoricalRequest(reqID); req != nil && req.requireEpoch &&
		!c.HistoricalSessionCurrent(HistoricalSessionBinding{connector: c, connection: req.connection, epoch: req.epoch}) {
		c.failHistoricalRequest(reqID, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable})
		return
	}

	start := ""
	if idx < len(fields) {
		start = fields[idx]
		idx++
	}
	end := ""
	if idx < len(fields) {
		end = fields[idx]
		idx++
	}
	if req := c.getHistoricalRequest(reqID); req != nil && req.strictDaily && !historicalPayloadConsumed(fields, idx) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "trailing_payload"})
		return
	}

	c.historicalMu.Lock()
	req := c.historicalReqs[reqID]
	result := historicalResult{start: start, end: end}
	if req != nil {
		result.bars = slices.Clone(req.bufferedBars)
		result.err = req.bufferedErr
	}
	c.historicalMu.Unlock()
	c.completeHistoricalRequest(reqID, result)
}

func safeField(fields []string, idx *int) string {
	if *idx >= len(fields) {
		return ""
	}
	val := fields[*idx]
	*idx = *idx + 1
	return val
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseHistoricalTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty historical timestamp")
	}

	normalized := strings.ReplaceAll(raw, "  ", " ")

	layouts := []string{
		"20060102 15:04:05",
		"20060102",
	}

	for _, layout := range layouts {
		if ts, err := time.ParseInLocation(layout, normalized, time.UTC); err == nil {
			return ts, nil
		}
	}
	if epoch, err := strconv.ParseInt(normalized, 10, 64); err == nil && epoch > 0 {
		return time.Unix(epoch, 0).UTC(), nil
	}

	return time.Time{}, fmt.Errorf("unable to parse historical timestamp: %s", raw)
}

func (c *Connector) getHistoricalRequest(reqID int) *historicalRequest {
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	return c.historicalReqs[reqID]
}

type historicalRequestOptions struct {
	endDateTime                string
	maxBars                    int
	chartBarSize               string
	chartOutsideRTH            bool
	strictDaily                bool
	waitForEnd                 bool
	requestOwnsNoticeCollision bool
	formatDate                 int
	session                    HistoricalSessionBinding
	requireEpoch               bool
}

func (c *Connector) createHistoricalRequestWithOptions(reqID int, symbol string, options historicalRequestOptions) *historicalRequest {
	req := &historicalRequest{
		sentAt:   time.Now(),
		intraday: options.chartBarSize != "" && options.chartBarSize != "1 day", symbol: symbol,
		result:                     make(chan historicalResult, 1),
		strictDaily:                options.strictDaily,
		maxBars:                    options.maxBars,
		waitForEnd:                 options.waitForEnd,
		requestOwnsNoticeCollision: options.requestOwnsNoticeCollision,
		connection:                 options.session.connection,
		epoch:                      options.session.epoch,
		requireEpoch:               options.requireEpoch,
	}
	c.historicalMu.Lock()
	c.historicalReqs[reqID] = req
	c.historicalMu.Unlock()
	return req
}

func (c *Connector) bufferHistoricalResult(reqID int, res historicalResult) error {
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	req := c.historicalReqs[reqID]
	if req == nil {
		return nil
	}
	if req.maxBars > 0 && len(res.bars) > req.maxBars-len(req.bufferedBars) {
		return &HistoricalDataValidationError{Reason: "series_size_limit"}
	}
	if req.strictDaily {
		barKey := func(bar HistoricalBar) string {
			if req.intraday {
				return bar.Time.UTC().Format(time.RFC3339Nano)
			}
			return bar.Time.UTC().Format("2006-01-02")
		}
		seen := make(map[string]struct{}, len(req.bufferedBars)+len(res.bars))
		for _, bar := range req.bufferedBars {
			seen[barKey(bar)] = struct{}{}
		}
		for _, bar := range res.bars {
			date := barKey(bar)
			if _, duplicate := seen[date]; duplicate {
				return &HistoricalDataValidationError{Reason: "duplicate_session_date"}
			}
			seen[date] = struct{}{}
		}
	}
	req.bufferedBars = append(req.bufferedBars, res.bars...)
	if res.err != nil {
		req.bufferedErr = res.err
	}
	return nil
}

func (c *Connector) completeHistoricalRequest(reqID int, res historicalResult) {
	c.historicalMu.Lock()
	req, ok := c.historicalReqs[reqID]
	if ok {
		delete(c.historicalReqs, reqID)
	}
	c.historicalMu.Unlock()
	if !ok {
		return
	}
	req.result <- res
	close(req.result)
	if len(res.bars) > 0 {
		c.resetHistoricalBackoff(req.symbol)
	}
}

func (c *Connector) failHistoricalRequest(reqID int, err error) {
	c.completeHistoricalRequest(reqID, historicalResult{err: err})
}

// errHistorySessionEnded fails a history read whose broker session ended
// before the answer (see endSessionHistory).
var errHistorySessionEnded = fmt.Errorf("%w: the broker session ended before the history answer", ErrIBKRUnavailable)

// endSessionHistory fails every history read still waiting on conn, whose
// session has ended. TWS answers a request only on the session that carried
// it, so each read would otherwise wait out its own budget for an answer that
// cannot come: two minutes for a breadth read, which held the breadth refresh
// open until 23:47:00 after TWS's 23:45 restart (on four nights). The failure is neither an answer nor a timeout to the answer-path
// accounting. A read bound to another Connection is left alone.
func (c *Connector) endSessionHistory(conn *Connection) {
	c.mu.RLock()
	owned := c.conn == conn
	c.mu.RUnlock()
	if !owned {
		return
	}
	c.historicalMu.Lock()
	ended := make([]int, 0, len(c.historicalReqs))
	for reqID, req := range c.historicalReqs {
		if req.connection == nil || req.connection == conn {
			ended = append(ended, reqID)
		}
	}
	c.historicalMu.Unlock()
	for _, reqID := range ended {
		c.failHistoricalRequest(reqID, errHistorySessionEnded)
	}
}

func (c *Connector) nextHistoricalBackoff(symbol string) time.Duration {
	const base = 30 * time.Second
	const maxDelay = 5 * time.Minute

	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()

	count := min(c.historicalBackoff[symbol]+1, 10)
	c.historicalBackoff[symbol] = count

	delay := min(base*time.Duration(1<<(count-1)), maxDelay)
	return delay
}

func (c *Connector) resetHistoricalBackoff(symbol string) {
	c.historicalMu.Lock()
	delete(c.historicalBackoff, symbol)
	c.historicalMu.Unlock()
}

func formatHistoricalDuration(lookbackDays int) string {
	if lookbackDays <= 0 {
		return "1 D"
	}
	if lookbackDays <= 365 {
		return fmt.Sprintf("%d D", lookbackDays)
	}
	years := (lookbackDays + 364) / 365
	if years == 1 {
		return "1 Y"
	}
	return fmt.Sprintf("%d Y", years)
}

// FetchHistoricalDailyBars requests daily bars; cancellation best-effort cancels the wire request.
func (c *Connector) FetchHistoricalDailyBars(ctx context.Context, symbol string, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	return c.fetchHistoricalDailyBars(ctx, symbol, lookbackDays, timeout, "")
}

// FetchHistoricalDailyBarsWhatToShow requests daily bars using the normalized
// whatToShow value supplied by the caller, without feed fallback.
func (c *Connector) FetchHistoricalDailyBarsWhatToShow(ctx context.Context, symbol string, lookbackDays int, whatToShow string, timeout time.Duration) ([]HistoricalBar, error) {
	cleanWhat, err := normalizeHistoricalWhatToShow(whatToShow)
	if err != nil {
		return nil, err
	}
	return c.fetchHistoricalDailyBars(ctx, symbol, lookbackDays, timeout, cleanWhat)
}

func (c *Connector) fetchHistoricalDailyBars(ctx context.Context, symbol string, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.IsReady() {
		return nil, fmt.Errorf("IBKR connection not ready")
	}

	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return nil, ErrSymbolInactive
	}

	if lookbackDays <= 0 {
		lookbackDays = 400
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}

	secType, exchange, currency, primary := classifySymbol(symbol)
	// Dual-class shares use IBKR's space form to avoid code-200 rejection.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	baseContract := Contract{
		Symbol:      wireSymbol,
		SecType:     secType,
		Exchange:    exchange,
		PrimaryExch: primary,
		Currency:    currency,
	}

	return c.fetchHistoricalDailyBarsWithBase(ctx, symbol, baseContract, primary, lookbackDays, timeout, true, forceWhatToShow)
}

// FetchHistoricalDailyBarsWithContract requests daily bars using the supplied route.
func (c *Connector) FetchHistoricalDailyBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	return c.fetchHistoricalDailyBarsWithContract(ctx, contract, lookbackDays, timeout, "")
}

// FetchHistoricalDailyTradeBarsWithContract requests only TRADES daily bars
// using the supplied exact route. Unlike the general history helper, it never
// falls back to midpoint or adjusted-last data.
func (c *Connector) FetchHistoricalDailyTradeBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	if contract.ConID == 0 {
		return nil, fmt.Errorf("exact contract ID is required for TRADES history")
	}
	return c.fetchHistoricalDailyBarsWithContract(ctx, contract, lookbackDays, timeout, "TRADES")
}

// FetchHistoricalDailyFeeRates requests daily stock-borrow fee-rate bars for
// an exact broker contract. It pins FEE_RATE and requires a positive ConID; a
// missing route may be completed only by exact-ConID contract details. Identical
// concurrent requests share one result through IBKR's cooldown window.
func (c *Connector) FetchHistoricalDailyFeeRates(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	contract = normalizeExactHistoricalContract(contract)
	if contract.ConID <= 0 {
		return nil, &HistoricalDataValidationError{Reason: "missing_contract_id"}
	}
	if contract.Symbol == "" {
		return nil, &HistoricalDataValidationError{Reason: "missing_symbol"}
	}
	if contract.SecType != "STK" {
		return nil, &HistoricalDataValidationError{Reason: "unsupported_security_type"}
	}
	if contract.Currency == "" {
		return nil, &HistoricalDataValidationError{Reason: "incomplete_exact_route"}
	}
	if !HistoricalFeeRateUSRouteSupported(contract, contract.Exchange != "") {
		return nil, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	if lookbackDays <= 0 {
		lookbackDays = 7
	}
	if timeout <= 0 {
		timeout = historicalFeeRateBackendTimeout
	}
	binding, ok := c.CaptureHistoricalSession()
	if !ok {
		return nil, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}

	key := "fee-rate\x00" + historicalDailyFeeRateKey(contract, lookbackDays)
	flight, leader := c.acquireHistoricalExactFlight(key, binding)
	if leader {
		go c.runHistoricalDailyFeeRateFlight(flight, binding, contract, lookbackDays)
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-flight.done:
		return slices.Clone(flight.bars), cloneSanitizedHistoricalError(flight.err)
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
}

// ResolveExactHistoricalStockRoute completes a missing executable exchange
// only through an exact positive-ConID contract-details request. It rejects
// wrong, missing, or ambiguous details and never substitutes symbol identity.
func (c *Connector) ResolveExactHistoricalStockRoute(ctx context.Context, contract Contract, timeout time.Duration) (Contract, error) {
	return c.resolveExactHistoricalStockRoute(ctx, contract, timeout)
}

func normalizeExactHistoricalContract(contract Contract) Contract {
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	contract.Exchange = strings.ToUpper(strings.TrimSpace(contract.Exchange))
	contract.PrimaryExch = strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	contract.LocalSymbol = strings.TrimSpace(contract.LocalSymbol)
	contract.TradingClass = strings.TrimSpace(contract.TradingClass)
	contract.SecIDType = strings.TrimSpace(contract.SecIDType)
	contract.SecID = strings.TrimSpace(contract.SecID)
	return contract
}

var historicalFeeRateUSExchanges = map[string]struct{}{
	"AMEX": {}, "ARCA": {}, "NASDAQ": {}, "NYSE": {}, "SMART": {},
}

// HistoricalFeeRateUSRouteSupported restricts FEE_RATE to the embedded U.S.
// cash-equity calendar and a closed set of exact IBKR stock routes.
func HistoricalFeeRateUSRouteSupported(contract Contract, requireExchange bool) bool {
	contract = normalizeExactHistoricalContract(contract)
	if contract.SecType != "STK" || contract.Currency != "USD" {
		return false
	}
	if contract.PrimaryExch != "" {
		if _, ok := historicalFeeRateUSExchanges[contract.PrimaryExch]; !ok {
			return false
		}
	}
	if contract.Exchange == "" {
		return !requireExchange && contract.PrimaryExch != ""
	}
	_, ok := historicalFeeRateUSExchanges[contract.Exchange]
	return ok
}

func historicalDailyFeeRateKey(contract Contract, lookbackDays int) string {
	return strings.Join([]string{
		strconv.Itoa(contract.ConID),
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strconv.FormatFloat(contract.Strike, 'g', -1, 64),
		contract.Right,
		strconv.Itoa(contract.Multiplier),
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		contract.SecIDType,
		contract.SecID,
		formatHistoricalDuration(lookbackDays),
		"1 day",
		"FEE_RATE",
		"useRTH=1",
		"formatDate=2",
	}, "\x00")
}

func (c *Connector) historicalClock() time.Time {
	if c.historicalNow != nil {
		return c.historicalNow()
	}
	return time.Now()
}

func (c *Connector) acquireHistoricalExactFlight(key string, binding HistoricalSessionBinding) (*historicalExactFlight, bool) {
	now := c.historicalClock()
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	for candidateKey, candidate := range c.historicalExactFlights {
		if !candidate.expiresAt.IsZero() && !now.Before(candidate.expiresAt) {
			delete(c.historicalExactFlights, candidateKey)
		}
	}
	if flight := c.historicalExactFlights[key]; flight != nil {
		if flight.connection == binding.connection && flight.epoch == binding.epoch {
			return flight, false
		}
		delete(c.historicalExactFlights, key)
	}
	flight := &historicalExactFlight{done: make(chan struct{}), connection: binding.connection, epoch: binding.epoch}
	c.historicalExactFlights[key] = flight
	return flight, true
}

func (c *Connector) runHistoricalDailyFeeRateFlight(flight *historicalExactFlight, binding HistoricalSessionBinding, contract Contract, lookbackDays int) {
	flightCtx, cancel := context.WithTimeout(context.Background(), historicalFeeRateBackendTimeout)
	defer cancel()
	var err error
	if contract.Exchange == "" {
		contract, err = c.resolveExactHistoricalStockRoute(flightCtx, contract, historicalExactRouteBackendTimeout)
	}
	var bars []HistoricalBar
	if err == nil && c.HistoricalSessionCurrent(binding) {
		bars, err = c.fetchHistoricalWithContractOptions(
			flightCtx,
			contract.Symbol,
			contract,
			lookbackDays,
			historicalFeeRateBackendTimeout,
			"FEE_RATE",
			historicalRequestOptions{
				strictDaily: true, waitForEnd: true, requestOwnsNoticeCollision: true, formatDate: 2,
				session: binding, requireEpoch: true,
			},
		)
	} else if err == nil {
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err == nil && len(bars) == 0 {
		err = &HistoricalRequestError{Category: HistoricalFailureNoData}
	}
	if err == nil && !c.HistoricalSessionCurrent(binding) {
		bars = nil
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err != nil {
		bars = nil
		err = sanitizeExactHistoricalError(err)
	}

	c.historicalMu.Lock()
	flight.bars = slices.Clone(bars)
	flight.err = err
	flight.completedAt = c.historicalClock()
	flight.expiresAt = flight.completedAt.Add(historicalIdenticalRequestCooldown)
	close(flight.done)
	c.historicalMu.Unlock()
}

func (c *Connector) resolveExactHistoricalStockRoute(ctx context.Context, contract Contract, timeout time.Duration) (Contract, error) {
	contract = normalizeExactHistoricalContract(contract)
	if contract.ConID <= 0 || contract.Symbol == "" || contract.SecType != "STK" || contract.Currency == "" {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
	}
	if !HistoricalFeeRateUSRouteSupported(contract, contract.Exchange != "") {
		return Contract{}, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	if contract.Exchange != "" {
		return contract, nil
	}
	if timeout <= 0 {
		timeout = historicalExactRouteBackendTimeout
	}
	binding, ok := c.CaptureHistoricalSession()
	if !ok {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	key := "fee-route\x00" + historicalDailyFeeRateKey(contract, 0)
	flight, leader := c.acquireHistoricalExactFlight(key, binding)
	if leader {
		go c.runExactHistoricalStockRouteFlight(flight, binding, contract)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-flight.done:
		return flight.route, cloneSanitizedHistoricalError(flight.err)
	case <-waitCtx.Done():
		return Contract{}, waitCtx.Err()
	}
}

func (c *Connector) runExactHistoricalStockRouteFlight(flight *historicalExactFlight, binding HistoricalSessionBinding, contract Contract) {
	ctx, cancel := context.WithTimeout(context.Background(), historicalExactRouteBackendTimeout)
	defer cancel()
	route, err := c.resolveExactHistoricalStockRouteWire(ctx, binding, contract)
	if err == nil && !c.HistoricalSessionCurrent(binding) {
		route = Contract{}
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err != nil {
		route = Contract{}
		err = sanitizeExactHistoricalError(err)
	}
	now := c.historicalClock()
	expiresAt := now.Add(historicalIdenticalRequestCooldown)
	if err == nil {
		expiresAt = now.Add(historicalExactRouteSuccessTTL)
	}
	c.historicalMu.Lock()
	flight.route = route
	flight.err = err
	flight.completedAt = now
	flight.expiresAt = expiresAt
	close(flight.done)
	c.historicalMu.Unlock()
}

func (c *Connector) resolveExactHistoricalStockRouteWire(ctx context.Context, binding HistoricalSessionBinding, contract Contract) (Contract, error) {
	if !c.HistoricalSessionCurrent(binding) {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	conn := binding.connection

	reqID, err := conn.reserveRequestID(nil)
	if err != nil {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	detailsCh := make(chan ContractDetailsLite, 8)
	doneCh := make(chan struct{}, 1)
	failureCh := make(chan error, 1)
	overflowCh := make(chan struct{}, 1)
	serverVersion := conn.serverVersion
	dataHandlerID := conn.RegisterHandler(msgContractData, func(fields []string) {
		if conn.BrokerSessionEpoch() != binding.epoch {
			return
		}
		if detail, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *detail:
			default:
				select {
				case overflowCh <- struct{}{}:
				default:
				}
			}
		}
	})
	endHandlerID := conn.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if conn.BrokerSessionEpoch() != binding.epoch {
			return
		}
		if len(fields) < 3 {
			return
		}
		id, _ := strconv.Atoi(fields[2])
		if id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})
	c.historicalMu.Lock()
	c.historicalRouteReqs[reqID] = failureCh
	c.historicalMu.Unlock()
	defer func() {
		conn.UnregisterHandler(msgContractData, dataHandlerID)
		conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		c.historicalMu.Lock()
		delete(c.historicalRouteReqs, reqID)
		c.historicalMu.Unlock()
	}()

	if !c.HistoricalSessionCurrent(binding) {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err := conn.sendExactHistoricalStockRouteRequest(ctx, contract, reqID, binding.epoch); err != nil {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	details := make([]ContractDetailsLite, 0, 1)
	for {
		select {
		case detail := <-detailsCh:
			details = append(details, detail)
		case <-overflowCh:
			return Contract{}, &HistoricalDataValidationError{Reason: "contract_details_overflow"}
		case <-doneCh:
			for {
				select {
				case detail := <-detailsCh:
					details = append(details, detail)
				case <-overflowCh:
					return Contract{}, &HistoricalDataValidationError{Reason: "contract_details_overflow"}
				default:
					return exactHistoricalStockRoute(contract, details)
				}
			}
		case routeErr := <-failureCh:
			return Contract{}, routeErr
		case <-ctx.Done():
			return Contract{}, ctx.Err()
		}
	}
}

func exactHistoricalStockRoute(contract Contract, details []ContractDetailsLite) (Contract, error) {
	var selected ContractDetailsLite
	for _, detail := range details {
		detail.Symbol = strings.ToUpper(strings.TrimSpace(detail.Symbol))
		detail.SecType = strings.ToUpper(strings.TrimSpace(detail.SecType))
		detail.Exchange = strings.ToUpper(strings.TrimSpace(detail.Exchange))
		detail.PrimaryExch = strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
		detail.Currency = strings.ToUpper(strings.TrimSpace(detail.Currency))
		detail.LocalSymbol = strings.TrimSpace(detail.LocalSymbol)
		detail.TradingClass = strings.TrimSpace(detail.TradingClass)
		if detail.ConID != contract.ConID || detail.Symbol != contract.Symbol || detail.SecType != contract.SecType ||
			detail.Currency != contract.Currency || detail.Exchange == "" ||
			(contract.PrimaryExch != "" && detail.PrimaryExch != "" && detail.PrimaryExch != contract.PrimaryExch) ||
			(contract.LocalSymbol != "" && detail.LocalSymbol != "" && detail.LocalSymbol != contract.LocalSymbol) ||
			(contract.TradingClass != "" && detail.TradingClass != "" && detail.TradingClass != contract.TradingClass) {
			return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
		}
		if selected.ConID != 0 && (detail.Exchange != selected.Exchange || detail.PrimaryExch != selected.PrimaryExch ||
			detail.LocalSymbol != selected.LocalSymbol || detail.TradingClass != selected.TradingClass) {
			return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
		}
		selected = detail
	}
	if selected.ConID == 0 {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
	}
	resolved := contract
	resolved.Exchange = selected.Exchange
	if selected.PrimaryExch != "" {
		resolved.PrimaryExch = selected.PrimaryExch
	}
	if resolved.LocalSymbol == "" {
		resolved.LocalSymbol = selected.LocalSymbol
	}
	if resolved.TradingClass == "" {
		resolved.TradingClass = selected.TradingClass
	}
	if !HistoricalFeeRateUSRouteSupported(resolved, true) {
		return Contract{}, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	return resolved, nil
}

func sanitizeExactHistoricalError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*HistoricalDataValidationError](err); ok {
		return &HistoricalRequestError{Category: HistoricalFailureInvalidPayload}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if requestErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		category := classifyHistoricalRequestFailure(requestErr)
		return &HistoricalRequestError{
			Code:       requestErr.Code,
			RetryAfter: requestErr.RetryAfter,
			Category:   category,
		}
	}
	return &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
}

// HistoricalNotEntitled reports a historical-data refusal for want of a
// market data permission or subscription. It stands until the account's
// entitlements change, so retrying it only repeats the refusal.
func HistoricalNotEntitled(err error) bool {
	requestErr, ok := errors.AsType[*HistoricalRequestError](err)
	return ok && classifyHistoricalRequestFailure(requestErr) == HistoricalFailureNotEntitled
}

func classifyHistoricalRequestFailure(err *HistoricalRequestError) string {
	if err == nil {
		return HistoricalFailureProtocolRejected
	}
	switch err.Category {
	case HistoricalFailureNotEntitled,
		HistoricalFailureNoData,
		HistoricalFailurePacing,
		HistoricalFailureGatewayUnavailable,
		HistoricalFailureContractUnavailable,
		HistoricalFailureProtocolRejected,
		HistoricalFailureInvalidPayload:
		return err.Category
	}

	upperMessage := strings.ToUpper(err.Message)
	switch err.Code {
	case 354, 10089, 10090, 10091, 10186, 10187:
		return HistoricalFailureNotEntitled
	case 502, 504, 1100, 1300:
		return HistoricalFailureGatewayUnavailable
	case 200:
		return HistoricalFailureContractUnavailable
	case 321, 366:
		return HistoricalFailureProtocolRejected
	}
	if err.Code == 162 {
		switch {
		case strings.Contains(upperMessage, "NO MARKET DATA PERMISSION"),
			strings.Contains(upperMessage, "NOT SUBSCRIBED"),
			strings.Contains(upperMessage, "MARKET DATA SUBSCRIPTION"),
			strings.Contains(upperMessage, "PERMISSION TO USE"):
			return HistoricalFailureNotEntitled
		case strings.Contains(upperMessage, "NO DATA"):
			return HistoricalFailureNoData
		case strings.Contains(upperMessage, "PACING"):
			return HistoricalFailurePacing
		case historicalUnknownContract(err):
			return HistoricalFailureContractUnavailable
		}
	}
	return HistoricalFailureProtocolRejected
}

func cloneSanitizedHistoricalError(err error) error {
	if err == nil {
		return nil
	}
	if requestErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		return &HistoricalRequestError{
			Code:       requestErr.Code,
			RetryAfter: requestErr.RetryAfter,
			Category:   requestErr.Category,
		}
	}
	if validation, ok := errors.AsType[*HistoricalDataValidationError](err); ok {
		return &HistoricalDataValidationError{Reason: validation.Reason}
	}
	return err
}

func (c *Connector) fetchHistoricalDailyBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.IsReady() {
		return nil, fmt.Errorf("IBKR connection not ready")
	}
	contract = normalizeMarketDataContract(contract)
	if contract.Symbol == "" {
		return nil, fmt.Errorf("contract symbol is required")
	}
	symbol := strings.ToUpper(contract.Symbol)
	if _, inactive := c.inactiveReason(MarketDataKeyForContract(contract)); inactive {
		return nil, ErrSymbolInactive
	}
	if lookbackDays <= 0 {
		lookbackDays = 400
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	fallbackPrimary := contract.PrimaryExch
	if detail := c.cachedContractDetail(symbol); detail != nil && detail.ConID != 0 && cachedDetailCanRoute(*detail, contract) {
		candidate := contract
		if c.applyContractDetail(*detail, &candidate) {
			normalizeEquityRouting(&candidate, fallbackPrimary, detail.ValidExchanges)
			if explicitContractRouteMatches(contract, candidate) {
				contract = candidate
			}
		}
	}
	if contract.ConID == 0 {
		// A routed resolution draws its own code 200 per read; the miss
		// backoff that gates the symbol and subscription paths applies here
		// too, keyed by the route.
		routeKey := MarketDataKeyForContract(contract)
		if missErr := c.contractResolutionMissFor(routeKey); missErr != nil {
			c.logDebug("Routed contract details for %s suppressed (%v)", symbol, missErr)
			return nil, missErr
		}
		resolveTimeout := min(timeout, 12*time.Second)
		details, err := c.fetchContractDetailsForContract(contract, resolveTimeout)
		if errors.Is(err, ErrContractNoDefinition) {
			c.recordContractResolutionMiss(routeKey)
			return nil, fmt.Errorf("contract details unresolved for %s: %w", symbol, err)
		}
		if len(details) > 0 {
			for _, detail := range details {
				candidate := contract
				if !c.applyContractDetail(detail, &candidate) {
					continue
				}
				normalizeEquityRouting(&candidate, fallbackPrimary, detail.ValidExchanges)
				if explicitContractRouteMatches(contract, candidate) {
					contract = candidate
					break
				}
			}
			if contract.ConID == 0 {
				c.logWarn("Routed contract details for %s returned no route match (exchange=%s primary=%s currency=%s)",
					symbol, contract.Exchange, contract.PrimaryExch, contract.Currency)
			}
		} else if err != nil {
			c.logDebug("Routed contract details for %s unavailable (%v)", symbol, err)
		}
	}
	return c.fetchHistoricalDailyBarsWithBase(ctx, symbol, contract, fallbackPrimary, lookbackDays, timeout, false, forceWhatToShow)
}

func (c *Connector) fetchHistoricalDailyBarsWithBase(ctx context.Context, symbol string, baseContract Contract, primary string, lookbackDays int, timeout time.Duration, requireConID bool, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var err error
	timeout, err = historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	requestedContract := baseContract
	// The identity this read inherits from the contract cache; a code 200
	// against it can mean IBKR retired that conID (see refreshRetiredContract).
	cachedConID := 0
	if cached := c.cachedContractDetail(symbol); cached != nil {
		cachedConID = cached.ConID
	}
	graceWindow := contractDetailsLateGrace
	if timeout > 0 {
		if half := timeout / 2; half > 0 && half < graceWindow {
			graceWindow = half
		}
	}

	// ensureContractDetails budget: 30 s. A historical-data fan-out
	// (breadth-spx, 500+ names) puts dozens of reqContractData on the
	// wire alongside reqHistoricalData; even with the rate limiter's
	// per-request dispatcher (no HoL blocking) IBKR can take several
	// seconds to respond per contract under load. The previous 5 s
	// budget tripped on liquid large-cap names whenever the
	// gateway was busy and the awaitContractDetail grace window
	// couldn't recover the late frames in time, surfacing as
	// "contract details unresolved" with primary='' in the daemon log.
	// Up to 30 s aligns with the daemon's contract prewarm
	// (internal/daemon/server.go), but shorter caller budgets stay shorter
	// for prompt-facing screens.
	var resolveErr error
	if baseContract.ConID == 0 && requireConID {
		var fetchErr error
		resolveTimeout := 30 * time.Second
		if timeout > 0 {
			resolveTimeout = min(resolveTimeout, timeout)
		}
		if detail, err := c.ensureContractDetails(ctx, symbol, resolveTimeout); err == nil && detail != nil {
			candidate := baseContract
			if c.applyContractDetail(*detail, &candidate) {
				normalizeEquityRouting(&candidate, primary, detail.ValidExchanges)
				if requireConID || explicitContractRouteMatches(requestedContract, candidate) {
					baseContract = candidate
				}
			}
		} else {
			fetchErr, resolveErr = err, err
			late := c.awaitContractDetail(ctx, symbol, graceWindow)
			candidate := baseContract
			if late != nil && c.applyContractDetail(*late, &candidate) {
				normalizeEquityRouting(&candidate, primary, late.ValidExchanges)
				if requireConID || explicitContractRouteMatches(requestedContract, candidate) {
					baseContract = candidate
				}
				c.logInfo("Contract details for %s arrived during grace window (conID=%d)", symbol, late.ConID)
			} else if fetchErr != nil {
				c.logDebug("Contract details for %s unavailable (%v); using static classification hints only", symbol, fetchErr)
			}
		}
	}

	// The only WARN in this chain. A quote-history fallback runs the routed
	// contract and then the bare symbol, and each leg used to warn on both its
	// resolve step and its request step — one unresolvable name produced four
	// identical-in-substance WARN lines per attempt. The intermediate steps are
	// debug; this abort is the caller-visible outcome, and every other leg
	// returns its error for the caller to report.
	if requireConID && baseContract.ConID == 0 {
		if errors.Is(resolveErr, ErrContractNoDefinition) {
			// The broker has answered. The definition-miss backoff owns the
			// retry cadence and already logged the symbol once; a WARN per
			// suppressed read would only repeat it.
			c.logDebug("Historical data request skipped for %s: %v", symbol, resolveErr)
			return nil, fmt.Errorf("contract details unresolved for %s: %w", symbol, resolveErr)
		}
		message := fmt.Sprintf("Historical data request aborted for %s: contract ID unresolved (exchange=%s primary=%s)", symbol, baseContract.Exchange, baseContract.PrimaryExch)
		if summary, emit := c.coalesceContractWarning("historical_unresolved\x00"+symbol+"\x00"+baseContract.Exchange+"\x00"+baseContract.PrimaryExch, contractWarningWindow, message); emit {
			c.logWarn("%s", summary)
		}
		return nil, fmt.Errorf("contract details unresolved for %s (exchange=%s primary=%s)", symbol, baseContract.Exchange, baseContract.PrimaryExch)
	}

	bars, err := c.fetchHistoricalDailyAttempts(ctx, symbol, baseContract, primary, lookbackDays, timeout, forceWhatToShow)
	if err == nil || cachedConID == 0 || baseContract.ConID != cachedConID || !errors.Is(err, ErrContractNoDefinition) {
		return bars, err
	}
	refreshed, ok := c.refreshRetiredContract(ctx, symbol, cachedConID, requestedContract, primary, requireConID, min(30*time.Second, timeout))
	if !ok {
		return bars, err
	}
	retryTimeout, timeoutErr := historicalTimeoutWithinContext(ctx, timeout)
	if timeoutErr != nil {
		return bars, err
	}
	return c.fetchHistoricalDailyAttempts(ctx, symbol, refreshed, primary, lookbackDays, retryTimeout, forceWhatToShow)
}

// refreshRetiredContract replaces a cached identity that drew a code 200.
// IBKR re-lists a security under a new conID after some corporate actions;
// the cache would otherwise keep the retired conID and draw the same
// rejection on every read, for good (OKE, conID 10794 to 921971937 in 2026).
// It reports false when the fresh lookup fails or names the rejected conID
// again, so the broker's verdict stands.
func (c *Connector) refreshRetiredContract(ctx context.Context, symbol string, rejectedConID int, requested Contract, primary string, requireConID bool, timeout time.Duration) (Contract, bool) {
	c.contractMu.Lock()
	if cached, ok := c.contractCache[symbol]; ok && cached.ConID == rejectedConID {
		delete(c.contractCache, symbol)
	}
	c.contractMu.Unlock()
	detail, err := c.ensureContractDetails(ctx, symbol, timeout)
	if err != nil || detail == nil || detail.ConID == rejectedConID {
		return Contract{}, false
	}
	candidate := requested
	if !c.applyContractDetail(*detail, &candidate) {
		return Contract{}, false
	}
	normalizeEquityRouting(&candidate, primary, detail.ValidExchanges)
	if !requireConID && !explicitContractRouteMatches(requested, candidate) {
		return Contract{}, false
	}
	// Remember the retired identity so a seed from daemon.db or the other
	// lane cannot bring it back; without this the store kept the old conID
	// and every reconnect drew the same rejection and this warning again.
	c.contractMu.Lock()
	c.recordRetiredContractLocked(strings.ToUpper(strings.TrimSpace(symbol)), rejectedConID)
	c.contractMu.Unlock()
	c.logWarn("Contract identity for %s changed (conID %d -> %d); replaced the cached contract", symbol, rejectedConID, detail.ConID)
	return candidate, true
}

// fetchHistoricalDailyAttempts reads daily bars for a resolved contract,
// walking the whatToShow sequence and the primary-exchange route.
func (c *Connector) fetchHistoricalDailyAttempts(ctx context.Context, symbol string, baseContract Contract, primary string, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	type attempt struct {
		contract   Contract
		whatToShow string
		label      string
	}

	var seq []string
	if strings.TrimSpace(forceWhatToShow) != "" {
		cleanWhat, err := normalizeHistoricalWhatToShow(forceWhatToShow)
		if err != nil {
			return nil, err
		}
		seq = []string{cleanWhat}
	} else {
		baseWhat := defaultHistoricalWhat(baseContract.SecType)
		altWhat := alternateHistoricalWhat(baseWhat)
		seq = historicalWhatSequence(baseContract.SecType, baseWhat, altWhat)
	}
	attempts := make([]attempt, 0, len(seq)*2)
	seen := make(map[string]struct{})
	appendAttempt := func(contract Contract, what string) {
		if what == "" {
			return
		}
		key := strings.ToUpper(contract.Exchange) + "|" + strings.ToUpper(what)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		attempts = append(attempts, attempt{
			contract:   contract,
			whatToShow: what,
			label:      fmt.Sprintf("%s/%s", contract.Exchange, what),
		})
	}

	for _, what := range seq {
		appendAttempt(baseContract, what)
	}

	if primary != "" && strings.EqualFold(baseContract.Exchange, "SMART") {
		altContract := baseContract
		altContract.Exchange = primary
		altContract.PrimaryExch = ""
		for _, what := range seq {
			appendAttempt(altContract, what)
		}
	}

	var lastBars []HistoricalBar
	var lastErr error
	for idx, att := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bars, err := c.fetchHistoricalWithContract(ctx, symbol, att.contract, lookbackDays, timeout, att.whatToShow)
		if err != nil {
			if shouldRetryHistorical(err) && idx < len(attempts)-1 {
				c.logWarn("Historical data attempt %s for %s failed (%v); retrying with alternate route", att.label, symbol, err)
				lastErr = err
				continue
			}
			return nil, err
		}
		if len(bars) > 0 {
			if idx > 0 {
				c.logInfo("Historical data for %s recovered via %s", symbol, att.label)
			}
			return bars, nil
		}
		c.logWarn("Historical data for %s returned no rows via %s", symbol, att.label)
		lastBars = bars
	}

	if len(lastBars) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("historical data unavailable for %s", symbol)
	}
	return lastBars, nil
}

func alternateHistoricalWhat(current string) string {
	if strings.EqualFold(current, "TRADES") {
		return "MIDPOINT"
	}
	if strings.EqualFold(current, "MIDPOINT") {
		return "TRADES"
	}
	return current
}

func historicalWhatSequence(secType, baseWhat, altWhat string) []string {
	seq := make([]string, 0, 5)
	appendWhat := func(value string) {
		if value == "" {
			return
		}
		for _, existing := range seq {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		seq = append(seq, value)
	}

	appendWhat(baseWhat)
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK":
		appendWhat("ADJUSTED_LAST")
	case "CASH":
		// FX has no trade tape — don't bother probing TRADES;
		// IBKR rejects with code 162 and the retry would just
		// burn the deadline.
		return seq
	}
	if !strings.EqualFold(baseWhat, altWhat) {
		appendWhat(altWhat)
	}
	return seq
}

func normalizeHistoricalWhatToShow(value string) (string, error) {
	clean := strings.ToUpper(strings.TrimSpace(value))
	switch clean {
	case "TRADES", "MIDPOINT", "ADJUSTED_LAST":
		return clean, nil
	default:
		return "", fmt.Errorf("unsupported historical whatToShow %q", value)
	}
}

func shouldRetryHistorical(err error) bool {
	if hErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		switch hErr.Code {
		case 162:
			switch classifyHistoricalRequestFailure(hErr) {
			case HistoricalFailurePacing, HistoricalFailureNotEntitled, HistoricalFailureContractUnavailable:
				return false
			}
			// Another route cannot find a contract the broker does not know.
			return !historicalUnknownContract(hErr)
		}
	}
	return false
}

func (c *Connector) fetchHistoricalWithContract(ctx context.Context, symbol string, contract Contract, lookbackDays int, timeout time.Duration, whatToShow string) ([]HistoricalBar, error) {
	return c.fetchHistoricalWithContractOptions(ctx, symbol, contract, lookbackDays, timeout, whatToShow, historicalRequestOptions{})
}

func (c *Connector) fetchHistoricalWithContractOptions(ctx context.Context, symbol string, contract Contract, lookbackDays int, timeout time.Duration, whatToShow string, options historicalRequestOptions) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	if contract.ConID == 0 {
		c.logDebug("Skipping historical data request for %s: unresolved contract ID (exchange=%s primary=%s)", symbol, contract.Exchange, contract.PrimaryExch)
		return nil, fmt.Errorf("contract ID unresolved for %s", symbol)
	}
	if !options.requireEpoch {
		contract = c.routeListingForRead(contract)
	}
	stallSession := options.session
	if !options.requireEpoch {
		c.mu.RLock()
		conn := c.conn
		c.mu.RUnlock()
		if conn == nil {
			return nil, ErrIBKRUnavailable
		}
		stallSession = HistoricalSessionBinding{connector: c, connection: conn, epoch: conn.BrokerSessionEpoch()}
	}
	if err := c.admitHistoricalRequest(stallSession, time.Now()); err != nil {
		return nil, err
	}
	var req *historicalRequest
	var registeredReqID int
	duration := formatHistoricalDuration(lookbackDays)
	formatDate := options.formatDate
	if formatDate == 0 {
		formatDate = 1
	}
	register := func(id int) {
		registeredReqID = id
		req = c.createHistoricalRequestWithOptions(id, symbol, options)
	}
	var reqID int
	if options.requireEpoch {
		if whatToShow != "FEE_RATE" || formatDate != 2 || !c.HistoricalSessionCurrent(options.session) {
			return nil, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
		}
		reqID, err = options.session.connection.requestHistoricalDailyFeeRateForEpoch(ctx, contract, lookbackDays, options.session.epoch, register)
	} else {
		// Connection's shared monotonic broker namespace is the sole allocator
		// for both requests and orders. The request-local ownership flag below
		// affects only delayed-notice routing; it must not create a second
		// allocator.
		barSize := "1 day"
		if options.chartBarSize != "" {
			barSize = options.chartBarSize
		}
		reqID, err = stallSession.connection.requestHistoricalDataWithIDGuard(ctx, contract, options.endDateTime, duration, barSize, whatToShow, !options.chartOutsideRTH, false, formatDate, false, nil, register)
	}
	if err != nil {
		if registeredReqID != 0 {
			c.failHistoricalRequest(registeredReqID, err)
		}
		return nil, err
	}
	if req == nil {
		req = c.createHistoricalRequestWithOptions(reqID, symbol, options)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-req.result:
		if historicalAnswered(res.err) {
			c.noteHistoricalAnswer(stallSession, time.Now())
		}
		if res.err != nil {
			return nil, res.err
		}
		return res.bars, nil
	case <-ctx.Done():
		c.cancelHistoricalDataBestEffortWithOptions(reqID, options)
		c.failHistoricalRequest(reqID, ctx.Err())
		return nil, ctx.Err()
	case <-timer.C:
		c.cancelHistoricalDataBestEffortWithOptions(reqID, options)
		c.noteHistoricalTimeout(stallSession, timeout, time.Now())
		timeoutErr := fmt.Errorf("historical data timeout for %s after %s: %w", symbol, timeout, context.DeadlineExceeded)
		c.failHistoricalRequest(reqID, timeoutErr)
		return nil, timeoutErr
	}
}

func (c *Connector) cancelHistoricalDataBestEffortWithOptions(reqID int, options historicalRequestOptions) {
	if reqID == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var err error
		if options.requireEpoch {
			err = options.session.connection.cancelHistoricalDataForEpoch(ctx, reqID, options.session.epoch)
		} else {
			err = c.conn.CancelHistoricalData(ctx, reqID)
		}
		if err != nil {
			c.logDebug("Historical cancel reqID=%d skipped/failed: %v", reqID, err)
		}
	}()
}
