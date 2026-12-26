// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
)

// contractDetailsRequest tracks one in-flight reqContractDetails so a system
// notice targeting its reqID can fail it immediately. resolutionKey is the
// inactive-mark key a definition rejection should count against, empty for
// derivative probes whose rejections are routine (option fan-outs request
// strike supersets; FX resolution quotes both pair directions).
type contractDetailsRequest struct {
	resolutionKey string
	fail          chan error
	sentAt        time.Time
	// keepText fails the request with a *ContractDetailsRejection carrying
	// IBKR's code and text; only bond lookups ask for it.
	keepText bool
}

// registerContractDetailsRequest arms reqID for notice-driven failure and
// returns the request plus a release func the caller must defer.
func (c *Connector) registerContractDetailsRequest(reqID int, resolutionKey string) (*contractDetailsRequest, func()) {
	return c.armContractDetailsRequest(reqID, &contractDetailsRequest{resolutionKey: resolutionKey})
}

// registerBondContractDetailsRequest is registerContractDetailsRequest for a
// bond lookup, whose rejection keeps IBKR's code and text for the lookup's
// gap line.
func (c *Connector) registerBondContractDetailsRequest(reqID int) (*contractDetailsRequest, func()) {
	return c.armContractDetailsRequest(reqID, &contractDetailsRequest{keepText: true})
}

func (c *Connector) armContractDetailsRequest(reqID int, req *contractDetailsRequest) (*contractDetailsRequest, func()) {
	req.fail, req.sentAt = make(chan error, 1), time.Now()
	c.contractDetailsMu.Lock()
	c.contractDetailsReqs[reqID] = req
	c.contractDetailsMu.Unlock()
	return req, func() {
		c.contractDetailsMu.Lock()
		delete(c.contractDetailsReqs, reqID)
		c.contractDetailsMu.Unlock()
	}
}

// pendingContractDetailsKey returns the inactive-mark key a definition
// rejection for reqID should count against, or "" when reqID is not a live
// contract-details request or is a derivative probe.
func (c *Connector) pendingContractDetailsKey(reqID int) string {
	c.contractDetailsMu.Lock()
	req, ok := c.contractDetailsReqs[reqID]
	c.contractDetailsMu.Unlock()
	if !ok {
		return ""
	}
	return req.resolutionKey
}

// failPendingContractDetails fails the contract-details request owning reqID,
// if any, so the caller returns on the broker's answer instead of burning its
// full budget and reporting a timeout. Informational codes leave the request
// running, matching failPendingHistorical. Returns true when reqID belonged to
// a pending contract-details request.
func (c *Connector) failPendingContractDetails(reqID, code int, message string) bool {
	if code == 0 || code == -1 || (code >= 2100 && code < 2200) {
		return false
	}
	c.contractDetailsMu.Lock()
	req, ok := c.contractDetailsReqs[reqID]
	c.contractDetailsMu.Unlock()
	if !ok {
		return false
	}
	err := fmt.Errorf("contract details request failed (IBKR %d)", code)
	switch {
	case req.keepText:
		err = &ContractDetailsRejection{Code: code, Message: brokerNoticeLine(message)}
	case code == 200 && strings.Contains(strings.ToUpper(message), "NO SECURITY DEFINITION"):
		err = ErrContractNoDefinition
	}
	select {
	case req.fail <- err:
	default:
	}
	return true
}

// ContractDetailsLite contains the routing, identity, schedule, and price-tick
// fields decoded from a broker contract-details response. Option-specific
// fields such as Expiry, Strike, and Right are empty for non-option contracts.
type ContractDetailsLite struct {
	ValidExchanges string
	MarketRuleIDs  string
	ReqID          int
	Symbol         string
	SecType        string
	Expiry         string
	Strike         float64
	Right          string
	Exchange       string
	PrimaryExch    string
	Currency       string
	ConID          int
	UnderConID     int
	LocalSymbol    string
	TradingClass   string
	Multiplier     int
	Industry       string
	Category       string
	Subcategory    string
	StockType      string
	TimeZoneID     string
	TradingHours   string
	LiquidHours    string
	// MinTick is the venue's minimum price increment for the contract.
	// Zero means the gateway did not report one.
	MinTick float64
	// MinSize and SizeIncrement are the broker's order size rules, 0 when
	// the frame carries none.
	MinSize, SizeIncrement float64
	// PriceMagnifier is the broker's price scale for the contract: 1 for a
	// price in the contract's currency, 100 for a London line quoted in
	// pence. 0 means the broker's frame was not read for it (a row seeded
	// from a position or a cache), so the unit is not known. Nothing scales
	// a price by it; an order path refuses a contract whose value is not 1.
	PriceMagnifier int
}

// ResolvedOrderContract is an unambiguous broker contract-details identity
// captured on one exact Connector session. Contract always has a positive
// ConID; MinTick is zero only when the broker omitted it.
type ResolvedOrderContract struct {
	ValidExchanges string
	MarketRuleIDs  string
	UnderConID     int
	Industry       string
	Category       string
	StockType      string
	Contract       Contract
	MinTick        float64
	TimeZoneID     string
	// TradingHours and LiquidHours are the broker's hours lists in TimeZoneID;
	// Add reads an option class's own close from them.
	TradingHours string
	LiquidHours  string
	// MinSize and SizeIncrement are the broker's order size rules from the
	// contract details, 0 when it sent none (StockLot reads them).
	MinSize, SizeIncrement float64
	// PriceMagnifier is ContractDetailsLite.PriceMagnifier: 1 for a price in
	// the contract's currency, 0 when the broker did not say.
	PriceMagnifier int
}

// StockLot is the whole-share lot a stock order on this contract must use:
// the broker's minimum size and size increment, each 1 where the broker sent
// none or a value that is not a whole number of shares of at least one.
func (r ResolvedOrderContract) StockLot() (minimum, increment int) {
	whole := func(v float64) int {
		if v >= 1 && v == math.Trunc(v) && v <= 1e9 {
			return int(v)
		}
		return 1
	}
	return whole(r.MinSize), whole(r.SizeIncrement)
}

// SessionWindows reads the contract's liquid hours, else its trading hours.
func (r ResolvedOrderContract) SessionWindows() ([]TradingWindow, bool) {
	windows, _, ok := sessionWindows(r.TimeZoneID, r.LiquidHours, r.TradingHours)
	return windows, ok
}

