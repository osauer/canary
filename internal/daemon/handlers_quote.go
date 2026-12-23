// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// handleQuoteSnapshot resolves a contract, briefly subscribes to streaming
// market data, harvests whatever ticks arrive within the timeout window, and
// returns a snapshot. We avoid IBKR's true snapshot mode (snapshot=true)
// because it does not reliably emit tickSnapshotEnd for frozen/closed-market
// requests, leaving snapshot calls hanging until the deadline.
func (s *Server) handleQuoteSnapshot(ctx context.Context, req *rpc.Request) (result *rpc.Quote, resultErr error) {
	var p rpc.QuoteSnapshotParams
	if err := decodeFor(api.QuoteSnapshot, req.Params, &p); err != nil {
		return nil, err
	}
	if p.Contract.Symbol == "" {
		return nil, errBadRequest("contract.symbol required")
	}
	if s.opendBroker.opend != nil {
		return s.opendQuote(ctx, p)
	}
	c := s.gatewayConnector()
	a := s.adapterFor(c)
	var healthBinding ibkrlib.ConnectorSessionBinding
	if c != nil {
		healthBinding, _ = c.CaptureSession()
	}
	defer func() { s.observeQuoteHealth(p.Contract, result, resultErr, a, a.BindingFor(healthBinding)) }()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if isOptionQuoteContract(p.Contract) {
		q, err := s.handleOptionQuoteSnapshot(ctx, c, p, timeout)
		if err == nil && quoteCarriesMarketDataWitness(q) {
			s.observeMarketDataWitness(q.AsOf)
		}
		return q, err
	}

	routeContract, echoedContract, routedQuote, err := normaliseStockQuoteContract(p.Contract)
	if err != nil {
		return nil, err
	}
	sym := echoedContract.Symbol
	q := &rpc.Quote{
		Symbol:   sym,
		Contract: echoedContract,
		IVStatus: "unavailable",
		AsOf:     time.Now(),
	}
	// FX pairs (USD.JPY / USD/JPY) are echoed as CASH/IDEALPRO regardless
	// of what the caller stamped on the request. Override the echoed
	// Contract so JSON consumers see the canonical routing. For a bare
	// symbol the actual IBKR subscription is driven by
	// pkg/ibkr.classifySymbol(sym) inside the connector; a request that
	// stamps routing fields subscribes the contract it names (HoldContract).
	if _, quote, ok := ibkrlib.FxPair(sym); ok {
		q.Contract.SecType = "CASH"
		q.Contract.Exchange = "IDEALPRO"
		q.Contract.Currency = quote
	}
	sessionMarket, hasSessionMarket := quoteSessionMarketForContract(q.Contract)

	pollKey := sym
	var releaseSub func()
	if routedQuote {
		key, release, err := s.marketCaches.subs.HoldContract(ctx, routeContract)
		if err != nil && !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			if shell := s.absentQuoteShell(q, err, sessionMarket, hasSessionMarket); shell != nil {
				return shell, nil
			}
			return nil, err
		}
		pollKey = key
		releaseSub = func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			release(cleanup)
		}
	} else {
		// Route through the daemon's subscription manager so a snapshot
		// running concurrently with `quote --watch` (or another snapshot, or
		// an MCP subscriber) shares the same IBKR market-data line via the
		// refcount. Without this, the snapshot's deferred unsubscribe used
		// to cancel the watcher's sub mid-stream.
		release, err := s.marketCaches.subs.Hold(ctx, sym)
		if err != nil && !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			if shell := s.absentQuoteShell(q, err, sessionMarket, hasSessionMarket); shell != nil {
				return shell, nil
			}
			return nil, err
		}
		releaseSub = release
	}
	defer releaseSub()

	var burst quoteBurst
	pollStarted := time.Now()
	if err := pollMarketData(ctx, c, pollKey, pollStarted.Add(timeout), func(d *ibkrlib.MarketData) bool {
		fillQuoteMarketData(q, d)
		labelQuoteCurrency(q, d)
		priced := q.Bid != nil || q.Ask != nil || q.Last != nil
		fallback := quoteFallbackReady(q, pollStarted, timeout)
		if priced || fallback {
			// Capture the gateway's feed state while the subscription is
			// still live — once the deferred unsubscribe fires, the
			// connector's symbol→reqID mapping is gone and the type would
			// always read "". When IBKR omits that notice but only
			// fallback ticks landed, label the row frozen so JSON consumers
			// don't mistake mark/close-only data for a live quote. A read
			// that ends at its deadline mid-burst keeps this label too.
			q.DataType = quoteDataTypeName(d.FeedType, priced, fallback)
		}
		// A mark or close alone ends the read after its grace; beside a
		// price it must not, or a late line's lone bid would end it too.
		return burst.settled(q, d, time.Now(), timeout) || !priced && fallback
	}); err != nil {
		switch {
		case err == context.DeadlineExceeded:
			inactiveKey := pollKey
			if !routedQuote {
				inactiveKey = ibkrlib.DefaultMarketDataKeyForSymbol(sym)
			}
			if inactiveKey != "" {
				if _, inactive := c.InactiveReason(inactiveKey); inactive {
					return nil, ibkrlib.ErrSymbolInactive
				}
			}
		case IsSubscriptionRejected(err):
			// Terminal gateway rejection (354/200): this is the
			// once-per-absence-window honest probe. Fall through to the
			// same shell + historical-fallback shape a quiet timeout
			// produces — a hard error here would red-flag the app's
			// whole market_quotes source over one dead symbol.
			q.Stale = true
			q.StaleReason = err.Error()
		default:
			return nil, err
		}
	}
	q.AsOf = time.Now()
	var historicalBars []ibkrlib.HistoricalBar
	if market, ok := quoteHistoryMarket(q, sessionMarket, hasSessionMarket); ok {
		historicalBars = s.fillQuoteHistoricalFallback(ctx, c, q, market, timeout)
	}
	if p.IncludeLiquidity && strings.EqualFold(q.Contract.SecType, "STK") {
		s.fillQuoteLiquidity(ctx, c, q, sessionMarket, timeout, historicalBars)
	}
	if hasSessionMarket {
		s.attachQuoteSessionContext(q, sessionMarket)
	}
	s.decorateQuote(q, sessionMarket)
	if quoteCarriesMarketDataWitness(q) {
		s.observeMarketDataWitness(q.AsOf)
	}

	return q, nil
}

