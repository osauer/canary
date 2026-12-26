// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr/internal/logging"
)

// RequestContractDetails sends a request to retrieve contract details for a contract.
// Returns the reqID used for the request.
func (c *Connection) RequestContractDetails(contract Contract) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}
	if err := c.sendContractDetailsRequest(contract, reqID); err != nil {
		return 0, err
	}
	return reqID, nil
}

func (c *Connection) sendContractDetailsRequest(contract Contract, reqID int) error {
	return c.sendMessage(c.contractDetailsRequestMessage(context.Background(), contract, reqID))
}

// sendContractDetailsRequestContext is sendContractDetailsRequest with
// caller-owned cancellation and pacing priority while queued in the rate
// limiter. The chain prewarm and per-leg option resolution use it so a
// background-tagged fan-out rides the limiter's background lane instead of
// pre-booking the message bucket ahead of interactive reads.
func (c *Connection) sendContractDetailsRequestContext(ctx context.Context, contract Contract, reqID int) error {
	return c.sendMessageWithTypeContext(ctx, c.contractDetailsRequestMessage(ctx, contract, reqID), RequestTypeGeneral)
}

func (c *Connection) sendContractDetailsRequestForEpoch(ctx context.Context, contract Contract, reqID int, epoch uint64) error {
	return c.sendMessageWithTypeContextForEpoch(ctx, c.contractDetailsRequestMessage(ctx, contract, reqID), RequestTypeGeneral, epoch, true)
}

func (c *Connection) contractDetailsRequestMessage(ctx context.Context, contract Contract, reqID int) []byte {
	c.registerReqAlias(ctx, reqID, contract)

	// Handle strike field: IB API expects empty string (not "0") for non-option contracts
	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}
	multiplierField := ""
	if strings.EqualFold(contract.SecType, "OPT") && contract.Multiplier != 0 {
		multiplierField = strconv.Itoa(contract.Multiplier)
	}

	// Equity primary exchange must be empty during stock discovery (conID=0).
	// For OPT discovery, the underlying primary hint is source selection:
	// SPY/ETF options need SMART+ARCA to match TWS' SPY ARCA chain source.
	primaryField := ""
	if contract.PrimaryExch != "" && (contract.ConID != 0 || strings.EqualFold(contract.SecType, "OPT")) {
		primaryField = contract.PrimaryExch
	}

	// LocalSymbol and TradingClass can be empty during discovery.
	// The official IB API sends these fields but leaves them blank for initial requests.
	localSymbol := contract.LocalSymbol
	tradingClass := contract.TradingClass

	// Discovery requests need SMART defaults. An exact positive-ConID lookup
	// deliberately does not: an empty executable route is the fact being
	// resolved, and fabricating SMART would turn route acquisition into an
	// alternate-routing request.
	exchangeField := contract.Exchange
	currencyField := contract.Currency
	if contract.ConID == 0 {
		exchangeField = ifEmpty(exchangeField, "SMART")
		currencyField = ifEmpty(currencyField, "USD")
	}

	fields := []any{
		reqContractData,
		8,     // version
		reqID, // request id
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField, // use empty string for stocks, actual value for options
		contract.Right,
		multiplierField,
		exchangeField,
		primaryField,
		currencyField,
		localSymbol,
		tradingClass,
		0, // includeExpired = false
		contract.SecIDType,
		contract.SecID,
		"", // issuerId (required for server >= 147, added for server 203)
	}

	msg := c.encodeMsg(fields...)

	// By-fields STK discovery legitimately sends primary='' with conID=0
	// (see primaryField above); trace the wire shape only under debug.
	if contract.SecType == "STK" && contract.PrimaryExch == "" && logging.LevelEnabled(logging.LevelDebug) {
		wireLogger.Debugf("[cid=%d] reqContractData by-fields STK discovery symbol=%s reqID=%d local=%q class=%q fields=%v",
			c.config.ClientID, contract.Symbol, reqID, localSymbol, tradingClass, c.decodeMessage(msg))
	}

	return msg
}