// ResolveOrderContractForSession resolves a symbol/option description to one
// exact positive-ConID identity. Epoch-aware handlers and an epoch-bound
// request prevent a callback from a retired socket completing a new preview.
func (c *Connector) ResolveOrderContractForSession(ctx context.Context, binding ConnectorSessionBinding, contract Contract, timeout time.Duration) (ResolvedOrderContract, error) {
	if c == nil || !c.SessionCurrent(binding) {
		return ResolvedOrderContract{}, fmt.Errorf("%w before contract resolution", ErrSessionChanged)
	}
	contract = normalizeMarketDataContract(contract)
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	if contract.SecType == "ETF" {
		// ETF is a daemon/user classification. IBKR contract-details and order
		// wire identity use STK for exchange-traded funds.
		contract.SecType = "STK"
	}
	if contract.Symbol == "" || contract.SecType == "" || contract.Currency == "" {
		return ResolvedOrderContract{}, fmt.Errorf("contract symbol, secType, and currency are required")
	}
	if c.reviewedTerminalContract(contract) {
		return ResolvedOrderContract{}, ErrSymbolInactive
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	resolveCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	details, err := c.orderContractDetails(resolveCtx, binding, contract)
	if errors.Is(err, ErrContractNoDefinition) {
		if onListing, ok := c.orderLookupOnListing(contract); ok {
			details, err = c.orderContractDetails(resolveCtx, binding, onListing)
		}
	}
	if err != nil {
		if !c.SessionCurrent(binding) {
			// The lookup failed because its session ended; say that, not
			// whatever the dying socket reported.
			return ResolvedOrderContract{}, fmt.Errorf("%w during contract resolution: %v", ErrSessionChanged, err)
		}
		return ResolvedOrderContract{}, err
	}
	resolved, err := exactOrderContract(contract, details)
	if err != nil {
		return ResolvedOrderContract{}, err
	}
	if !c.SessionCurrent(binding) {
		return ResolvedOrderContract{}, fmt.Errorf("%w during contract resolution", ErrSessionChanged)
	}
	return resolved, nil
}

// orderHomeExchanges names where to ask about a symbol in a currency whose
// listings SMART does not reach, when an order has no contract id to ask by. It
// says where to ask and no more: the broker's list of routes decides the route.
var orderHomeExchanges = map[string]string{"HKD": "SEHK", "SGD": "SGX"}

// orderLookupOnListing is the second lookup for a stock order the broker refused
// on SMART: IBKR answers a Hong Kong or Singapore listing on SMART with code 200,
// at the contract details as at the quote. Nothing is asked twice for a listing
// SMART reaches, so those frames stay as they were, and the US dollar stocks
// listingRouteInQuestion leaves out take the broker's refusal as final.
func (c *Connector) orderLookupOnListing(contract Contract) (Contract, bool) {
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	if contract.SecType != "STK" || (exchange != "" && exchange != "SMART") {
		return Contract{}, false
	}
	if contract.ConID > 0 {
		if !c.listingRouteInQuestion(contract) {
			return Contract{}, false
		}
		exact := Contract{ConID: contract.ConID, Symbol: contract.Symbol, SecType: "STK"}
		if primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch)); primary != "" && primary != "SMART" {
			exact.Exchange, exact.Currency = primary, contract.Currency
		}
		return exact, true
	}
	home, ok := orderHomeExchanges[contract.Currency]
	if !ok {
		return Contract{}, false
	}
	contract.Exchange = home
	return contract, true
}