// absentQuoteShell converts a MarketDataAbsenceError from a subscribe
// path into the honest shell quote callers received before the absence
// memory existed (then: after burning the full poll budget): symbol and
// contract echo, no prices, stale with the stored gateway rejection as
// the reason. Returns nil when err is not an absence error, letting the
// caller propagate normally. A hard RPC error would be dishonest in the
// other direction: the app folds any per-symbol quote error into a red
// market_quotes source-health state for the whole snapshot.
func (s *Server) absentQuoteShell(q *rpc.Quote, err error, market marketcal.Market, hasSessionMarket bool) *rpc.Quote {
	var absent *ibkrlib.MarketDataAbsenceError
	if !errors.As(err, &absent) {
		return nil
	}
	q.AsOf = time.Now()
	if hasSessionMarket {
		s.attachQuoteSessionContext(q, market)
	}
	s.decorateQuote(q, market)
	q.Stale = true
	q.StaleReason = absent.Error()
	return q
}

func isOptionQuoteContract(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "OPT") ||
		(strings.TrimSpace(c.Expiry) != "" && !strings.EqualFold(strings.TrimSpace(c.SecType), "FUT")) ||
		strings.TrimSpace(c.Right) != "" ||
		c.Strike > 0
}

func normaliseStockQuoteContract(in rpc.ContractParams) (ibkrlib.Contract, rpc.ContractParams, bool, error) {
	sym := normSym(in.Symbol)
	if sym == "" {
		return ibkrlib.Contract{}, rpc.ContractParams{}, false, errBadRequest("contract.symbol required")
	}
	secType := strings.ToUpper(strings.TrimSpace(in.SecType))
	if secType == "" {
		secType = "STK"
	}
	market := strings.ToLower(strings.TrimSpace(in.Market))
	exchange := strings.ToUpper(strings.TrimSpace(in.Exchange))
	primary := strings.ToUpper(strings.TrimSpace(in.PrimaryExch))
	currency := normCcy(in.Currency)
	localSymbol := strings.TrimSpace(in.LocalSymbol)
	tradingClass := strings.TrimSpace(in.TradingClass)

	routed := in.ConID > 0 || secType != "STK" || market != "" && market != "us" ||
		exchange != "" ||
		primary != "" ||
		localSymbol != "" ||
		tradingClass != "" ||
		(currency != "" && currency != "USD")

	switch market {
	case "", "us":
		if currency == "" {
			currency = "USD"
		}
		if routed && exchange == "" {
			exchange = "SMART"
		}
	case "de", "germany", "xetra", "ibis":
		if currency == "" {
			currency = "EUR"
		}
		if exchange == "" && primary == "" {
			exchange = "SMART"
			primary = "IBIS"
		}
	case "uk", "london", "lse":
		// The London line (the core's fund on LSEETF, core_rebalance.go
		// coreContractMarket): its row names market "uk"; without this case
		// every preview of it was refused here as unsupported.
		if currency == "" {
			currency = "GBP"
		}
		if exchange == "" && primary == "" {
			exchange = "SMART"
			primary = "LSE"
		}
	default:
		return ibkrlib.Contract{}, rpc.ContractParams{}, false, errBadRequest(fmt.Sprintf("unsupported quote market %q (supported: us, de, uk)", in.Market))
	}
	if routed && exchange == "" {
		exchange = "SMART"
	}

	echo := rpc.ContractParams{
		ConID:        in.ConID,
		Symbol:       sym,
		SecType:      secType,
		Market:       market,
		Exchange:     exchange,
		PrimaryExch:  primary,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
		Multiplier:   in.Multiplier,
		Expiry:       strings.TrimSpace(in.Expiry),
	}
	if !routed {
		echo.Exchange = ""
		if strings.TrimSpace(in.Currency) == "" {
			echo.Currency = ""
		}
	}
	contract := ibkrlib.Contract{
		ConID:        in.ConID,
		Symbol:       sym,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primary,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
		Multiplier:   in.Multiplier,
		Expiry:       strings.TrimSpace(in.Expiry),
	}
	return contract, echo, routed, nil
}

func (s *Server) handleOptionQuoteSnapshot(ctx context.Context, c *ibkrlib.Connector, p rpc.QuoteSnapshotParams, timeout time.Duration) (*rpc.Quote, error) {
	contract, err := normaliseOptionQuoteContract(p.Contract)
	if err != nil {
		return nil, err
	}
	sym := contract.Symbol

	// Hold the underlying while the option line is open. IBKR's model-
	// computation ticks are more reliable when the underlier is also
	// subscribed, and the hold shares any concurrent stock quote/watch line.
	releaseUnder := func() {}
	if release, err := s.marketCaches.subs.Hold(ctx, sym); err == nil {
		releaseUnder = release
	} else if errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
		return nil, err
	} else {
		s.logger.Debugf("quote.option underlying hold %s failed: %v", sym, err)
	}
	defer releaseUnder()

	tradingClass := strings.TrimSpace(contract.TradingClass)
	if tradingClass == "" {
		tradingClass = sym
	}
	key, releaseOption, err := c.HoldOption(ctx, sym, tradingClass, contract.Expiry, contract.Strike, contract.Right)
	if err != nil {
		return nil, err
	}
	defer func() { _ = releaseOption() }()

	q := &rpc.Quote{
		Symbol:   key,
		Contract: contract,
		IVStatus: "unavailable",
		AsOf:     time.Now(),
	}
	if err := pollUntilWithReject(ctx, time.Now().Add(timeout), c.SubscriptionRejectCh(key), key, func() bool {
		if d, ok := c.MarketDataSnapshot()[key]; ok {
			fillQuoteMarketData(q, d)
		}
		if bid, ask, ok := c.OptionQuoteBidAsk(key); ok {
			q.Bid = ptrIfPos(bid)
			q.Ask = ptrIfPos(ask)
		}
		if prev, ok := c.OptionPrevClose(key); ok {
			q.PrevClose = ptrIfPos(prev)
		}
		if iv, ok := c.OptionIV(key); ok && iv > 0 {
			q.IV = &iv
			q.IVStatus = "model"
		}
		if q.DataType == "" {
			q.DataType = marketDataTypeName(c.MarketDataTypeForSymbol(key))
		}
		return q.Bid != nil || q.Ask != nil || q.Last != nil || q.PrevClose != nil || q.IV != nil
	}); err != nil && err != context.DeadlineExceeded {
		// A terminal gateway rejection degrades to the same decorated
		// shell a quiet timeout produces (no fabricated values, stale
		// reason carries the rejection) — mirrors the stock path.
		if !IsSubscriptionRejected(err) {
			return nil, err
		}
		q.Stale = true
		q.StaleReason = err.Error()
	}
	q.AsOf = time.Now()
	s.attachQuoteSessionContext(q, marketcal.MarketUSOptions)
	s.decorateQuote(q, marketcal.MarketUSOptions)
	return q, nil
}

