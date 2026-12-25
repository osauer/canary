// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/quotecache"
	"github.com/osauer/canary/v5/internal/daemon/quoterow"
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
	sessionMarket, hasSessionMarket := quoterow.SessionMarket(q.Contract)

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

	var burst quoterow.Burst
	pollStarted := time.Now()
	if err := ibkrpoll.MarketData(ctx, c, pollKey, pollStarted.Add(timeout), func(d *ibkrlib.MarketData) bool {
		quoterow.FillTicks(q, d)
		quoterow.LabelCurrency(q, d)
		priced := q.Bid != nil || q.Ask != nil || q.Last != nil
		fallback := quoterow.FallbackReady(q, pollStarted, timeout)
		if priced || fallback {
			// Capture the gateway's feed state while the subscription is
			// still live — once the deferred unsubscribe fires, the
			// connector's symbol→reqID mapping is gone and the type would
			// always read "". When IBKR omits that notice but only
			// fallback ticks landed, label the row frozen so JSON consumers
			// don't mistake mark/close-only data for a live quote. A read
			// that ends at its deadline mid-burst keeps this label too.
			q.DataType = quoterow.DataTypeName(d.FeedType, priced, fallback)
		}
		// A mark or close alone ends the read after its grace; beside a
		// price it must not, or a late line's lone bid would end it too.
		return burst.Settled(q, d, time.Now(), timeout) || !priced && fallback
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
		case ibkrpoll.IsSubscriptionRejected(err):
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
	if market, ok := quoterow.BarsMarket(q, sessionMarket, hasSessionMarket); ok {
		historicalBars = s.fillQuoteHistoricalFallback(ctx, c, q, market, timeout)
	}
	if p.IncludeLiquidity && strings.EqualFold(q.Contract.SecType, "STK") {
		s.fillQuoteLiquidity(ctx, c, q, sessionMarket, timeout, historicalBars)
	}
	if hasSessionMarket {
		s.attachQuoteSessionContext(q, sessionMarket)
	}
	quoterow.Decorate(q, sessionMarket)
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
	quoterow.Decorate(q, market)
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
	if err := ibkrpoll.UntilWithReject(ctx, time.Now().Add(timeout), c.SubscriptionRejectCh(key), key, func() bool {
		if d, ok := c.MarketDataSnapshot()[key]; ok {
			quoterow.FillTicks(q, d)
		}
		if bid, ask, ok := c.OptionQuoteBidAsk(key); ok {
			q.Bid = ibkrpoll.Positive(bid)
			q.Ask = ibkrpoll.Positive(ask)
		}
		if prev, ok := c.OptionPrevClose(key); ok {
			q.PrevClose = ibkrpoll.Positive(prev)
		}
		if iv, ok := c.OptionIV(key); ok && iv > 0 {
			q.IV = &iv
			q.IVStatus = "model"
		}
		if q.DataType == "" {
			q.DataType = ibkrpoll.DataTypeName(c.MarketDataTypeForSymbol(key))
		}
		return q.Bid != nil || q.Ask != nil || q.Last != nil || q.PrevClose != nil || q.IV != nil
	}); err != nil && err != context.DeadlineExceeded {
		// A terminal gateway rejection degrades to the same decorated
		// shell a quiet timeout produces (no fabricated values, stale
		// reason carries the rejection) — mirrors the stock path.
		if !ibkrpoll.IsSubscriptionRejected(err) {
			return nil, err
		}
		q.Stale = true
		q.StaleReason = err.Error()
	}
	q.AsOf = time.Now()
	s.attachQuoteSessionContext(q, marketcal.MarketUSOptions)
	quoterow.Decorate(q, marketcal.MarketUSOptions)
	return q, nil
}

func (s *Server) attachQuoteSessionContext(q *rpc.Quote, market marketcal.Market) {
	if q == nil {
		return
	}
	q.TradePhase = quoterow.TradePhase(q.Contract, q.TradeAt)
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
	converted := quoterow.SessionRow(session)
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

func (s *Server) fillQuoteHistoricalFallback(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, market marketcal.Market, timeout time.Duration) []ibkrlib.HistoricalBar {
	if c == nil || q == nil || q.Symbol == "" {
		return nil
	}
	bars, err := s.quoteHistoryBars(quoterow.KeyOf(q), market, time.Now(), func() ([]ibkrlib.HistoricalBar, error) {
		return quoterow.FetchBars(ctx, c, q, timeout, 400)
	})
	if err != nil {
		if s.logger != nil {
			s.logger.Debugf("quote historical fallback %s: %v", q.Symbol, err)
		}
		return nil
	}
	quoterow.FillFromBars(q, market, bars)
	return bars
}

// quoteHistoryBars serves a contract's daily bars from the quote history
// cache, or reads them once and keeps them until the market's next close.
// A failed read is kept too, briefly, so one refused symbol does not spend a
// paced broker read on every quote request.
func (s *Server) quoteHistoryBars(key quotecache.ContractKey, market marketcal.Market, now time.Time, fetch func() ([]ibkrlib.HistoricalBar, error)) ([]ibkrlib.HistoricalBar, error) {
	if e, ok := s.marketCaches.quoteHistory.Get(key, now); ok {
		return e.Bars, e.Err
	}
	bars, err := fetch()
	s.marketCaches.quoteHistory.Put(key, quotecache.History{Bars: bars, Fetched: now, Until: quoterow.BarsValidUntil(market, now), Err: err}, now)
	return bars, err
}

func (s *Server) fillQuoteLiquidity(ctx context.Context, c *ibkrlib.Connector, q *rpc.Quote, market marketcal.Market, timeout time.Duration, bars []ibkrlib.HistoricalBar) {
	if q == nil {
		return
	}
	key := quoterow.KeyOf(q)
	if cached, ok := s.marketCaches.quoteLiquidity.Get(key, time.Now()); ok {
		quoterow.FillLiquidity(q, cached)
		return
	}
	if len(bars) == 0 {
		var err error
		bars, err = quoterow.FetchBars(ctx, c, q, timeout, 45)
		if err != nil {
			entry := quotecache.Liquidity{Status: "unavailable"}
			s.marketCaches.quoteLiquidity.Put(key, entry, time.Now())
			quoterow.FillLiquidity(q, entry)
			if s.logger != nil {
				s.logger.Debugf("quote liquidity %s: %v", q.Symbol, err)
			}
			return
		}
	}
	liq := dailybars.MeasureLiquidity(bars)
	if liq.SampleDays == 0 {
		entry := quotecache.Liquidity{Status: "unavailable"}
		s.marketCaches.quoteLiquidity.Put(key, entry, time.Now())
		quoterow.FillLiquidity(q, entry)
		return
	}
	entry := quotecache.Liquidity{
		Status:     "ok",
		Source:     "daily_bars",
		SampleDays: liq.SampleDays,
		AsOf:       liq.AsOf,
	}
	if liq.AvgVolume != nil {
		entry.AvgVolume = *liq.AvgVolume
	}
	if liq.AvgDollarVolume != nil {
		entry.AvgDollarVolume = *liq.AvgDollarVolume
	}
	if liq.SampleDays < 20 {
		entry.Status = "partial"
	}
	if entry.AsOf.IsZero() {
		if last, ok := dailybars.Latest(bars); ok {
			entry.AsOf = quoterow.CloseForBar(market, last, q.AsOf)
		}
	}
	s.marketCaches.quoteLiquidity.Put(key, entry, time.Now())
	quoterow.FillLiquidity(q, entry)
}