// orderContractDetails sends one contract-details request bound to the session
// and returns the broker's rows.
func (c *Connector) orderContractDetails(resolveCtx context.Context, binding ConnectorSessionBinding, contract Contract) ([]ContractDetailsLite, error) {
	conn := binding.connection
	reqID, err := conn.reserveRequestID(nil)
	if err != nil {
		return nil, err
	}
	defer conn.discardRequestIDReservation(reqID)

	detailsCh := make(chan ContractDetailsLite, 64)
	doneCh := make(chan struct{}, 1)
	overflowCh := make(chan struct{}, 1)
	serverVersion := conn.serverVersion
	dataHandlerID := conn.RegisterHandlerAtEpoch(msgContractData, func(fields []string, receiptEpoch uint64) {
		if receiptEpoch != binding.epoch {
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
	endHandlerID := conn.RegisterHandlerAtEpoch(msgContractDataEnd, func(fields []string, receiptEpoch uint64) {
		if receiptEpoch != binding.epoch || len(fields) < 3 {
			return
		}
		id, _ := strconv.Atoi(strings.TrimSpace(fields[2]))
		if id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})
	defer conn.UnregisterHandler(msgContractData, dataHandlerID)
	defer conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
	// A rejection addressed to this reqID ends the wait with the broker's
	// verdict; without it a code 200 burned the whole timeout and came back
	// as a deadline nobody could tell from a slow gateway.
	req, releaseReq := c.registerContractDetailsRequest(reqID, "")
	defer releaseReq()

	if err := conn.sendContractDetailsRequestForEpoch(resolveCtx, contract, reqID, binding.epoch); err != nil {
		return nil, err
	}
	details := make([]ContractDetailsLite, 0, 2)
	for {
		select {
		case detail := <-detailsCh:
			details = append(details, detail)
		case err := <-req.fail:
			return nil, err
		case <-overflowCh:
			return nil, fmt.Errorf("contract details overflow")
		case <-doneCh:
			for {
				select {
				case detail := <-detailsCh:
					details = append(details, detail)
				case <-overflowCh:
					return nil, fmt.Errorf("contract details overflow")
				default:
					return details, nil
				}
			}
		case <-resolveCtx.Done():
			return nil, resolveCtx.Err()
		}
	}
}

func exactOrderContract(request Contract, details []ContractDetailsLite) (ResolvedOrderContract, error) {
	request.Symbol = strings.ToUpper(strings.TrimSpace(request.Symbol))
	request.SecType = strings.ToUpper(strings.TrimSpace(request.SecType))
	request.Currency = strings.ToUpper(strings.TrimSpace(request.Currency))
	request.Exchange = strings.ToUpper(strings.TrimSpace(request.Exchange))
	request.PrimaryExch = strings.ToUpper(strings.TrimSpace(request.PrimaryExch))
	request.LocalSymbol = strings.TrimSpace(request.LocalSymbol)
	request.TradingClass = strings.TrimSpace(request.TradingClass)
	var selected *ContractDetailsLite
	for i := range details {
		detail := details[i]
		detail.Symbol = strings.ToUpper(strings.TrimSpace(detail.Symbol))
		detail.SecType = strings.ToUpper(strings.TrimSpace(detail.SecType))
		detail.Currency = strings.ToUpper(strings.TrimSpace(detail.Currency))
		detail.Exchange = strings.ToUpper(strings.TrimSpace(detail.Exchange))
		detail.PrimaryExch = strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
		detail.LocalSymbol = strings.TrimSpace(detail.LocalSymbol)
		detail.TradingClass = strings.TrimSpace(detail.TradingClass)
		detail.Expiry = strings.TrimSpace(detail.Expiry)
		detail.Right = strings.ToUpper(strings.TrimSpace(detail.Right))
		if detail.ConID <= 0 || detail.Symbol != request.Symbol || detail.Currency != request.Currency ||
			(request.ConID > 0 && detail.ConID != request.ConID) || !orderContractSecTypeMatches(request.SecType, detail.SecType) ||
			!exactOrderContractRouteMatches(request, detail) {
			continue
		}
		if request.SecType == "OPT" && (detail.Expiry != strings.TrimSpace(request.Expiry) || detail.Right != strings.ToUpper(strings.TrimSpace(request.Right)) ||
			!sameResolvedStrike(detail.Strike, request.Strike) || detail.Multiplier <= 0 || (request.Multiplier > 0 && detail.Multiplier != request.Multiplier)) {
			continue
		}
		if request.LocalSymbol != "" && !strings.EqualFold(request.LocalSymbol, detail.LocalSymbol) {
			continue
		}
		if request.TradingClass != "" && !strings.EqualFold(request.TradingClass, detail.TradingClass) {
			continue
		}
		if selected != nil {
			if selected.ConID != detail.ConID || !strings.EqualFold(selected.Exchange, detail.Exchange) ||
				!strings.EqualFold(selected.PrimaryExch, detail.PrimaryExch) || !strings.EqualFold(selected.LocalSymbol, detail.LocalSymbol) ||
				!strings.EqualFold(selected.TradingClass, detail.TradingClass) || selected.UnderConID != detail.UnderConID || selected.Multiplier != detail.Multiplier ||
				selected.PriceMagnifier != detail.PriceMagnifier {
				return ResolvedOrderContract{}, fmt.Errorf("contract details are ambiguous")
			}
			continue
		}
		copy := detail
		selected = &copy
	}
	if selected == nil {
		return ResolvedOrderContract{}, fmt.Errorf("no exact positive-ConID contract match")
	}
	resolved := request
	resolved.ConID = selected.ConID
	// Preserve the caller's execution route. Contract-details Exchange is an
	// identity filter above, not authority to silently reroute a SMART/direct
	// order. Only fill it when the request truly omitted one. The one move is
	// off a route that cannot work, below.
	if resolved.Exchange == "" && selected.Exchange != "" {
		resolved.Exchange = selected.Exchange
	}
	// For options PrimaryExch is an underlying discovery hint and is commonly
	// absent from option details; preserve the requested hint. Stock/ETF
	// listing identity was strictly filtered and can be enriched here.
	if resolved.PrimaryExch == "" && selected.PrimaryExch != "" {
		resolved.PrimaryExch = selected.PrimaryExch
	}
	resolved.SecType = selected.SecType
	if selected.Multiplier > 0 {
		resolved.Multiplier = selected.Multiplier
	}
	if selected.LocalSymbol != "" {
		resolved.LocalSymbol = selected.LocalSymbol
	}
	if selected.TradingClass != "" {
		resolved.TradingClass = selected.TradingClass
	}
	// A stock order on SMART for a listing the broker's own list leaves SMART
	// off could only be refused, so it goes to the listing's exchange. The
	// preview shows that route and the token binds it.
	if route := listingRouteFromDetail(*selected); resolved.SecType == "STK" && strings.EqualFold(resolved.Exchange, "SMART") && route.refusesSMART {
		resolved.Exchange, resolved.PrimaryExch = route.primary, route.primary
	}
	return ResolvedOrderContract{ValidExchanges: selected.ValidExchanges, MarketRuleIDs: selected.MarketRuleIDs, Contract: resolved, UnderConID: selected.UnderConID, MinTick: selected.MinTick, TimeZoneID: selected.TimeZoneID, TradingHours: selected.TradingHours, LiquidHours: selected.LiquidHours, Industry: selected.Industry, Category: selected.Category, StockType: selected.StockType, MinSize: selected.MinSize, SizeIncrement: selected.SizeIncrement, PriceMagnifier: selected.PriceMagnifier}, nil
}

// exactOrderContractRouteMatches applies caller-supplied routing as an
// identity filter. SMART is an order-routing instruction, not a listing, so it
// does not by itself narrow contract-details rows. A concrete exchange or
// primary exchange must match one of the broker's route identity fields; this
// covers both SMART+PrimaryExch and direct-exchange responses. If both caller
// fields are concrete, both constraints must hold.
func exactOrderContractRouteMatches(request Contract, detail ContractDetailsLite) bool {
	reqExchange := strings.ToUpper(strings.TrimSpace(request.Exchange))
	reqPrimary := strings.ToUpper(strings.TrimSpace(request.PrimaryExch))
	detailExchange := strings.ToUpper(strings.TrimSpace(detail.Exchange))
	detailPrimary := strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
	if reqExchange != "" && reqExchange != "SMART" && reqExchange != detailExchange {
		return false
	}
	if orderContractSecTypeMatches("STK", request.SecType) && reqPrimary != "" && reqPrimary != "SMART" && reqPrimary != detailPrimary {
		return false
	}
	return true
}

func orderContractSecTypeMatches(request, broker string) bool {
	request = strings.ToUpper(strings.TrimSpace(request))
	broker = strings.ToUpper(strings.TrimSpace(broker))
	return request == broker || (request == "ETF" && broker == "STK") || (request == "STK" && broker == "ETF")
}

func sameResolvedStrike(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

// ContractDetailsFirst returns the first contract-details row the gateway
// emits for contract. It does not apply option-candidate preference. A timeout
// of zero or less uses five seconds; context cancellation and send or timeout
// failures are returned to the caller.
func (c *Connector) ContractDetailsFirst(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("not connected to IBKR")
	}
	if c.reviewedTerminalContract(contract) {
		return nil, ErrSymbolInactive
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("no active connection")
	}
	return conn.fetchContractDetailFirst(ctx, contract, timeout)
}

func mergeContractDetailsLite(base, incoming ContractDetailsLite) ContractDetailsLite {
	if base.Symbol == "" {
		base.Symbol = incoming.Symbol
	}
	if base.ConID == 0 {
		base.ConID = incoming.ConID
	}
	if base.Exchange == "" && incoming.Exchange != "" {
		base.Exchange = incoming.Exchange
	}
	if base.PrimaryExch == "" && incoming.PrimaryExch != "" {
		base.PrimaryExch = incoming.PrimaryExch
	}
	if base.Currency == "" && incoming.Currency != "" {
		base.Currency = incoming.Currency
	}
	if base.LocalSymbol == "" && incoming.LocalSymbol != "" {
		base.LocalSymbol = incoming.LocalSymbol
	}
	if base.TradingClass == "" && incoming.TradingClass != "" {
		base.TradingClass = incoming.TradingClass
	}
	if base.Industry == "" && incoming.Industry != "" {
		base.Industry = incoming.Industry
	}
	if base.Category == "" && incoming.Category != "" {
		base.Category = incoming.Category
	}
	if base.Subcategory == "" && incoming.Subcategory != "" {
		base.Subcategory = incoming.Subcategory
	}
	if base.StockType == "" && incoming.StockType != "" {
		base.StockType = incoming.StockType
	}
	if base.TimeZoneID == "" && incoming.TimeZoneID != "" {
		base.TimeZoneID = incoming.TimeZoneID
	}
	if base.TradingHours == "" && incoming.TradingHours != "" {
		base.TradingHours = incoming.TradingHours
	}
	if base.LiquidHours == "" && incoming.LiquidHours != "" {
		base.LiquidHours = incoming.LiquidHours
	}
	if base.PriceMagnifier == 0 && incoming.PriceMagnifier > 0 {
		base.PriceMagnifier = incoming.PriceMagnifier
	}
	if base.MinTick == 0 && incoming.MinTick > 0 {
		base.MinTick = incoming.MinTick
	}
	if base.MinSize == 0 && incoming.MinSize > 0 {
		base.MinSize = incoming.MinSize
	}
	if base.SizeIncrement == 0 && incoming.SizeIncrement > 0 {
		base.SizeIncrement = incoming.SizeIncrement
	}
	return base
}

const contractWarningWindow = 5 * time.Minute

type contractWarningState struct {
	lastEmitted time.Time
	suppressed  int
}

func (c *Connector) coalesceContractWarning(key string, window time.Duration, message string) (string, bool) {
	if window <= 0 {
		window = contractWarningWindow
	}
	now := time.Now()
	if c.contractWarningNow != nil {
		now = c.contractWarningNow()
	}
	c.contractWarningMu.Lock()
	defer c.contractWarningMu.Unlock()
	if c.contractWarningState == nil {
		c.contractWarningState = make(map[string]contractWarningState)
	}
	state := c.contractWarningState[key]
	if !state.lastEmitted.IsZero() && now.Sub(state.lastEmitted) < window {
		state.suppressed++
		c.contractWarningState[key] = state
		return "", false
	}
	if state.suppressed > 0 {
		message += fmt.Sprintf(" (%d identical warnings suppressed)", state.suppressed)
	}
	state.lastEmitted = now
	state.suppressed = 0
	c.contractWarningState[key] = state
	return message, true
}

func (c *Connector) applyContractDetail(detail ContractDetailsLite, contract *Contract) bool {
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
	} else if detail.ConID != 0 {
		connectorLogger.Debugf("Contract detail for %s (conID=%d) missing local symbol", detail.Symbol, detail.ConID)
	}
	if detail.TradingClass != "" {
		contract.TradingClass = detail.TradingClass
	}
	return contract.ConID != 0
}

// normalizeEquityRouting settles a resolved stock's route. A listing reached on
// its own exchange moves to SMART, which keeps SMART's data and routing, unless
// the broker's list of routes for it leaves SMART out. IBKR answers a Hong Kong
// or Singapore listing on SMART with code 200, for quotes and history alike,
// while Tokyo and Europe accept it (seen live), so the list decides and
// not a table of exchanges. An empty list means the broker has not been asked:
// a portfolio hint, for one. The route stays as it always was.
func normalizeEquityRouting(contract *Contract, fallbackPrimary, validExchanges string) {
	if contract == nil || contract.SecType != "STK" {
		return
	}

	if contract.PrimaryExch == "" {
		contract.PrimaryExch = fallbackPrimary
	}
	if contract.PrimaryExch == "" && contract.Exchange != "" && !strings.EqualFold(contract.Exchange, "SMART") {
		contract.PrimaryExch = contract.Exchange
	}
	if contract.PrimaryExch != "" && strings.EqualFold(contract.PrimaryExch, "SMART") {
		contract.PrimaryExch = ""
	}
	if contract.PrimaryExch == "" {
		return
	}
	onListing := strings.EqualFold(contract.Exchange, contract.PrimaryExch) || contract.Exchange == ""
	if listingRefusesSMART(validExchanges) {
		if onListing || strings.EqualFold(contract.Exchange, "SMART") {
			contract.Exchange = contract.PrimaryExch
		}
		return
	}
	if onListing {
		contract.Exchange = "SMART"
	}
}

// listingRefusesSMART reports whether the broker's list of routes for a listing
// is known and leaves SMART out.
func listingRefusesSMART(validExchanges string) bool {
	if strings.TrimSpace(validExchanges) == "" {
		return false
	}
	for venue := range strings.SplitSeq(validExchanges, ",") {
		if strings.EqualFold(strings.TrimSpace(venue), "SMART") {
			return false
		}
	}
	return true
}

// cachedDetailCanRoute reports whether a cached identity may settle a read's
// route. A cached row with no list of routes (a portfolio hint) cannot move a
// read off the exchange the caller named: only the broker's answer can, because
// that move draws a code 200 on a listing SMART does not reach.
func cachedDetailCanRoute(detail ContractDetailsLite, requested Contract) bool {
	return detail.ValidExchanges != "" || requested.Exchange == "" || strings.EqualFold(requested.Exchange, "SMART")
}

func (c *Connector) prepareContract(ctx context.Context, symbol string, fetchTimeout time.Duration, asyncWarm bool) (Contract, bool) {
	start := time.Now()
	upper := strings.ToUpper(symbol)
	secType, exchange, currency, primary := classifySymbol(upper)
	localSymbol, tradingClass := contractDisplayHints(upper, secType)

	// FX pairs split the user-supplied "USD.JPY" into Symbol=USD,
	// Currency=JPY on the wire; the dotted/slash string itself is not a
	// valid IBKR symbol field. Dual-class shares (BRK.B, BF.B) get
	// translated to IBKR's space-form for the same reason — see
	// dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(upper)
	if base, _, ok := FxPair(upper); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primary,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
	}

	if reason, inactive := c.inactiveReason(upper); inactive {
		c.logDebug("Skipping contract hydration for inactive symbol %s (%s)", upper, reason)
		return contract, false
	}

	var hasDetail bool
	validExchanges := ""

	c.contractMu.RLock()
	if detail, ok := c.contractCache[upper]; ok {
		hasDetail = c.applyContractDetail(detail, &contract)
		validExchanges = detail.ValidExchanges
	}
	c.contractMu.RUnlock()

	if !hasDetail && fetchTimeout > 0 && c.conn != nil && c.conn.IsConnected() {
		fetch := c.fetchContractDetails
		if fetch == nil {
			fetch = c.fetchContractDetailsForSymbol
		}
		if details, err := fetch(ctx, upper, fetchTimeout); err == nil && len(details) > 0 {
			detail := details[0]
			c.contractMu.Lock()
			c.contractCache[upper] = detail
			c.contractMu.Unlock()
			hasDetail = c.applyContractDetail(detail, &contract)
			validExchanges = detail.ValidExchanges
		}
	}

	if !hasDetail && asyncWarm && ctx.Err() == nil {
		go c.asyncWarmContractDetails(upper, fetchTimeout)
	}

	elapsed := time.Since(start)
	c.recordContractTiming(symbol, elapsed, hasDetail && contract.ConID != 0)
	normalizeEquityRouting(&contract, primary, validExchanges)

	return contract, hasDetail
}

func (c *Connector) waitForContractDetails(ctx context.Context, symbol string, base Contract, detailsReady bool) (Contract, bool) {
	upper := strings.ToUpper(symbol)
	if (detailsReady && base.ConID != 0) || base.Symbol == "" {
		return base, detailsReady || base.ConID != 0
	}
	deadline := time.Now().Add(contractHydrationWait)
	contract := base
	poll := time.NewTicker(contractHydrationPoll)
	defer poll.Stop()
	for contract.ConID == 0 && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return contract, detailsReady
		case <-poll.C:
		}
		c.contractMu.RLock()
		detail, ok := c.contractCache[upper]
		c.contractMu.RUnlock()
		if !ok {
			continue
		}
		contractCopy := contract
		if c.applyContractDetail(detail, &contractCopy) && contractCopy.ConID != 0 {
			normalizeEquityRouting(&contractCopy, contract.PrimaryExch, detail.ValidExchanges)
			return contractCopy, true
		}
	}
	return contract, detailsReady || contract.ConID != 0
}