// quoteMarketForStockContract is the calendar a stock's quote and order session
// read: the owner's market word, else the listing, else its currency. A listing
// with no calendar keeps the US one.
func quoteMarketForStockContract(c rpc.ContractParams) marketcal.Market {
	switch strings.ToLower(strings.TrimSpace(c.Market)) {
	case "de", "germany", "xetra", "ibis":
		return marketcal.MarketDEXetra
	case "uk", "london", "lse":
		return marketcal.MarketUKLSE
	}
	return briefview.ListingMarket(c.PrimaryExch, c.Exchange, c.Currency)
}

func quoteSessionMarketForContract(c rpc.ContractParams) (marketcal.Market, bool) {
	if strings.EqualFold(strings.TrimSpace(c.SecType), "OPT") {
		return marketcal.MarketUSOptions, true
	}
	if !quoteHasRegularSessionCalendar(c) {
		return "", false
	}
	return quoteMarketForStockContract(c), true
}

// quoteTradePhase uses the event clock so a weekend receipt cannot relabel
// an extended-hours trade. It does not infer an unsupported venue's hours.
func quoteTradePhase(c rpc.ContractParams, at time.Time) string {
	market, supported := quoteSessionMarketForContract(c)
	if !supported || at.IsZero() {
		return ""
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil || session.State == marketcal.StateUnknown {
		return ""
	}
	if session.Open.IsZero() || session.Close.IsZero() {
		return "closed"
	}
	if at.Before(session.Open) {
		return "pre_market"
	}
	if at.Before(session.Close) {
		return "regular"
	}
	return "post_market"
}

func quoteHasRegularSessionCalendar(c rpc.ContractParams) bool {
	secType := strings.ToUpper(strings.TrimSpace(c.SecType))
	return secType == "" || secType == "STK" || secType == "ETF"
}

func (s *Server) attachQuoteSessionContext(q *rpc.Quote, market marketcal.Market) {
	if q == nil {
		return
	}
	q.TradePhase = quoteTradePhase(q.Contract, q.TradeAt)
	session, err := marketcal.New().SessionAt(market, q.AsOf)
	if err != nil {
		if s.logger != nil {
			s.logger.Debugf("quote session context: %v", err)
		}
		return
	}
	priceMissing := q.Bid == nil && q.Ask == nil && q.Last == nil
	if session.IsOpen && rpc.IsLiveDataType(q.DataType) && !priceMissing {
		return
	}
	converted := marketSessionToRPC(session)
	q.SessionContext = &converted
}

func normaliseOptionQuoteContract(in rpc.ContractParams) (rpc.ContractParams, error) {
	sym := normSym(in.Symbol)
	if sym == "" {
		return rpc.ContractParams{}, errBadRequest("contract.symbol required")
	}
	expiry := strings.TrimSpace(in.Expiry)
	if len(expiry) != 8 {
		return rpc.ContractParams{}, errBadRequest("option contract.expiry must be YYYYMMDD")
	}
	if _, err := time.Parse("20060102", expiry); err != nil {
		return rpc.ContractParams{}, errBadRequest("option contract.expiry must be YYYYMMDD")
	}
	right := strings.ToUpper(strings.TrimSpace(in.Right))
	if right != "C" && right != "P" {
		return rpc.ContractParams{}, errBadRequest("option contract.right must be C or P")
	}
	if in.Strike <= 0 {
		return rpc.ContractParams{}, errBadRequest("option contract.strike must be positive")
	}
	out := in
	out.Symbol = sym
	out.SecType = "OPT"
	out.Expiry = expiry
	out.Right = right
	if out.Multiplier == 0 {
		out.Multiplier = 100
	}
	if out.Exchange == "" {
		out.Exchange = "SMART"
	}
	if out.Currency == "" {
		out.Currency = "USD"
	}
	return out, nil
}

// handleQuoteSubscribe attaches a fan-out tap to the daemon's per-symbol
// subscription registry so callers share one IBKR market-data line per symbol.
func (s *Server) handleQuoteSubscribe(ctx context.Context, req *rpc.Request, enc *json.Encoder, r *bufio.Reader) {
	var p rpc.QuoteSubscribeParams
	if err := json.Unmarshal(req.Params, paramsFor(api.QuoteSubscribe, &p)); err != nil {
		writeError(enc, req.ID, rpc.CodeBadRequest, err.Error())
		return
	}
	if p.Contract.Symbol == "" {
		writeError(enc, req.ID, rpc.CodeBadRequest, "contract.symbol required")
		return
	}

	routeContract, echoedContract, routedQuote, err := normaliseStockQuoteContract(p.Contract)
	if err != nil {
		writeError(enc, req.ID, rpc.CodeBadRequest, err.Error())
		return
	}
	var frames <-chan rpc.Frame
	var release func()
	if routedQuote {
		frames, release, err = s.marketCaches.subs.SubscribeContract(ctx, routeContract)
	} else {
		frames, release, err = s.marketCaches.subs.Subscribe(ctx, echoedContract.Symbol)
	}
	if err != nil {
		if errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			writeError(enc, req.ID, rpc.CodeGatewayUnavailable, err.Error())
			return
		}
		if errors.Is(err, broker.ErrSnapshotOnly) {
			writeError(enc, req.ID, errStreamingNotAvailable.Code, errStreamingNotAvailable.Message)
			return
		}
		writeError(enc, req.ID, rpc.CodeInternal, err.Error())
		return
	}
	defer release()

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	s.streams[req.ID] = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, req.ID)
		s.mu.Unlock()
	}()

	// EOF watcher: streaming clients are silent after the initial subscribe
	// request, so any read result on r means either a stray byte (rare) or
	// connection close (the common case). Either way cancel the stream so
	// release() runs and the refcount drops.
	go func() {
		_, _ = r.ReadByte()
		cancel()
	}()

	for {
		select {
		case <-streamCtx.Done():
			_ = enc.Encode(rpc.Response{ID: req.ID, Ok: true, Stream: true, End: true})
			return
		case frame, ok := <-frames:
			if !ok {
				// Manager torn the tap down (daemon_shutdown, gateway_lost, etc).
				// The terminal error frame, if any, was the last frame delivered
				// before close. Signal stream end to the client envelope.
				_ = enc.Encode(rpc.Response{ID: req.ID, Ok: true, Stream: true, End: true})
				return
			}
			if frame.Error == nil && (frame.Bid != nil || frame.Ask != nil || frame.Last != nil) {
				s.observeMarketDataWitness(frame.T)
			}
			buf, err := json.Marshal(frame)
			if err != nil {
				writeError(enc, req.ID, rpc.CodeInternal, err.Error())
				return
			}
			if err := enc.Encode(rpc.Response{ID: req.ID, Ok: true, Stream: true, Frame: buf}); err != nil {
				return
			}
		}
	}
}