func ifEmpty(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// optionContractKey is the canonical OPRA-style identifier for an OPT
// contract inside the in-memory cache AND the persisted contracts.json.
// The five-field shape (symbol | trading class | expiry | strike | right)
// is load-bearing for SPX/SPXW: a third-Friday SPX-class AM-settled
// contract and the third-Friday SPXW-class PM-settled contract share
// expiry, strike, and right but are different ConIDs with different
// settlement times. Without the trading-class qualifier they collide
// in the cache and the gamma compute mis-prices half a day of TTE on
// the losing leg.
//
// Trading class is uppercased and trimmed for parity with the symbol /
// right handling. Empty class renders as a literal empty segment
// (`SPY||20260521|500.000000|C`), which is the v3-on-disk shape for
// entries migrated forward from v2 files (v2 didn't carry the class).
// Distinct from an explicit `SPY|SPY|...` because the connector always
// fills in TradingClass for OPT contracts, so the empty-class slot is
// only ever populated by the v2-read migration.
func optionContractKey(symbol, tradingClass, expiry string, strike float64, right string) string {
	return strings.ToUpper(strings.TrimSpace(symbol)) + "|" +
		strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" +
		strings.TrimSpace(expiry) + "|" +
		strconv.FormatFloat(strike, 'f', 6, 64) + "|" +
		strings.ToUpper(strings.TrimSpace(right))
}

func optionPrewarmKey(symbol, tradingClass, expiry string) string {
	return strings.ToUpper(strings.TrimSpace(symbol)) + "|" +
		strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" +
		strings.TrimSpace(expiry)
}

func applyContractDetailLite(detail ContractDetailsLite, contract *Contract) {
	if contract == nil {
		return
	}
	optionPrimaryHint := ""
	if strings.EqualFold(contract.SecType, "OPT") {
		optionPrimaryHint = optionUnderlyingPrimaryExchangeHint(contract.Symbol)
	}
	if detail.Exchange != "" {
		contract.Exchange = detail.Exchange
	}
	if detail.PrimaryExch != "" {
		contract.PrimaryExch = detail.PrimaryExch
	}
	if detail.ConID != 0 {
		contract.ConID = detail.ConID
	}
	if detail.LocalSymbol != "" {
		contract.LocalSymbol = detail.LocalSymbol
	}
	if detail.TradingClass != "" {
		contract.TradingClass = detail.TradingClass
	}
	if optionPrimaryHint != "" {
		// Cached OPT details can contain the option listing venue as
		// PrimaryExch; during contract resolution SPY-style stock
		// options still want the underlying chain source hint. The
		// market-data request normalizer clears this field again once
		// a concrete option ConID is known.
		contract.PrimaryExch = optionPrimaryHint
	}
}

func normalizeResolvedOptionMarketDataContract(contract *Contract) {
	if contract == nil || !strings.EqualFold(contract.SecType, "OPT") || contract.ConID == 0 {
		return
	}
	// PrimaryExch is useful while resolving stock-option contracts
	// (SPY wants SMART+ARCA before falling back to venue routes). Once
	// a concrete option ConID is known, carrying the underlying primary
	// into reqMktData can make the gateway reject otherwise valid SPY
	// contracts with code 200. The ConID + option exchange/tradingClass
	// is the identity for the market-data request.
	contract.PrimaryExch = ""
}

func (c *Connection) resolveOptionContract(ctx context.Context, contract *Contract, timeout time.Duration) error {
	if contract == nil {
		return fmt.Errorf("option contract is nil")
	}
	if contract.ConID != 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	if c.applyCachedOptionContract(contract) {
		return nil
	}

	var lastErr error
	for _, att := range optionContractResolutionAttempts(*contract) {
		if err := ctx.Err(); err != nil {
			return err
		}
		detail, err := c.fetchOptionContractDetail(ctx, att.Contract, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			continue
		}
		if detail == nil || detail.ConID == 0 {
			lastErr = fmt.Errorf("contract details unavailable for option %s %s %.2f%s (exchange=%s)", contract.Symbol, contract.Expiry, contract.Strike, contract.Right, att.Label)
			continue
		}

		key := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
		applyContractDetailLite(*detail, contract)

		c.optionContractMu.Lock()
		c.optionContractCache[key] = *detail
		c.optionContractMu.Unlock()
		return nil
	}

	if lastErr != nil {
		return lastErr
	}

	return fmt.Errorf("contract details unavailable for option %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
}

func (c *Connection) applyCachedOptionContract(contract *Contract) bool {
	if c == nil || contract == nil {
		return false
	}
	key := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
	c.optionContractMu.RLock()
	cached, ok := c.optionContractCache[key]
	c.optionContractMu.RUnlock()
	if !ok || cached.ConID == 0 {
		return false
	}
	applyContractDetailLite(cached, contract)
	return true
}

type optionContractRouteAttempt struct {
	Contract Contract
	Label    string
}

func optionContractResolutionAttempts(contract Contract) []optionContractRouteAttempt {
	attempts := []optionContractRouteAttempt{{Contract: contract, Label: optionContractRouteLabel(contract)}}

	if contract.PrimaryExch != "" && !strings.EqualFold(contract.Exchange, contract.PrimaryExch) {
		alt := contract
		alt.Exchange = contract.PrimaryExch
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	if !strings.EqualFold(contract.Exchange, "CBOE") {
		alt := contract
		alt.Exchange = "CBOE"
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	if !strings.EqualFold(contract.Exchange, "SMART") {
		alt := contract
		alt.Exchange = "SMART"
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	seen := make(map[string]struct{})
	dedup := make([]optionContractRouteAttempt, 0, len(attempts))
	for _, att := range attempts {
		key := strings.ToUpper(att.Contract.Exchange) + "|" + strings.ToUpper(att.Contract.PrimaryExch)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dedup = append(dedup, att)
	}
	return dedup
}

func optionContractRouteLabel(contract Contract) string {
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	if primary == "" {
		return exchange
	}
	return exchange + "+" + primary
}

// fetchContractDetailFirst returns the first contractData frame the gateway
// emits for the request — enough for venue facts like MinTick that are
// identical across candidate routes. Option resolution needs the
// candidate-preference logic in fetchOptionContractDetail instead. The wait
// ends with the broker's answer: a frame, the end marker without one (a bond
// line comes as bondContractData, which is not a listing here) or a refusal.
func (c *Connection) fetchContractDetailFirst(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	detailsCh := make(chan ContractDetailsLite, 1)
	serverVersion := c.serverVersion
	reqID, err := c.nextRequestID()
	if err != nil {
		return nil, err
	}
	dataHandlerID := c.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			default:
			}
		}
	})
	defer c.UnregisterHandler(msgContractData, dataHandlerID)
	answered := make(chan error, 1)
	finish := func(id int64, err error) {
		if id != int64(reqID) {
			return
		}
		select {
		case answered <- err:
		default:
		}
	}
	endHandlerID := c.RegisterHandler(msgContractDataEnd, func(fields []string) {
		finish(int64(parseIntSafe(safeGet(fields, 2))), fmt.Errorf("no contract listing for %s", contract.Symbol))
	})
	defer c.UnregisterHandler(msgContractDataEnd, endHandlerID)
	refuse := func(id int64, code int) {
		// The codes that end a contract request; any other is a notice.
		switch code {
		case 200, 320, 321, 322, 354, 502, 503, 504:
			finish(id, &ContractDetailsRequestError{Code: code})
		}
	}
	errorHandlerID := c.RegisterHandler(msgErrMsg, func(fields []string) {
		refuse(int64(parseIntSafe(safeGet(fields, 2))), parseIntSafe(safeGet(fields, 3)))
	})
	defer c.UnregisterHandler(msgErrMsg, errorHandlerID)
	noticeHandlerID := c.RegisterHandler(msgSystemNotification, func(fields []string) {
		if note, err := parseSystemNotificationPayload([]byte(safeGet(fields, 1))); err == nil {
			refuse(note.tickerID, note.code)
		}
	})
	defer c.UnregisterHandler(msgSystemNotification, noticeHandlerID)

	if err := c.sendContractDetailsRequest(contract, reqID); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case detail := <-detailsCh:
		return &detail, nil
	case err := <-answered:
		// The listing is queued before its end marker, so it wins.
		select {
		case detail := <-detailsCh:
			return &detail, nil
		default:
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("contract details timeout for %s", contract.Symbol)
	}
}

func (c *Connection) fetchOptionContractDetail(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	detailsCh := make(chan ContractDetailsLite, 8)
	// The end marker is buffered so a waiter busy with the last detail still
	// sees it; stopCh releases the reader instead of dropping queued details.
	doneCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	defer close(stopCh)

	serverVersion := c.serverVersion
	reqID, err := c.nextRequestID()
	if err != nil {
		return nil, err
	}

	dataHandlerID := c.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			case <-stopCh:
			}
		}
	})

	endHandlerID := c.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if len(fields) < 3 {
			return
		}
		if id, err := strconv.Atoi(fields[2]); err == nil && id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})

	err = c.sendContractDetailsRequestContext(ctx, contract, reqID)
	if err != nil {
		c.UnregisterHandler(msgContractData, dataHandlerID)
		c.UnregisterHandler(msgContractDataEnd, endHandlerID)
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	defer c.UnregisterHandler(msgContractData, dataHandlerID)
	defer c.UnregisterHandler(msgContractDataEnd, endHandlerID)

	var selected *ContractDetailsLite
	prefer := func(candidate ContractDetailsLite) bool {
		if !optionDetailMatchesRequest(candidate, contract) {
			return false
		}
		if selected == nil {
			return true
		}
		// Prefer details that match the requested exchange or primary.
		if !strings.EqualFold(selected.Exchange, contract.Exchange) && strings.EqualFold(candidate.Exchange, contract.Exchange) {
			return true
		}
		if !strings.EqualFold(selected.PrimaryExch, contract.PrimaryExch) && strings.EqualFold(candidate.PrimaryExch, contract.PrimaryExch) {
			return true
		}
		return false
	}

	for {
		select {
		case detail := <-detailsCh:
			if prefer(detail) {
				// copy
				d := detail
				selected = &d
			}
		case <-doneCh:
			for _, detail := range drainQueuedContractDetails(detailsCh, nil) {
				if prefer(detail) {
					d := detail
					selected = &d
				}
			}
			if selected != nil {
				return selected, nil
			}
			return nil, fmt.Errorf("contract details unavailable for option %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
		case <-timer.C:
			return nil, fmt.Errorf("timeout waiting for option contract details for %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func optionDetailMatchesRequest(candidate ContractDetailsLite, contract Contract) bool {
	if candidate.ConID == 0 {
		return false
	}
	requestedClass := strings.TrimSpace(contract.TradingClass)
	if requestedClass != "" && !strings.EqualFold(candidate.TradingClass, requestedClass) {
		return false
	}
	return true
}

// ContractDetailsRequestError preserves a terminal broker code from an option
// prewarm route without exposing broker-provided free text.
type ContractDetailsRequestError struct {
	Code int
}

// Error describes the failed contract-details request and its broker code.
func (e *ContractDetailsRequestError) Error() string {
	return fmt.Sprintf("contract details request failed (IBKR %d)", e.Code)
}

// As projects the contract-details broker rejection onto [*BrokerError].
func (e *ContractDetailsRequestError) As(target any) bool {
	if e == nil || e.Code == 0 {
		return false
	}
	dst, ok := target.(**BrokerError)
	if !ok {
		return false
	}
	*dst = &BrokerError{Code: e.Code, Err: e}
	return true
}

// PrewarmOptionChainResult reports per-expiry outcome of a bulk prewarm:
// the number of contracts cached and the round-trip duration. Useful for
// the daemon-side caller to surface in logs.
type PrewarmOptionChainResult struct {
	Expiry string
	// Listed counts distinct validated contracts returned, including warm entries.
	Listed int
	// Cached counts new inserts only.
	Cached  int
	Dropped int
	Elapsed time.Duration
	Err     error
}

// PrewarmOptionChain bulk-resolves an option chain by issuing partial-contract
// reqContractDetails per expiration (no strike, no right), trying the
// option-resolution routes in turn until one lists contracts, and storing the
// returned contracts in the option-contract cache. This is the technique TWS
// uses internally to populate a chain instantly: IBKR's reqContractDetails
// returns every listed strike × C/P for a given symbol, expiry, and trading
// class in one burst. That costs a round trip per expiry and route instead of
// one per leg, and it sidesteps the IBKR per-account reqContractDetails
// throttle that per-leg resolution runs into. Expiries run concurrently, gated
// by a semaphore (4) to avoid bursting the gateway. Failures are localised —
// one timed-out expiry does not fail the others; tradingClass disambiguates
// classes. It returns one result per expiry; timeout bounds each request, and
// zero or less means 30 seconds.
func (c *Connection) PrewarmOptionChain(
	ctx context.Context,
	symbol string,
	expiries []string,
	tradingClass string,
	timeout time.Duration,
) []PrewarmOptionChainResult {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	results := make([]PrewarmOptionChainResult, len(expiries))
	if len(expiries) == 0 {
		return results
	}

	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, exp := range expiries {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = PrewarmOptionChainResult{Expiry: exp, Err: ctx.Err()}
				return
			}
			defer func() { <-sem }()

			start := time.Now()
			counts, err := c.prewarmOneExpiry(ctx, symbol, exp, tradingClass, timeout)
			if err == nil && counts.dropped == 0 && counts.listed > 0 {
				c.optionContractMu.Lock()
				if c.optionChainPrewarmed == nil {
					c.optionChainPrewarmed = make(map[string]struct{})
				}
				c.optionChainPrewarmed[optionPrewarmKey(symbol, tradingClass, exp)] = struct{}{}
				c.optionContractMu.Unlock()
			}
			results[i] = PrewarmOptionChainResult{
				Expiry:  exp,
				Listed:  counts.listed,
				Cached:  counts.cached,
				Dropped: counts.dropped,
				Elapsed: time.Since(start),
				Err:     err,
			}
		})
	}
	wg.Wait()
	return results
}

type prewarmCounts struct{ listed, cached, dropped int }

// prewarmOneExpiry leaves strike and right empty so IBKR returns the whole expiry.
func (c *Connection) prewarmOneExpiry(ctx context.Context, symbol, expiry, tradingClass string, timeout time.Duration) (prewarmCounts, error) {
	contract := Contract{Symbol: symbol, SecType: "OPT", Expiry: expiry, Exchange: "SMART", PrimaryExch: optionUnderlyingPrimaryExchangeHint(symbol), Currency: "USD", Multiplier: 100, TradingClass: tradingClass}
	attempts := optionContractResolutionAttempts(contract)
	labels := make([]string, 0, len(attempts))
	var lastErr error
	for _, att := range attempts {
		if err := ctx.Err(); err != nil {
			return prewarmCounts{}, err
		}
		start := time.Now()
		counts, err := c.prewarmOneExpiryAttempt(ctx, att.Contract, timeout)
		outcome := "empty"
		if err != nil {
			outcome = err.Error()
		} else if counts.listed > 0 {
			outcome = "complete"
		}
		labels = append(labels, fmt.Sprintf("%s[%s: %s]", att.Label, time.Since(start).Round(time.Millisecond), outcome))
		// Partial results remain explicitly incomplete. Never claim a complete
		// expiry merely because some entries were inserted before a timeout.
		if counts.listed > 0 || counts.dropped > 0 {
			return counts, err
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return prewarmCounts{}, fmt.Errorf("prewarm %s %s class=%s route attempts %s: %w", symbol, expiry, tradingClass, strings.Join(labels, ","), lastErr)
	}
	return prewarmCounts{}, fmt.Errorf("prewarm %s %s class=%s returned zero contract details across route attempts %s", symbol, expiry, tradingClass, strings.Join(labels, ","))
}