func (c *Connector) asyncWarmContractDetails(symbol string, timeout time.Duration) {
	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	if details, err := c.FetchContractDetails(symbol, timeout); err == nil && len(details) > 0 {
		c.contractMu.Lock()
		c.contractCache[symbol] = details[0]
		c.contractMu.Unlock()
		c.clearInactiveCandidate(symbol)
		c.logInfo("Cached contract details for %s (PrimaryExch=%s)", symbol, details[0].PrimaryExch)
	}
}

const (
	minServerVerMdSizeMultiplier = 110
	minServerVerAggGroup         = 121
	minServerVerUnderlyingInfo   = 122
	minServerVerMarketRules      = 126
	minServerVerRealExpiration   = 134
	minServerVerStockType        = 152
	minServerVerFractionalSize   = 163
	minServerVerSizeRules        = 164
	minServerVerFundDataFields   = 179
	minServerVerLastTradeDate    = 182
	minServerVerIneligibility    = 186
)

// SeedContractDetails adds a caller-supplied contract to the Connector's
// in-memory cache when symbol is non-empty, detail has a non-zero ConID, and no
// resolved entry is already cached for that symbol. It never replaces a live
// resolved entry and performs no broker request. The result reports whether the
// seed was applied.
func (c *Connector) SeedContractDetails(symbol string, detail ContractDetailsLite) bool {
	if symbol == "" || detail.ConID == 0 {
		return false
	}
	key := strings.ToUpper(strings.TrimSpace(symbol))
	c.contractMu.Lock()
	defer c.contractMu.Unlock()
	if existing, ok := c.contractCache[key]; ok && existing.ConID != 0 {
		return false
	}
	if retired, ok := c.retiredContracts[key]; ok && retired == detail.ConID {
		// A persisted or sibling-lane copy of an identity this connector
		// already replaced; seeding it would redraw the code 200.
		return false
	}
	c.contractCache[key] = detail
	return true
}