// fillQuoteMarketData projects the connector's current tick cache onto the
// Quote wire shape. Pointer fields preserve the nil-vs-zero contract: absent
// ticks stay nil, genuine positive gateway values are surfaced.
func fillQuoteMarketData(q *rpc.Quote, d *ibkrlib.MarketData) {
	if q == nil || d == nil {
		return
	}
	q.Bid = ptrIfPos(d.Bid)
	q.Ask = ptrIfPos(d.Ask)
	q.Last = ptrIfPos(d.Last)
	q.Mark = ptrIfPos(d.MarkPrice)
	q.PrevClose = ptrIfPos(d.Close)
	q.DayOpen = ptrIfPos(d.Open)
	q.DayHigh = ptrIfPos(d.High)
	q.DayLow = ptrIfPos(d.Low)
	q.Week52High = ptrIfPos(d.Week52High)
	q.Week52Low = ptrIfPos(d.Week52Low)
	q.BidSize = ptrIfPos(d.BidSize)
	q.AskSize = ptrIfPos(d.AskSize)
	q.Volume = ptrIfPos(d.Volume)
	q.AvgVolume = ptrIfPos(d.AvgVolume)
	if d.IV > 0 {
		v := d.IV
		q.IV = &v
		q.IVStatus = "model"
	}
	q.TradeAt = d.LastTradeTime
	for _, at := range []time.Time{d.BidAt, d.AskAt, d.LastAt, d.MarkAt, d.CloseAt} {
		if at.After(q.ReceivedAt) {
			q.ReceivedAt = at
		}
	}
	if !d.LastTradeTime.IsZero() {
		q.PriceAt = d.LastTradeTime
		q.QuotePriceAt = d.LastTradeTime
	}
}

// labelQuoteCurrency puts a stock quote under the currency its prices are
// in. A bare symbol defaults to USD, but the read follows a held listing to
// its own exchange and currency (ibkr routeListingForRead), so a Hong Kong
// holding quoted as "1299" prices in HKD. The subscription knows; the label
// follows it. The order path keeps its exact contract and does not call this.
func labelQuoteCurrency(q *rpc.Quote, d *ibkrlib.MarketData) {
	if q == nil || d == nil {
		return
	}
	if ccy := normCcy(d.Currency); ccy != "" {
		q.Contract.Currency = ccy
	}
}

func quoteNeedsHistoricalFallback(q *rpc.Quote) bool {
	if q == nil {
		return false
	}
	return q.Price == nil &&
		q.Bid == nil &&
		q.Ask == nil &&
		q.Last == nil &&
		q.Mark == nil
}

func quoteNeedsClosedMarketHistoricalContext(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil || quoteMarketIsOpen(q, market) {
		return false
	}
	if q.Last != nil {
		return false
	}
	return q.Mark != nil || q.PrevClose != nil || q.Bid != nil || q.Ask != nil
}

func quoteNeedsHistoricalContext(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil {
		return false
	}
	if quoteNeedsHistoricalFallback(q) || quoteNeedsClosedMarketHistoricalContext(q, market) {
		return true
	}
	if quoteMarketIsOpen(q, market) {
		return false
	}
	return q.RegularClose == nil ||
		q.DayHigh == nil ||
		q.DayLow == nil ||
		q.Week52High == nil ||
		q.Week52Low == nil ||
		q.AvgVolume == nil
}

// quoteHistoryMarket names the calendar whose daily bars a quote needs, if
// any. A US cash index has no session calendar of its own, but outside the
// US equity session IBKR's close tick on it is that day's own close, so its
// change read zero (VIX 0.00%). Its regular close and the close
// before it then come from the daily bars, dated by the US equity close, as
// an ETF's do. Inside the session its quote is current and needs none.
func quoteHistoryMarket(q *rpc.Quote, market marketcal.Market, hasSessionMarket bool) (marketcal.Market, bool) {
	if quoteNeedsHistoryForSession(q, market, hasSessionMarket) {
		return market, true
	}
	if q != nil && !hasSessionMarket && quoteUSCashIndex(q.Contract) && q.RegularClose == nil &&
		!quoteMarketIsOpen(q, marketcal.MarketUSEquity) {
		return marketcal.MarketUSEquity, true
	}
	return market, false
}

func quoteUSCashIndex(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "IND") && strings.EqualFold(strings.TrimSpace(c.Currency), "USD")
}

func quoteNeedsHistoryForSession(q *rpc.Quote, market marketcal.Market, hasSessionMarket bool) bool {
	if !hasSessionMarket {
		return quoteNeedsHistoricalFallback(q)
	}
	return quoteNeedsHistoricalContext(q, market)
}

func (s *Server) fillQuoteHistoricalFallback(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, market marketcal.Market, timeout time.Duration) []ibkrlib.HistoricalBar {
	if c == nil || q == nil || q.Symbol == "" {
		return nil
	}
	bars, err := s.quoteHistoryBars(quoteLiquidityCacheKey(q), market, time.Now(), func() ([]ibkrlib.HistoricalBar, error) {
		return s.fetchQuoteHistoricalBars(ctx, c, q, timeout, 400)
	})
	if err != nil {
		if s.logger != nil {
			s.logger.Debugf("quote historical fallback %s: %v", q.Symbol, err)
		}
		return nil
	}
	applyQuoteHistoricalFallback(q, market, bars)
	return bars
}

// quoteHistoryBars serves a contract's daily bars from the quote history
// cache, or reads them once and keeps them until the market's next close.
// A failed read is kept too, briefly, so one refused symbol does not spend a
// paced broker read on every quote request.
func (s *Server) quoteHistoryBars(key quoteLiquidityKey, market marketcal.Market, now time.Time, fetch func() ([]ibkrlib.HistoricalBar, error)) ([]ibkrlib.HistoricalBar, error) {
	if e, ok := s.marketCaches.quoteHistory.get(key, now); ok {
		return e.bars, e.err
	}
	bars, err := fetch()
	s.marketCaches.quoteHistory.put(key, quoteHistoryEntry{bars: bars, fetched: now, until: quoteHistoryValidUntil(market, now), err: err}, now)
	return bars, err
}

// quoteHistoryValidUntil is when a market's completed-session bars stop
// being current. During a session they are kept a minute, since the last bar
// is still moving. For fifteen minutes after a close they are kept only until
// that settle window ends, so the new session's bar is read once it is final.
// Otherwise they stand until the next regular close. An unknown calendar
// yields zero.
func quoteHistoryValidUntil(market marketcal.Market, now time.Time) time.Time {
	if market == "" {
		return time.Time{}
	}
	last, current, ok := regimecore.LastCompletedMarketSessionWindow(now, market)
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

func (s *Server) fetchQuoteHistoricalBars(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, timeout time.Duration, lookbackDays int) ([]ibkrlib.HistoricalBar, error) {
	if c == nil || q == nil || q.Symbol == "" {
		return nil, fmt.Errorf("quote missing symbol")
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, quoteHistoricalFallbackTimeout(timeout))
	defer cancel()
	bars, err := c.FetchHistoricalDailyBarsWithContract(fallbackCtx, quoteHistoricalContract(q), lookbackDays, 0)
	if err != nil && quoteHistoryRetriesBySymbol(q.Contract.SecType, err) {
		bars, err = c.FetchHistoricalDailyBars(fallbackCtx, q.Symbol, lookbackDays, 0)
	}
	return settledDailyBars(bars, q.Contract.Exchange, q.Contract.PrimaryExch, time.Now()), err
}

// quoteHistoryRetriesBySymbol reports whether a failed routed history read is
// worth repeating by bare symbol. The symbol classifier knows a few indices
// and otherwise assumes a SMART-routed stock, so it can only re-route a
// stock; and a broker that has just said it has no definition for the
// contract, or a name marked inactive, is not asked the same question twice.
func quoteHistoryRetriesBySymbol(secType string, err error) bool {
	if secType = strings.ToUpper(strings.TrimSpace(secType)); secType != "" && secType != "STK" {
		return false
	}
	return !errors.Is(err, ibkrlib.ErrContractNoDefinition) && !errors.Is(err, ibkrlib.ErrSymbolInactive)
}

func (s *Server) fillQuoteLiquidity(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, market marketcal.Market, timeout time.Duration, bars []ibkrlib.HistoricalBar) {
	if q == nil {
		return
	}
	key := quoteLiquidityCacheKey(q)
	if cached, ok := s.marketCaches.quoteLiquidity.get(key, time.Now()); ok {
		applyQuoteLiquidityEntry(q, cached)
		return
	}
	if len(bars) == 0 {
		var err error
		bars, err = s.fetchQuoteHistoricalBars(ctx, c, q, timeout, 45)
		if err != nil {
			entry := quoteLiquidityEntry{status: "unavailable"}
			s.marketCaches.quoteLiquidity.put(key, entry, time.Now())
			applyQuoteLiquidityEntry(q, entry)
			if s.logger != nil {
				s.logger.Debugf("quote liquidity %s: %v", q.Symbol, err)
			}
			return
		}
	}
	liq := computeHistoricalLiquidity20D(bars)
	if liq.sampleDays == 0 {
		entry := quoteLiquidityEntry{status: "unavailable"}
		s.marketCaches.quoteLiquidity.put(key, entry, time.Now())
		applyQuoteLiquidityEntry(q, entry)
		return
	}
	entry := quoteLiquidityEntry{
		status:     "ok",
		source:     "daily_bars",
		sampleDays: liq.sampleDays,
		asOf:       liq.asOf,
	}
	if liq.avgVolume != nil {
		entry.avgVolume = *liq.avgVolume
	}
	if liq.avgDollarVolume != nil {
		entry.avgDollarVolume = *liq.avgDollarVolume
	}
	if liq.sampleDays < 20 {
		entry.status = "partial"
	}
	if entry.asOf.IsZero() {
		if last, ok := latestTechnicalBar(bars); ok {
			entry.asOf = marketCloseForHistoricalBar(market, last, q.AsOf)
		}
	}
	s.marketCaches.quoteLiquidity.put(key, entry, time.Now())
	applyQuoteLiquidityEntry(q, entry)
}

func quoteLiquidityCacheKey(q *rpc.Quote) quoteLiquidityKey {
	if q == nil {
		return quoteLiquidityKey{}
	}
	symbol := normSym(q.Contract.Symbol)
	if symbol == "" {
		symbol = normSym(q.Symbol)
	}
	return quoteLiquidityKey{
		symbol:   symbol,
		market:   strings.ToLower(strings.TrimSpace(q.Contract.Market)),
		exchange: normSym(q.Contract.Exchange),
		primary:  normSym(q.Contract.PrimaryExch),
		currency: normCcy(q.Contract.Currency),
	}
}

func applyQuoteLiquidityEntry(q *rpc.Quote, e quoteLiquidityEntry) {
	if q == nil {
		return
	}
	q.LiquidityStatus = e.status
	q.LiquiditySource = e.source
	q.LiquiditySampleDays = e.sampleDays
	q.LiquidityAsOf = e.asOf
	q.AvgVolume20D = ptrIfPos(e.avgVolume)
	q.AvgDollarVolume20D = ptrIfPos(e.avgDollarVolume)
}

func quoteHistoricalContract(q *rpc.Quote) ibkrlib.Contract {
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

func quoteHistoricalFallbackTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 5 * time.Second
	}
	if timeout > 5*time.Second {
		return 5 * time.Second
	}
	return timeout
}