// RetireContract records that IBKR rejected conID for symbol and drops a
// cached entry that still carries it. Later seeds of that identity are
// refused. The daemon uses it to carry a replacement one lane found to the
// other lane, so neither lane persists the retired identity again. It reports
// whether a cached entry was dropped.
func (c *Connector) RetireContract(symbol string, conID int) bool {
	key := strings.ToUpper(strings.TrimSpace(symbol))
	if key == "" || conID == 0 {
		return false
	}
	c.contractMu.Lock()
	defer c.contractMu.Unlock()
	c.recordRetiredContractLocked(key, conID)
	if cached, ok := c.contractCache[key]; ok && cached.ConID == conID {
		delete(c.contractCache, key)
		return true
	}
	return false
}

// RetiredContracts returns a caller-owned copy of the identities this
// connector has seen IBKR retire, by symbol.
func (c *Connector) RetiredContracts() map[string]int {
	c.contractMu.RLock()
	defer c.contractMu.RUnlock()
	out := make(map[string]int, len(c.retiredContracts))
	maps.Copy(out, c.retiredContracts)
	return out
}

func (c *Connector) recordRetiredContractLocked(key string, conID int) {
	if c.retiredContracts == nil {
		c.retiredContracts = make(map[string]int)
	}
	c.retiredContracts[key] = conID
}

// FetchContractDetails returns cached contract details for symbol when a
// resolved entry exists; otherwise it requests all matching rows and waits for
// the broker's completion marker. Identical in-flight requests are coalesced;
// each response handler still filters by request ID so unrelated contracts can
// resolve independently. On timeout it returns any rows already received
// together with [ErrContractDetailsTimeout].
func (c *Connector) FetchContractDetails(symbol string, timeout time.Duration) ([]ContractDetailsLite, error) {
	return c.fetchContractDetailsForSymbol(context.Background(), symbol, timeout)
}

// fetchContractDetailsForSymbol is FetchContractDetails for a caller that may
// be cancelled. A shared request goes on for its other callers and the cache.
func (c *Connector) fetchContractDetailsForSymbol(ctx context.Context, symbol string, timeout time.Duration) ([]ContractDetailsLite, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if _, inactive := c.inactiveReason(symbol); inactive {
		c.logDebug("Contract details fetch skipped for inactive symbol %s", symbol)
		return nil, ErrSymbolInactive
	}
	if cached := c.cachedContractDetail(symbol); cached != nil && cached.ConID != 0 {
		c.logDebug("Contract details fetch satisfied from cache symbol=%s conID=%d", symbol, cached.ConID)
		return []ContractDetailsLite{*cached}, nil
	}
	if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
		c.logDebug("Contract details fetch suppressed for %s (%v)", symbol, missErr)
		return nil, missErr
	}
	details, err := c.coalesceContractDetails(ctx, "symbol\x00"+symbol, timeout, func(wireTimeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
		return c.fetchContractDetailsSymbolWire(symbol, wireTimeout, observe)
	})
	switch {
	case errors.Is(err, ErrContractNoDefinition):
		c.recordContractResolutionMiss(symbol)
	case err == nil && len(details) > 0:
		c.clearContractResolutionMiss(symbol)
	}
	return details, err
}

func (c *Connector) fetchContractDetailsSymbolWire(symbol string, timeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("IBKR connection not available")
	}
	// Prepare contract using the same classification as market data.
	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	secType, exchange, currency, primary := classifySymbol(symbol)
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	contract := Contract{Symbol: wireSymbol, SecType: secType, Exchange: exchange, Currency: currency}
	if primary != "" {
		contract.PrimaryExch = primary
	}
	detailsCh := make(chan ContractDetailsLite, 10)
	// The end marker is buffered: it arrives right behind the last detail,
	// while this waiter may still be handling that detail.
	doneCh := make(chan struct{}, 1)
	// stopCh releases the connection reader once nothing drains detailsCh.
	stopCh := make(chan struct{})
	serverVersion := c.conn.serverVersion
	reqID, err := c.conn.nextRequestID()
	if err != nil {
		return nil, err
	}

	c.logDebug("Contract details fetch start reqID=%d symbol=%s secType=%s exch=%s primary=%s currency=%s", reqID, symbol, contract.SecType, contract.Exchange, contract.PrimaryExch, contract.Currency)

	// Register temporary handlers
	dataHandlerID, endHandlerID := c.conn.registerContractDetailsHandlers(reqID, serverVersion, detailsCh, doneCh, stopCh)

	req, releaseReq := c.registerContractDetailsRequest(reqID, resolutionKeyForSecType(symbol, secType))
	defer releaseReq()

	if err := c.conn.sendContractDetailsRequest(contract, reqID); err != nil {
		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		close(stopCh)
		return nil, err
	}

	// Wait for completion
	var results []ContractDetailsLite
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
			if observe != nil {
				observe(results)
			}
		case <-doneCh:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			results = drainQueuedContractDetails(detailsCh, results)
			close(stopCh)
			if len(results) == 0 {
				c.logDebug("Contract details fetch complete reqID=%d symbol=%s (0 rows)", reqID, symbol)
			} else {
				c.clearInactiveCandidate(symbol)
				first := results[0]
				// Populate the cache so callers that discard the
				// returned slice (e.g. the daemon's prewarm
				// goroutine) still warm contractCache for the
				// next prepareContract / ensureContractDetails
				// lookup. The guard matches deferContractDetailsCleanup:
				// don't clobber an already-resolved entry that
				// another path may have raced to populate.
				c.contractMu.Lock()
				if existing, ok := c.contractCache[symbol]; !ok || existing.ConID == 0 {
					c.contractCache[symbol] = first
				}
				c.contractMu.Unlock()
				c.logDebug("Contract details fetch success reqID=%d symbol=%s count=%d conID=%d exch=%s primary=%s local=%s class=%s",
					reqID, symbol, len(results), first.ConID, first.Exchange, first.PrimaryExch, first.LocalSymbol, first.TradingClass)
			}
			c.noteContractDetailsOutcome(nil, time.Now())
			return results, nil
		case err := <-req.fail:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			close(stopCh)
			c.logDebug("Contract details fetch rejected reqID=%d symbol=%s received=%d: %v", reqID, symbol, len(results), err)
			c.noteContractDetailsOutcome(err, time.Now())
			return results, err
		case <-timer.C:
			c.deferContractDetailsCleanup(symbol, reqID, detailsCh, doneCh, stopCh, dataHandlerID, endHandlerID)
			c.logDebug("Contract details fetch timeout reqID=%d symbol=%s received=%d", reqID, symbol, len(results))
			c.noteContractDetailsOutcome(ErrContractDetailsTimeout, time.Now())
			return results, ErrContractDetailsTimeout
		}
	}
}

// registerContractDetailsHandlers feeds the details of one request into
// details and marks done at the broker's end message. Closing stop releases the
// connection reader once nobody drains details. The caller unregisters both
// handlers.
func (c *Connection) registerContractDetailsHandlers(reqID, serverVersion int, details chan<- ContractDetailsLite, done chan<- struct{}, stop <-chan struct{}) (dataHandlerID, endHandlerID uint64) {
	dataHandlerID = c.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case details <- *lite:
			case <-stop:
			}
		}
	})
	endHandlerID = c.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if len(fields) < 3 {
			return
		}
		rid, _ := strconv.Atoi(safeGet(fields, 2))
		if rid == reqID {
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	return dataHandlerID, endHandlerID
}

// resolutionKeyForSecType returns the key a definition rejection for this
// request should count against, or "" for derivative probes whose rejections
// are routine rather than evidence: option fan-outs request strike supersets
// where some triples are unlisted, and FX resolution quotes both pair
// directions when only one is listed.
func resolutionKeyForSecType(key, secType string) string {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "OPT", "FOP", "WAR", "BAG", "CASH":
		return ""
	}
	return key
}

func (c *Connector) fetchContractDetailsForContract(contract Contract, timeout time.Duration) ([]ContractDetailsLite, error) {
	contract = normalizeMarketDataContract(contract)
	if contract.Symbol == "" {
		return nil, fmt.Errorf("contract symbol is required")
	}
	key := MarketDataKeyForContract(contract)
	if _, inactive := c.inactiveReason(key); inactive {
		c.logDebug("Contract details fetch skipped for inactive routed contract %s", key)
		return nil, ErrSymbolInactive
	}
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	flightKey := "contract\x00" + contractDetailsFlightKey(contract)
	return c.coalesceContractDetails(context.Background(), flightKey, timeout, func(wireTimeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
		return c.fetchContractDetailsForContractWire(contract, key, wireTimeout, observe)
	})
}