func applyQuoteHistoricalFallback(q *rpc.Quote, market marketcal.Market, bars []ibkrlib.HistoricalBar) {
	if q == nil || len(bars) == 0 {
		return
	}
	last := bars[len(bars)-1]
	if last.Close <= 0 {
		return
	}
	regularClose := last.Close
	q.RegularClose = &regularClose
	if t := marketCloseForHistoricalBar(market, last, q.AsOf); !t.IsZero() {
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
	if lo, hi := historicalRange(bars, 252); lo > 0 && hi > 0 && (q.Week52Low == nil || q.Week52High == nil) {
		q.Week52Low = &lo
		q.Week52High = &hi
	}
	if avg := averageHistoricalVolume(bars, 30); avg > 0 && q.AvgVolume == nil {
		q.AvgVolume = &avg
	}
}

func marketCloseForDate(market marketcal.Market, date string, at time.Time) time.Time {
	date = normalizeHistoricalDate(date)
	if date == "" && !at.IsZero() {
		date = at.Format("2006-01-02")
	}
	if date == "" {
		return time.Time{}
	}
	res, err := marketcal.New().Query(marketcal.Query{Market: market, Date: date, Days: 1})
	if err != nil || res.Session.Close.IsZero() {
		return time.Time{}
	}
	return res.Session.Close
}

func marketCloseForHistoricalBar(market marketcal.Market, bar ibkrlib.HistoricalBar, at time.Time) time.Time {
	if t := marketCloseForDate(market, bar.Date, at); !t.IsZero() {
		return t
	}
	if !bar.Time.IsZero() {
		if t := marketCloseForDate(market, bar.Time.Format("2006-01-02"), at); !t.IsZero() {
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

func historicalRange(bars []ibkrlib.HistoricalBar, n int) (float64, float64) {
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

func averageHistoricalVolume(bars []ibkrlib.HistoricalBar, n int) int64 {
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

func (s *Server) decorateQuote(q *rpc.Quote, market marketcal.Market) {
	if q == nil {
		return
	}
	feedType := q.DataType
	if q.RegularClose == nil && q.PrevClose != nil && quoteStockLike(q) && quoteMarketIsOpen(q, market) {
		q.RegularClose = q.PrevClose
		q.RegularCloseAt = previousMarketCloseTime(market, q.AsOf)
	}
	q.QuotePrice, q.QuotePriceSource = quoteCurrentQuotePrice(q)
	q.QuotePriceAt = quotePriceTimeForSource(q, q.QuotePriceSource, q.QuotePrice, market)
	if q.RegularClose != nil && q.PriorRegularClose != nil {
		q.RegularChange, q.RegularChangePct = computeQuoteChange(q.RegularClose, q.PriorRegularClose)
	}
	if q.RegularClose != nil && q.QuotePrice != nil {
		q.QuoteChange, q.QuoteChangePct = computeQuoteChange(q.QuotePrice, q.RegularClose)
	}
	q.Price, q.PriceSource = quoteCurrentPrice(q)
	if q.QuotePrice != nil && q.RegularClose != nil {
		q.PrevClose = q.RegularClose
	} else if q.PriceSource == "historical_close" && q.PriorRegularClose != nil {
		q.PrevClose = q.PriorRegularClose
	}
	q.Change, q.ChangePct = computeQuoteChange(q.Price, q.PrevClose)
	q.PriceAt = quotePriceTime(q, market)
	if stale, reason := quoteStaleness(q, market); stale {
		q.Stale = true
		q.StaleReason = reason
	}
	q.DataType = quoteEffectiveDataType(q, market, feedType)
	if feedType != "" && feedType != q.DataType {
		q.FeedType = feedType
	} else {
		q.FeedType = ""
	}
	q.PriceAsOf = quotePriceAsOf(q, market)
	q.QuotePriceAsOf = quoteAsOfLabel(q, market, q.QuotePriceAt, q.QuotePriceSource, q.DataType)
	q.SpreadPct = quoteSpreadPct(q)
	q.VolumePhase = quoteVolumePhase(q, market)
	q.QuoteQuality = quoteQuality(q, market)
	q.Indicative = quoteIndicative(q, market)
	q.WarningDetails = quoteWarningDetails(q, market)
}

func quoteStockLike(q *rpc.Quote) bool {
	if q == nil {
		return false
	}
	secType := strings.ToUpper(strings.TrimSpace(q.Contract.SecType))
	return secType == "" || secType == "STK" || secType == "ETF"
}

func quoteCurrentPrice(q *rpc.Quote) (*float64, string) {
	if q == nil {
		return nil, ""
	}
	if q.Price != nil && q.PriceSource != "" {
		return q.Price, q.PriceSource
	}
	if q.QuotePrice != nil {
		return q.QuotePrice, q.QuotePriceSource
	}
	if q.RegularClose != nil {
		return q.RegularClose, "historical_close"
	}
	if q.PrevClose != nil {
		return q.PrevClose, "prev_close"
	}
	return nil, ""
}

func quoteCurrentQuotePrice(q *rpc.Quote) (*float64, string) {
	if q == nil {
		return nil, ""
	}
	if q.Last != nil {
		return q.Last, "last"
	}
	if q.Mark != nil {
		return q.Mark, "mark"
	}
	if q.Bid != nil && q.Ask != nil {
		v := (*q.Bid + *q.Ask) / 2
		return &v, "mid"
	}
	if q.Bid != nil {
		return q.Bid, "bid"
	}
	if q.Ask != nil {
		return q.Ask, "ask"
	}
	return nil, ""
}

func quoteSpreadPct(q *rpc.Quote) *float64 {
	if q == nil || q.Bid == nil || q.Ask == nil || *q.Bid <= 0 || *q.Ask <= 0 || *q.Ask < *q.Bid {
		return nil
	}
	mid := (*q.Bid + *q.Ask) / 2
	if mid <= 0 {
		return nil
	}
	v := (*q.Ask - *q.Bid) / mid * 100
	return &v
}

func quoteEffectiveDataType(q *rpc.Quote, market marketcal.Market, feedType string) string {
	if q == nil || q.Price == nil {
		return feedType
	}
	if q.PriceSource == "prev_close" || q.PriceSource == "historical_close" {
		return rpc.MarketDataPrevClose
	}
	if feedType == rpc.MarketDataDelayed || feedType == rpc.MarketDataDelayedFrozen {
		return feedType
	}
	session := quoteSessionFor(q, market)
	if session != nil {
		if quotePriceAtSessionClose(q, *session) && !session.IsOpen {
			return rpc.MarketDataFrozen
		}
	}
	if q.Stale {
		return rpc.MarketDataFrozen
	}
	if feedType != "" {
		return feedType
	}
	return rpc.MarketDataUnknown
}

func quotePriceBeforeSessionDate(q *rpc.Quote, session rpc.MarketSession) bool {
	if q == nil || q.PriceAt.IsZero() || session.Date == "" || session.Timezone == "" {
		return false
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return false
	}
	return q.PriceAt.In(loc).Format("2006-01-02") < session.Date
}

func quotePriceAtSessionClose(q *rpc.Quote, session rpc.MarketSession) bool {
	if q == nil || q.PriceAt.IsZero() || session.Close.IsZero() {
		return false
	}
	return q.PriceAt.Equal(session.Close)
}

func quoteQuality(q *rpc.Quote, market marketcal.Market) string {
	if q == nil || q.Price == nil {
		return "missing"
	}
	if q.DataType == rpc.MarketDataPrevClose {
		return "prev_close"
	}
	if q.Stale {
		return "stale"
	}
	if quoteSpreadIsWide(q) {
		return "wide"
	}
	if quoteOffHours(q, market) || quoteHasDelayedFeed(q) {
		return "indicative"
	}
	return "firm"
}

func quoteIndicative(q *rpc.Quote, market marketcal.Market) bool {
	if q == nil {
		return false
	}
	return quoteOffHours(q, market) || quoteSpreadIsWide(q) || q.DataType == rpc.MarketDataPrevClose ||
		(q.Price != nil && quoteHasDelayedFeed(q))
}

func quoteSpreadIsWide(q *rpc.Quote) bool {
	return q != nil && q.SpreadPct != nil && *q.SpreadPct > 2
}

func quoteOffHours(q *rpc.Quote, market marketcal.Market) bool {
	session := quoteSessionFor(q, market)
	return session != nil && !session.IsOpen
}

func quoteVolumePhase(q *rpc.Quote, market marketcal.Market) string {
	session := quoteSessionFor(q, market)
	if session == nil {
		return ""
	}
	if session.IsOpen {
		return "regular_session"
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err == nil {
		local := at.In(loc)
		switch {
		case !session.Open.IsZero() && local.Before(session.Open.In(loc)):
			return "pre_market_or_prior_session"
		case !session.Close.IsZero() && !local.Before(session.Close.In(loc)):
			return "post_market_or_regular_session"
		}
	}
	return "closed_or_prior_session"
}

func quoteWarningDetails(q *rpc.Quote, market marketcal.Market) []rpc.DataWarning {
	if q == nil {
		return nil
	}
	var out []rpc.DataWarning
	scope := q.Symbol
	if scope == "" {
		scope = q.Contract.Symbol
	}
	switch q.DataType {
	case rpc.MarketDataPrevClose:
		out = append(out, rpc.DataWarning{
			Code:     "selected_price_prev_close",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Selected price is from a prior regular-session close.",
			Impact:   "Do not treat bid/ask/last context as a fresh regular-session trade signal.",
			Action:   "Retry during the regular session or use quote_quality/spread_pct as a gate.",
		})
	case rpc.MarketDataFrozen, rpc.MarketDataDelayedFrozen:
		if quoteOffHours(q, market) {
			out = append(out, rpc.DataWarning{
				Code:     "selected_price_closed_session",
				Scope:    scope,
				Severity: "info",
				Message:  "Selected price is from a closed regular session.",
				Impact:   "The value is suitable as stale context, not as an executable quote.",
			})
		}
	}
	// The feed is the disclosure: an index has no session calendar to call a
	// delayed value off-hours, and an in-session delayed stock is not current.
	if q.Price != nil && quoteHasDelayedFeed(q) {
		out = append(out, rpc.DataWarning{
			Code:     "delayed_feed",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Selected price comes from IBKR's delayed market-data feed, not a real-time quote.",
			Impact:   "Delayed values lag the market and delayed-frozen values repeat the last delayed observation; treat the price as context, not as executable.",
			Action:   "Label the price delayed. This warning clears once IBKR serves the instrument from its real-time feed.",
		})
	}
	if quoteSpreadIsWide(q) {
		out = append(out, rpc.DataWarning{
			Code:     "wide_spread",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Bid/ask spread is wide.",
			Impact:   "Liquidity gates should treat this as indicative until quotes tighten.",
			Action:   "Check spread_pct and retry during regular trading hours.",
		})
	}
	if quoteOffHours(q, market) {
		out = append(out, rpc.DataWarning{
			Code:     "off_hours_quote",
			Scope:    scope,
			Severity: "info",
			Message:  "Market is outside its regular session.",
			Impact:   "Quotes and volume may be thin, partial, or carried from the prior session.",
		})
	}
	return out
}

func quoteSessionFor(q *rpc.Quote, market marketcal.Market) *rpc.MarketSession {
	if q != nil && q.SessionContext != nil {
		return q.SessionContext
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil {
		return nil
	}
	converted := marketSessionToRPC(session)
	return &converted
}

// quoteBurstSettle is how long a quote read waits for the rest of a line's
// opening messages once it has seen the first price.
const quoteBurstSettle = 250 * time.Millisecond

// quoteBurst decides when a quote read holds the broker's quote rather than
// the start of it. The broker sends bid, ask and last as separate messages,
// so a read that stops at the first price takes a lone bid as the price
// while the last trade is a moment behind it (an Add read once
// returned 109.99 "bid" with ask 110.01 and last 110 already on the wire).
//
// A complete quote is settled at once. Anything less waits quoteBurstSettle,
// counted from the newest price receipt at first sight: a line that went
// quiet long ago (a closed market may show one side) answers immediately,
// and a line that keeps ticking cannot extend the wait. After the wait the
// read returns what the broker sent, and the quote's price source names the
// field it used.
type quoteBurst struct{ since time.Time }

func (b *quoteBurst) settled(q *rpc.Quote, d *ibkrlib.MarketData, now time.Time, timeout time.Duration) bool {
	if q == nil || d == nil || q.Bid == nil && q.Ask == nil && q.Last == nil {
		return false
	}
	if quoteComplete(q) {
		return true
	}
	if b.since.IsZero() {
		b.since = d.LastPriceTickAt
	}
	// A short read keeps half its budget, as quoteFallbackReady does.
	return now.Sub(b.since) >= min(quoteBurstSettle, timeout/2)
}

// quoteComplete reports whether the broker has sent every price this kind of
// instrument quotes: a currency pair has no last trade, an index no bid or
// ask.
func quoteComplete(q *rpc.Quote) bool {
	switch strings.ToUpper(strings.TrimSpace(q.Contract.SecType)) {
	case "CASH":
		return q.Bid != nil && q.Ask != nil
	case "IND":
		return q.Last != nil
	}
	return q.Bid != nil && q.Ask != nil && q.Last != nil
}

func quoteFallbackReady(q *rpc.Quote, pollStarted time.Time, timeout time.Duration) bool {
	if q == nil || (q.Mark == nil && q.PrevClose == nil) {
		return false
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	grace := 750 * time.Millisecond
	if timeout < grace {
		grace = timeout / 2
	}
	if grace <= 0 {
		return true
	}
	return time.Since(pollStarted) >= grace
}

func quotePriceTime(q *rpc.Quote, market marketcal.Market) time.Time {
	if q == nil || q.Price == nil {
		return time.Time{}
	}
	return quotePriceTimeForSource(q, q.PriceSource, q.Price, market)
}

func quoteHasDelayedFeed(q *rpc.Quote) bool {
	return q != nil && (q.DataType == rpc.MarketDataDelayed || q.DataType == rpc.MarketDataDelayedFrozen || q.FeedType == rpc.MarketDataDelayed || q.FeedType == rpc.MarketDataDelayedFrozen)
}

func quotePriceTimeForSource(q *rpc.Quote, source string, price *float64, market marketcal.Market) time.Time {
	if q == nil || price == nil {
		return time.Time{}
	}
	if quoteHasDelayedFeed(q) {
		switch source {
		case "last":
			return q.TradeAt
		case "historical_close":
			return q.RegularCloseAt
		case "prev_close":
			return previousMarketCloseTime(market, q.AsOf)
		default:
			return time.Time{}
		}
	}

	switch source {
	case "last":
		if quoteTickTimeUsable(q, price, q.PriceAt, market) {
			return q.PriceAt
		}
	case "mark":
		if quoteTickTimeUsable(q, price, q.PriceAt, market) {
			return q.PriceAt
		}
	case "mid", "bid", "ask":
		if !q.AsOf.IsZero() {
			return q.AsOf
		}
	case "prev_close":
		if t := previousMarketCloseTime(market, q.AsOf); !t.IsZero() {
			return t
		}
	case "historical_close":
		if !q.RegularCloseAt.IsZero() {
			return q.RegularCloseAt
		}
	}
	if !q.AsOf.IsZero() {
		return q.AsOf
	}
	return time.Now()
}

func quoteTickTimeUsable(q *rpc.Quote, price *float64, tickAt time.Time, market marketcal.Market) bool {
	if q == nil || price == nil || tickAt.IsZero() {
		return false
	}
	if q.RegularClose != nil && !q.RegularCloseAt.IsZero() && tickAt.Equal(q.RegularCloseAt) && !floatClose(*price, *q.RegularClose) {
		return false
	}
	session := quoteSessionFor(q, market)
	if session == nil || session.Timezone == "" {
		return true
	}
	if q.RegularClose != nil && quotePriceBeforeSessionDate(&rpc.Quote{PriceAt: tickAt}, *session) && !floatClose(*price, *q.RegularClose) {
		return false
	}
	return true
}

func floatClose(a, b float64) bool {
	return math.Abs(a-b) < 0.005
}

func previousMarketCloseTime(market marketcal.Market, at time.Time) time.Time {
	if at.IsZero() {
		at = time.Now()
	}
	cal := marketcal.New()
	session, err := cal.SessionAt(market, at)
	if err != nil {
		return time.Time{}
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return time.Time{}
	}
	local := at.In(loc)
	if (session.State == marketcal.StateRegular || session.State == marketcal.StateEarlyClose) &&
		!session.Close.IsZero() && !local.Before(session.Close) {
		return session.Close
	}
	for i := 1; i <= 14; i++ {
		day := local.AddDate(0, 0, -i).Format("2006-01-02")
		res, err := cal.Query(marketcal.Query{Market: market, Date: day, Days: 1})
		if err != nil {
			continue
		}
		s := res.Session
		if (s.State == marketcal.StateRegular || s.State == marketcal.StateEarlyClose) && !s.Close.IsZero() {
			return s.Close
		}
	}
	return time.Time{}
}

func quotePriceAsOf(q *rpc.Quote, market marketcal.Market) string {
	if q == nil || q.PriceAt.IsZero() {
		return ""
	}
	return quoteAsOfLabel(q, market, q.PriceAt, q.PriceSource, q.DataType)
}

func quoteAsOfLabel(q *rpc.Quote, market marketcal.Market, at time.Time, source, dataType string) string {
	if q == nil || at.IsZero() {
		return ""
	}
	loc := quoteMarketLocation(q, market)
	t := at
	if loc != nil {
		t = t.In(loc)
	}
	label := "As of"
	if source == "prev_close" || source == "historical_close" || dataType == rpc.MarketDataPrevClose {
		label = "At close"
	} else if dataType == rpc.MarketDataDelayedFrozen {
		if quoteMarketIsOpen(q, market) {
			label = "Delayed frozen"
		}
	} else if dataType == rpc.MarketDataFrozen {
		if quoteMarketIsOpen(q, market) {
			label = "Frozen"
		}
	} else if dataType == rpc.MarketDataDelayed {
		label = "Delayed"
	}
	return fmt.Sprintf("%s: %s", label, t.Format("Jan 2 at 03:04:05 PM MST"))
}

func quoteMarketLocation(q *rpc.Quote, market marketcal.Market) *time.Location {
	if q != nil && q.SessionContext != nil && q.SessionContext.Timezone != "" {
		if loc, err := time.LoadLocation(q.SessionContext.Timezone); err == nil {
			return loc
		}
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil || session.Timezone == "" {
		return nil
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return nil
	}
	return loc
}

// quoteStaleAfter bounds a price's age during market hours.
const quoteStaleAfter = 15 * time.Minute

// quoteDelayedFeedLag is how far IBKR's delayed feed trails the market: 15
// to 20 minutes by venue (docs/docs/understand/market-data.md). A delayed
// price carries its trade time, so it is held to quoteStaleAfter only beyond
// that lag; otherwise every ordinary delayed print would read stale.
const quoteDelayedFeedLag = 20 * time.Minute

func quoteStaleness(q *rpc.Quote, market marketcal.Market) (bool, string) {
	if q == nil || !quoteMarketIsOpen(q, market) {
		return false, ""
	}
	if q.PriceSource == "prev_close" {
		return true, "market is open but only previous close is available"
	}
	if q.DataType == rpc.MarketDataFrozen || q.DataType == rpc.MarketDataDelayedFrozen {
		return true, "market is open but quote data is frozen"
	}
	if q.PriceAt.IsZero() || q.AsOf.IsZero() {
		return false, ""
	}
	limit, feed := quoteStaleAfter, ""
	if quoteHasDelayedFeed(q) {
		limit, feed = quoteStaleAfter+quoteDelayedFeedLag, "delayed "
	}
	if age := q.AsOf.Sub(q.PriceAt); age > limit {
		return true, fmt.Sprintf("%sprice timestamp is %s old during market hours", feed, formatQuoteAge(age))
	}
	return false, ""
}

func quoteMarketIsOpen(q *rpc.Quote, market marketcal.Market) bool {
	if q != nil && q.SessionContext != nil {
		return q.SessionContext.IsOpen
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	return err == nil && session.IsOpen
}

func formatQuoteAge(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	d = d.Round(time.Minute)
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	if h > 0 && m > 0 {
		return fmt.Sprintf("%dh%dm", h, m)
	}
	if h > 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dm", m)
}

// computeQuoteChange returns (change, change_pct) pointers given a current
// price and prevClose. Both stay nil unless price and prevClose are present
// and prevClose is strictly positive — no fabrication, no divide-by-zero.
// Centralised here so quote, watchlist, scan, and position callers share
// one formula.
func computeQuoteChange(price, prevClose *float64) (*float64, *float64) {
	if price == nil || prevClose == nil || *prevClose <= 0 {
		return nil, nil
	}
	chg := *price - *prevClose
	pct := chg / *prevClose * 100
	return &chg, &pct
}

// marketDataTypeName maps the gateway's numeric data-type notice
// (1=RealTime, 2=Frozen, 3=Delayed, 4=DelayedFrozen) to a stable
// lower-case string used on the wire and in the CLI badge. Empty for
// unknown so callers can omit the field via omitempty.
func marketDataTypeName(t int) string {
	switch t {
	case 1:
		return rpc.MarketDataLive
	case 2:
		return rpc.MarketDataFrozen
	case 3:
		return rpc.MarketDataDelayed
	case 4:
		return rpc.MarketDataDelayedFrozen
	default:
		return ""
	}
}

func quoteDataTypeName(notice int, hasCurrentPrice, hasFallbackPrice bool) string {
	dt := marketDataTypeName(notice)
	if hasCurrentPrice {
		if dt != "" {
			return dt
		}
		return rpc.MarketDataUnknown
	}
	if hasFallbackPrice {
		switch dt {
		case rpc.MarketDataDelayed, rpc.MarketDataDelayedFrozen:
			return dt
		default:
			return rpc.MarketDataFrozen
		}
	}
	return dt
}