func (c *Connector) fetchContractDetailsForContractWire(contract Contract, key string, timeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("IBKR connection not available")
	}

	lookup := contract
	if lookup.SecType == "STK" && lookup.ConID == 0 && lookup.PrimaryExch != "" &&
		(lookup.Exchange == "" || strings.EqualFold(lookup.Exchange, "SMART")) {
		lookup.Exchange = lookup.PrimaryExch
	}

	detailsCh := make(chan ContractDetailsLite, 10)
	// Buffered end marker and reader release, as in fetchContractDetailsSymbolWire.
	doneCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	defer close(stopCh)
	serverVersion := c.conn.serverVersion
	reqID, err := c.conn.nextRequestID()
	if err != nil {
		return nil, err
	}

	c.logDebug("Routed contract details fetch start reqID=%d key=%s secType=%s exch=%s primary=%s currency=%s",
		reqID, key, lookup.SecType, lookup.Exchange, lookup.PrimaryExch, lookup.Currency)

	dataHandlerID, endHandlerID := c.conn.registerContractDetailsHandlers(reqID, serverVersion, detailsCh, doneCh, stopCh)

	req, releaseReq := c.registerContractDetailsRequest(reqID, resolutionKeyForSecType(key, contract.SecType))
	defer releaseReq()

	if err := c.conn.sendContractDetailsRequest(lookup, reqID); err != nil {
		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		return nil, err
	}

	var results []ContractDetailsLite
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
			if observe != nil {
				observe(results)
			}
		case <-doneCh:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			results = drainQueuedContractDetails(detailsCh, results)
			if len(results) > 0 {
				c.clearInactiveCandidate(key)
			}
			c.logDebug("Routed contract details fetch complete reqID=%d key=%s count=%d", reqID, key, len(results))
			c.noteContractDetailsOutcome(nil, time.Now())
			return results, nil
		case err := <-req.fail:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			c.logDebug("Routed contract details fetch rejected reqID=%d key=%s received=%d: %v", reqID, key, len(results), err)
			c.noteContractDetailsOutcome(err, time.Now())
			return results, err
		case <-timer.C:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			c.logDebug("Routed contract details fetch timeout reqID=%d key=%s received=%d", reqID, key, len(results))
			c.noteContractDetailsOutcome(ErrContractDetailsTimeout, time.Now())
			return results, ErrContractDetailsTimeout
		}
	}
}

type contractDetailsFlight struct {
	done    chan struct{}
	results []ContractDetailsLite
	err     error
	waiters int
}

// contractDetailsSharedWireMinimum prevents a short-budget cache warmer from
// becoming the leader and ending the shared broker request before a concurrent
// history caller's longer budget can observe its terminal result. Every caller
// still returns on its own deadline; the detached wire flight remains bounded.
const contractDetailsSharedWireMinimum = 30 * time.Second

// coalesceContractDetails shares one identical wire request. Followers retain
// their own wait budget and timing out never cancels the leader; the flight may
// still populate the contract cache or deliver a terminal broker answer to
// callers whose budgets remain open.
func (c *Connector) coalesceContractDetails(ctx context.Context, key string, timeout time.Duration, fetch func(time.Duration, func([]ContractDetailsLite)) ([]ContractDetailsLite, error)) ([]ContractDetailsLite, error) {
	c.contractDetailsFlightMu.Lock()
	if c.contractDetailsFlights == nil {
		c.contractDetailsFlights = make(map[string]*contractDetailsFlight)
	}
	flight := c.contractDetailsFlights[key]
	if flight != nil {
		flight.waiters++
		c.contractDetailsFlightMu.Unlock()
		return c.waitForContractDetailsFlight(ctx, flight, timeout)
	}
	flight = &contractDetailsFlight{done: make(chan struct{}), waiters: 1}
	c.contractDetailsFlights[key] = flight
	c.contractDetailsFlightMu.Unlock()

	wireTimeout := max(timeout, contractDetailsSharedWireMinimum)
	go func() {
		results, err := fetch(wireTimeout, func(partial []ContractDetailsLite) {
			c.contractDetailsFlightMu.Lock()
			flight.results = cloneContractDetails(partial)
			c.contractDetailsFlightMu.Unlock()
		})
		c.contractDetailsFlightMu.Lock()
		flight.results = cloneContractDetails(results)
		flight.err = err
		delete(c.contractDetailsFlights, key)
		close(flight.done)
		c.contractDetailsFlightMu.Unlock()
	}()
	return c.waitForContractDetailsFlight(ctx, flight, timeout)
}

func (c *Connector) waitForContractDetailsFlight(ctx context.Context, flight *contractDetailsFlight, timeout time.Duration) ([]ContractDetailsLite, error) {
	select {
	case <-flight.done:
		return cloneContractDetails(flight.results), flight.err
	default:
	}
	if timeout <= 0 {
		return c.contractDetailsFlightPartial(flight), ErrContractDetailsTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-flight.done:
		return cloneContractDetails(flight.results), flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return c.contractDetailsFlightPartial(flight), ErrContractDetailsTimeout
	}
}

func (c *Connector) contractDetailsFlightPartial(flight *contractDetailsFlight) []ContractDetailsLite {
	c.contractDetailsFlightMu.Lock()
	defer c.contractDetailsFlightMu.Unlock()
	return cloneContractDetails(flight.results)
}

func cloneContractDetails(in []ContractDetailsLite) []ContractDetailsLite {
	if in == nil {
		return nil
	}
	return append([]ContractDetailsLite(nil), in...)
}

func contractDetailsFlightKey(contract Contract) string {
	contract = normalizeMarketDataContract(contract)
	return strings.Join([]string{
		strconv.Itoa(contract.ConID),
		strings.ToUpper(strings.TrimSpace(contract.Symbol)),
		strings.ToUpper(strings.TrimSpace(contract.SecType)),
		strings.TrimSpace(contract.Expiry),
		strconv.FormatFloat(contract.Strike, 'g', -1, 64),
		strings.ToUpper(strings.TrimSpace(contract.Right)),
		strconv.Itoa(contract.Multiplier),
		strings.ToUpper(strings.TrimSpace(contract.Exchange)),
		strings.ToUpper(strings.TrimSpace(contract.PrimaryExch)),
		strings.ToUpper(strings.TrimSpace(contract.Currency)),
		strings.ToUpper(strings.TrimSpace(contract.LocalSymbol)),
		strings.ToUpper(strings.TrimSpace(contract.TradingClass)),
		strings.ToUpper(strings.TrimSpace(contract.SecIDType)),
		strings.TrimSpace(contract.SecID),
	}, "\x00")
}

// contractDetailsLateGrace is how long the deferred cleanup goroutine
// keeps listening for ContractData frames after FetchContractDetails has
// already timed out and returned to its caller. A late frame within this
// window still populates the cache so the next prepareContract /
// ensureContractDetails call hits a warm entry without a fresh
// round-trip.
//
// Bumped from 3 s to 30 s after observing TWS gateways that respond to
// reqContractDetails between 15-45 s post-request — especially for thin
// CBOE indices (VIX3M) and FX (USD.JPY) in the first hour after a TWS
// cold start. Under 3 s of grace those late frames were always lost,
// which kept the regime row's hyg_50dma / weekly_change_pct fields
// missing for the entire daemon lifetime even though the underlying
// data was on its way. 30 s is short enough that a permanently
// unresponsive gateway still surfaces the failure within one regime
// interval, and the goroutine's handler-registration footprint is
// bounded by the number of distinct symbols (a handful).
const contractDetailsLateGrace = 30 * time.Second

// drainQueuedContractDetails appends details the reader queued before the end
// marker. A select that sees both channels ready may take the marker first.
func drainQueuedContractDetails(detailsCh <-chan ContractDetailsLite, results []ContractDetailsLite) []ContractDetailsLite {
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
		default:
			return results
		}
	}
}

// deferContractDetailsCleanup takes over draining detailsCh after the caller's
// deadline and closes stopCh once nothing will drain it again.
func (c *Connector) deferContractDetailsCleanup(symbol string, reqID int, detailsCh <-chan ContractDetailsLite, doneCh <-chan struct{}, stopCh chan<- struct{}, dataHandlerID, endHandlerID uint64) {
	go func() {
		defer close(stopCh)
		timer := time.NewTimer(contractDetailsLateGrace)
		defer timer.Stop()

		var cachedDetail *ContractDetailsLite

	forLoop:
		for {
			select {
			case detail := <-detailsCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(contractDetailsLateGrace)

				if detail.Symbol != "" {
					d := detail // copy
					cachedDetail = &d
					// Under the symbol asked for, as the answer in time is:
					// the broker's symbol for an FX pair is its base
					// currency, which is also a listed ticker.
					c.contractMu.Lock()
					if existing, ok := c.contractCache[symbol]; !ok || existing.ConID == 0 {
						c.contractCache[symbol] = detail
					}
					c.contractMu.Unlock()
				}
			case <-doneCh:
				break forLoop
			case <-timer.C:
				break forLoop
			}
		}

		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)

		if cachedDetail != nil {
			connectorLogger.Infof("[INFO] Contract details for %s arrived after timeout (reqID=%d, conID=%d)", symbol, reqID, cachedDetail.ConID)
		}

		for {
			select {
			case <-detailsCh:
			default:
				return
			}
		}
	}()
}

func (c *Connector) ensureContractDetails(ctx context.Context, symbol string, timeout time.Duration) (*ContractDetailsLite, error) {
	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return nil, ErrSymbolInactive
	}

	c.contractMu.RLock()
	if cached, ok := c.contractCache[symbol]; ok && cached.ConID != 0 {
		c.contractMu.RUnlock()
		return &cached, nil
	}
	c.contractMu.RUnlock()

	fetch := c.fetchContractDetails
	if fetch == nil {
		fetch = c.fetchContractDetailsForSymbol
	}
	details, err := fetch(ctx, symbol, timeout)
	if err != nil {
		return nil, err
	}
	if len(details) == 0 {
		return nil, fmt.Errorf("contract details unavailable for %s", symbol)
	}
	primary := details[0]
	c.contractMu.Lock()
	c.contractCache[symbol] = primary
	c.contractMu.Unlock()
	return &primary, nil
}

func (c *Connector) cachedContractDetail(symbol string) *ContractDetailsLite {
	symbol = strings.ToUpper(symbol)
	c.contractMu.RLock()
	defer c.contractMu.RUnlock()
	if detail, ok := c.contractCache[symbol]; ok {
		d := detail
		return &d
	}
	return nil
}

func (c *Connector) awaitContractDetail(ctx context.Context, symbol string, wait time.Duration) *ContractDetailsLite {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	ticker := time.NewTicker(contractHydrationPoll)
	defer ticker.Stop()
	for {
		if detail := c.cachedContractDetail(symbol); detail != nil && detail.ConID != 0 {
			return detail
		}
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return nil
		case <-ticker.C:
		}
	}
}

func (c *Connector) seedContractCacheFromPositions(positions map[string]*RawPosition) {
	if len(positions) == 0 {
		return
	}

	hints := make(map[string]ContractDetailsLite, len(positions))
	for _, pos := range positions {
		if pos == nil {
			continue
		}
		if isZeroValueStockPosition(pos) {
			continue
		}
		contract := pos.Contract
		if contract.ConID == 0 {
			continue
		}
		// Only seed bare-symbol cache entries from stock positions. The
		// cache is indexed by the underlying ticker (e.g. "SPY") and is
		// later read by prepareContract when resolving stock quote
		// requests; if a held option (secType=OPT) is allowed to seed
		// under the bare key, prepareContract picks up the option's
		// ConID and `quote SPY` returns the option's pricing instead of
		// the ETF's. Filter to STK only.
		if !strings.EqualFold(contract.SecType, "STK") {
			continue
		}
		symbol := strings.ToUpper(strings.TrimSpace(contract.Symbol))
		if symbol == "" {
			continue
		}

		detail := ContractDetailsLite{
			Symbol:       symbol,
			Exchange:     strings.TrimSpace(contract.Exchange),
			PrimaryExch:  strings.TrimSpace(contract.PrimaryExch),
			ConID:        contract.ConID,
			LocalSymbol:  strings.TrimSpace(contract.LocalSymbol),
			TradingClass: strings.TrimSpace(contract.TradingClass),
		}

		if existing, ok := hints[symbol]; ok {
			hints[symbol] = mergeContractDetailsLite(existing, detail)
		} else {
			hints[symbol] = detail
		}
	}

	if len(hints) == 0 {
		return
	}

	c.contractMu.Lock()
	for symbol, hint := range hints {
		if cached, ok := c.contractCache[symbol]; ok {
			c.contractCache[symbol] = mergeContractDetailsLite(cached, hint)
		} else {
			c.contractCache[symbol] = hint
		}
	}
	c.contractMu.Unlock()
}
