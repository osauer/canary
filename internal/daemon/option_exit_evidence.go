// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/marketlines"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

type optionExitBookScope struct {
	Terminal     map[int]rpc.EarningsTerminalInfo
	Scope        stateio.BrokerScope
	Session      string
	SessionEpoch uint64
	Generation   uint64
	BaseCurrency string
	Positions    []*ibkr.RawPosition
	Health       ibkr.PortfolioStreamHealth
}

type optionExitEvidenceSource interface {
	capture(context.Context) (optionExitBookScope, error)
	current(optionExitBookScope) bool
	option(context.Context, rpc.ContractParams) (*ibkr.OptionRiskMeasurement, error)
	quote(context.Context, rpc.ContractParams) (rpc.OrderQuoteSnapshot, error)
	fx(context.Context, string, string) (orderNotionalAuthority, error)
}

// Only fixed prerequisite codes cross the evidence boundary; broker errors
// may contain private fields or arbitrary text and are never projected.
type optionExitScopeError string

func (e optionExitScopeError) Error() string { return string(e) }

type optionExitBrokerSource struct {
	server    *Server
	authority *orderPreviewBrokerAuthority
}

func (b optionExitBrokerSource) capture(ctx context.Context) (optionExitBookScope, error) {
	a := b.authority
	if !b.server.orderPreviewBrokerAuthorityCurrent(a) {
		return optionExitBookScope{}, optionExitScopeError("broker_session_unavailable")
	}
	scope := b.server.currentBrokerStateScope()
	projection, ok := a.connector.CapturePortfolioProjectionForSession(a.session)
	if !ok {
		return optionExitBookScope{}, optionExitScopeError("portfolio_session_unavailable")
	}
	account, provenance, err := a.connector.RequestAccountSummaryWithProvenance(ctx, orderFXQuoteBudget)
	if err != nil || account == nil {
		return optionExitBookScope{}, optionExitScopeError("account_summary_unavailable")
	}
	if provenance != ibkr.AccountSummaryProvenanceRequest {
		return optionExitBookScope{}, optionExitScopeError("account_summary_not_current")
	}
	if !strings.EqualFold(account.AccountID, scope.Account) {
		return optionExitBookScope{}, optionExitScopeError("account_scope_mismatch")
	}
	if !account.BaseCurrencyProvenance.Proven() {
		return optionExitBookScope{}, optionExitScopeError("account_currency_unproven")
	}
	base, ok := rulefacts.BaseCurrency(account.BaseCurrency)
	if !ok {
		return optionExitBookScope{}, optionExitScopeError("account_currency_unproven")
	}
	// Process-local connection identity is hashed before leaving the daemon.
	// It is never reconstructed from persisted evidence or caller input.
	out := optionExitBookScope{Scope: scope, Session: fmt.Sprintf("%p/%d/%v", a.connector, a.connectorEpoch, a.session),
		SessionEpoch: a.session.Epoch(), Generation: projection.Generation, BaseCurrency: base, Positions: projection.Positions, Health: projection.Health,
		Terminal: b.server.optionExitTerminalEvidence(projection.Positions, b.server.orderNow())}
	if failure := b.currentFailure(out); failure != "" {
		return optionExitBookScope{}, optionExitScopeError(failure)
	}
	return out, nil
}

func (b optionExitBrokerSource) current(scope optionExitBookScope) bool {
	return b.currentFailure(scope) == ""
}

func (b optionExitBrokerSource) currentFailure(scope optionExitBookScope) string {
	if !b.server.orderPreviewBrokerAuthorityCurrent(b.authority) || !sameBrokerScope(scope.Scope, b.server.currentBrokerStateScope()) {
		return "broker_session_unavailable"
	}
	p, ok := b.authority.connector.CapturePortfolioProjectionForSession(b.authority.session)
	if !ok {
		return "portfolio_session_unavailable"
	}
	if p.Generation != scope.Generation || optionExitEvidenceHash(scope.Terminal) != optionExitEvidenceHash(b.server.optionExitTerminalEvidence(p.Positions, b.server.orderNow())) {
		return "portfolio_scope_changed"
	}
	if classifyPortfolioStreamHealth(scope.Scope, p.Health, b.server.orderNow()) != alertshadow.OrderIntegrityHealthCurrent {
		return "portfolio_stream_unavailable"
	}
	if !cachedPositionsMatchBrokerScope(p.Positions, scope.Scope) {
		return "position_account_mismatch"
	}
	return ""
}

func (b optionExitBrokerSource) option(ctx context.Context, contract rpc.ContractParams) (*ibkr.OptionRiskMeasurement, error) {
	a := b.authority
	ctx, cancel := context.WithTimeout(ctx, optionexit.QuoteTimeout)
	defer cancel()
	key, err := a.connector.SubscribeMarketDataWithContractForSession(ctx, a.session, *previewIBKRQuoteContract(contract), marketlines.GenericTicks())
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), time.Second)
		defer done()
		_ = a.connector.UnsubscribeMarketDataForSession(cleanup, a.session, key)
	}()
	var receipt *ibkr.OptionRiskMeasurement
	err = ibkrpoll.UntilWithReject(ctx, time.Now().Add(optionexit.QuoteTimeout), a.connector.SubscriptionRejectCh(key), key, func() bool {
		receipt = a.connector.OptionRiskForSession(a.session, key)
		return receipt != nil && receipt.Delta != nil && receipt.Underlying != nil
	})
	if err != nil || !b.server.orderPreviewBrokerAuthorityCurrent(a) {
		return nil, fmt.Errorf("exact model computation unavailable")
	}
	return receipt, nil
}

func (b optionExitBrokerSource) quote(ctx context.Context, contract rpc.ContractParams) (rpc.OrderQuoteSnapshot, error) {
	q, err := b.server.previewExactSessionContractQuote(ctx, b.authority, contract, optionexit.QuoteTimeout, true)
	if err != nil && !b.server.orderPreviewBrokerAuthorityCurrent(b.authority) {
		return q, errOptionExitBrokerUnavailable
	}
	return q, err
}

func (b optionExitBrokerSource) fx(ctx context.Context, currency, base string) (orderNotionalAuthority, error) {
	if currency == base {
		return orderNotionalAuthority{ContractCurrency: currency, BaseCurrency: base, BasePerContract: 1, Source: orderFXSourceIdentity}, nil
	}
	return b.server.liveExactSessionFX(ctx, b.authority, currency, base)
}

// liveExactSessionFX is the mid of one live two-sided quote of the pair, read
// on the given broker session, as base units per unit of currency. A delayed,
// stale or one-sided quote is no evidence.
func (s *Server) liveExactSessionFX(ctx context.Context, authority *orderPreviewBrokerAuthority, currency, base string) (orderNotionalAuthority, error) {
	contract, inverted, err := fxrates.ReadPair(currency, base)
	if err != nil {
		return orderNotionalAuthority{}, err
	}
	quote, err := s.previewExactSessionFXQuote(ctx, authority, contract, orderFXQuoteBudget)
	if err != nil || !optionexit.LiveQuote(quote) {
		return orderNotionalAuthority{}, fmt.Errorf("live FX unavailable")
	}
	rate := (*quote.Bid + *quote.Ask) / 2
	if inverted {
		rate = 1 / rate
	}
	return newCrossCurrencyOrderNotionalAuthority(1, currency, base, rate, quote.PriceAt, quote.DataType)
}

// exitQuoteInSession reports whether an exact quote was priced while its
// contract's own regular session was open. The exact read names a session on a
// quote only to explain a price that is not the live price of an open session
// (attachQuoteSessionContext). It names none for that live price, and none
// either when the calendar could not be read or the contract has no regular
// session. A quote that names none is therefore neither open nor closed: the
// calendar is asked, and one that cannot answer refuses.
func exitQuoteInSession(c rpc.ContractParams, q rpc.OrderQuoteSnapshot) bool {
	if q.SessionContext != nil && !q.SessionContext.IsOpen {
		return false
	}
	market, ok := quotes.SessionMarket(c)
	if !ok {
		return false
	}
	session, err := marketcal.New().SessionAt(market, q.PriceAt)
	return err == nil && session.IsOpen
}

func optionExitEvidenceHash(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Reuse the exact cancelled/dissolved stock authority used by
// analysisPositions. Neither a missing quote nor a zero mark is an exemption.
// Options, aliases with conflicting identity, and duplicate stock identities
// remain in the measured book. Only fingerprints leave this private receipt.
func (s *Server) optionExitTerminalEvidence(rows []*ibkr.RawPosition, now time.Time) map[int]rpc.EarningsTerminalInfo {
	out := make(map[int]rpc.EarningsTerminalInfo)
	if s == nil || s.earningsState.earningsTerminal == nil {
		return out
	}
	counts := make(map[string]int)
	for _, p := range rows {
		if p != nil && p.Position != 0 {
			counts[normSym(p.Contract.Symbol)]++
		}
	}
	for _, p := range rows {
		if p == nil || p.Position == 0 || p.Contract.SecType != "STK" || counts[normSym(p.Contract.Symbol)] != 1 {
			continue
		}
		match, found := s.earningsState.earningsTerminal.TerminalEarningsFor(risk.NameInput{Symbol: p.Contract.Symbol, StockConID: p.Contract.ConID, StockSecType: p.Contract.SecType}, now)
		info := rpc.EarningsInfo{Symbol: p.Contract.Symbol, Source: "verified_terminal", Status: match.Status, Reason: match.Reason, Terminal: &match.Info}
		if found && earnings.ValidTerminalEarningsAuthority(info, now) {
			out[p.Contract.ConID] = match.Info
		}
	}
	return out
}

func (s *Server) optionExitBoundTerminalEvidence(binding *brokerWriteTransactionBinding, now time.Time) (map[int]rpc.EarningsTerminalInfo, bool) {
	if binding == nil || binding.connector == nil {
		return nil, false
	}
	p, ok := binding.connector.CapturePortfolioProjectionForBoundSession(binding.session)
	if !ok {
		return nil, false
	}
	return s.optionExitTerminalEvidence(p.Positions, now), true
}

func optionExitScopeHash(scope optionExitBookScope) string {
	return optionExitEvidenceHash(struct {
		Scope      stateio.BrokerScope
		Session    string
		Generation uint64
		Base       string
		Terminal   string
	}{scope.Scope, scope.Session, scope.Generation, scope.BaseCurrency, optionExitEvidenceHash(scope.Terminal)})
}

// optionExitScopeFailure requires every nonzero raw broker position to be
// represented exactly once. Unsupported instruments cannot silently shrink
// the denominator. Average cost and every option identity field must agree.
func optionExitScopeFailure(scope optionExitBookScope, pos *rpc.PositionsResult, now time.Time) string {
	if pos == nil || !brokerScopeConcrete(scope.Scope) || scope.Session == "" || scope.SessionEpoch == 0 || scope.Generation == 0 || scope.BaseCurrency == "" ||
		scope.Generation != scope.Health.ProjectionGeneration || classifyPortfolioStreamHealth(scope.Scope, scope.Health, now) != alertshadow.OrderIntegrityHealthCurrent || !cachedPositionsMatchBrokerScope(scope.Positions, scope.Scope) {
		return "portfolio_scope_invalid"
	}
	rows := make(map[int]rpc.PositionView)
	for _, row := range append(slices.Clone(pos.Stocks), pos.Options...) {
		if row.Quantity == 0 {
			continue
		}
		if _, ok := optionexit.ExactContract(row); !ok {
			return "position_identity_incomplete"
		}
		if _, exists := rows[row.ConID]; exists {
			return "position_scope_incomplete"
		}
		rows[row.ConID] = row
	}
	seen := make(map[int]bool)
	for _, raw := range scope.Positions {
		if raw == nil {
			return "position_scope_incomplete"
		}
		if raw.Position == 0 {
			continue
		}
		if seen[raw.Contract.ConID] {
			return "position_scope_incomplete"
		}
		seen[raw.Contract.ConID] = true
		row, ok := rows[raw.Contract.ConID]
		if terminal, excluded := scope.Terminal[raw.Contract.ConID]; excluded && terminal.ContractConID == raw.Contract.ConID &&
			strings.EqualFold(raw.Contract.SecType, "STK") && now.Before(terminal.RevalidateAfter) {
			delete(rows, raw.Contract.ConID)
			continue
		}
		if !ok {
			return "position_scope_incomplete"
		}
		if raw.Position != row.Quantity || raw.AverageCost != row.AvgCost {
			return "position_values_changed"
		}
		c, _ := optionexit.ExactContract(row)
		wire := raw.Contract
		switch strings.ToUpper(strings.TrimSpace(wire.SecType)) {
		case "STK", "STOCK", "ETF", "OPT", "OPTION":
		default:
			return "position_identity_incomplete"
		}
		wire.SecType = orderbook.WireSecType(wire.SecType)
		if c.ConID != wire.ConID || c.Symbol != strings.ToUpper(strings.TrimSpace(wire.Symbol)) || c.SecType != wire.SecType ||
			c.Currency != wire.Currency || c.LocalSymbol != wire.LocalSymbol || c.TradingClass != wire.TradingClass {
			return "position_identity_mismatch"
		}
		// Match the position projection's security-type semantics: stock
		// portfolio frames may carry derivative placeholders that are omitted
		// from PositionView. Every actual option term remains exact.
		if c.SecType == "OPT" && (c.Expiry != wire.Expiry || c.Right != wire.Right || c.Strike != wire.Strike || c.Multiplier != wire.Multiplier) {
			return "option_terms_mismatch"
		}
		delete(rows, raw.Contract.ConID)
	}
	if len(rows) != 0 {
		return "position_scope_incomplete"
	}
	return ""
}

// optionExitReadSlots bounds the broker reads one collection has open at once.
// Each holds one of the 100 market-data lines (pkg/ibkr ratelimiter) for about
// half a second and sends two messages. Four leave the lines to the live
// display, the chain reads and order entry. The message rate is the tighter
// limit: the daemon's other reads can already use most of its 40 a second, and
// the limiter then queues these reads too. More would mostly wait there, ahead
// of requests that arrive later.
const optionExitReadSlots = 4

// optionExitRead is one broker read of the book: a currency's rate, or one
// line's option model or stock quote.
type optionExitRead struct {
	currency string // set for a rate; row and contract are then empty
	row      rpc.PositionView
	contract rpc.ContractParams

	fx      orderNotionalAuthority
	model   *ibkr.OptionRiskMeasurement
	quote   rpc.OrderQuoteSnapshot
	failure string
}

// optionExitReads lists the reads that measure the book, in book order. Each
// currency is read once, right before the first line it values.
func optionExitReads(scope optionExitBookScope, rows []rpc.PositionView) []optionExitRead {
	var reads []optionExitRead
	seen := make(map[string]bool)
	for _, row := range rows {
		if _, excluded := scope.Terminal[row.ConID]; excluded || row.Quantity == 0 {
			continue
		}
		if !seen[row.Currency] {
			seen[row.Currency] = true
			reads = append(reads, optionExitRead{currency: row.Currency})
		}
		contract, _ := optionexit.ExactContract(row)
		reads = append(reads, optionExitRead{row: row, contract: contract})
	}
	return reads
}

// readOptionExitBook makes the reads, a few at a time, and returns the first
// failure by book order, or "". Reads begin in book order. A failure ends the
// reads behind it; those before it run on, so that one of them failing later
// is still the one reported and none is cut short into a failure. It returns
// once every read has ended.
//
// The loop is written out: a shared runner of function values would join these
// reads, in the call graph broker-reach-check reads, to every caller's.
func readOptionExitBook(ctx context.Context, src optionExitEvidenceSource, scope optionExitBookScope, reads []optionExitRead, started time.Time, clock func() time.Time) string {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		first   = len(reads) // the earliest failed read so far
		cancels = make([]context.CancelFunc, 0, len(reads))
		slots   = make(chan struct{}, optionExitReadSlots)
	)
	for i := range reads {
		slots <- struct{}{}
		readCtx, cancel := context.WithCancel(ctx)
		mu.Lock()
		cancels = append(cancels, cancel)
		failed := first < i
		mu.Unlock()
		if failed {
			cancel()
			break
		}
		wg.Go(func() {
			defer func() { cancel(); <-slots }()
			if reads[i].failure = readOptionExitLine(readCtx, src, scope, &reads[i], started, clock); reads[i].failure == "" {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if i < first {
				first = i
				for _, behind := range cancels[i+1:] {
					behind()
				}
			}
		})
	}
	wg.Wait()
	if first < len(reads) {
		return reads[first].failure
	}
	return ""
}

// readOptionExitLine makes one read, judges its receipt as it arrives and
// returns the failure code, or "" for evidence the measurement can use.
func readOptionExitLine(ctx context.Context, src optionExitEvidenceSource, scope optionExitBookScope, read *optionExitRead, started time.Time, clock func() time.Time) string {
	var err error
	switch {
	case read.currency != "":
		read.fx, err = src.fx(ctx, read.currency, scope.BaseCurrency)
		fx := read.fx
		if err != nil || fx.ContractCurrency != read.currency || fx.BaseCurrency != scope.BaseCurrency || !positiveFinite(fx.BasePerContract) {
			return "currency_data_unavailable"
		}
		if read.currency == scope.BaseCurrency {
			if fx.Source != orderFXSourceIdentity || fx.BasePerContract != 1 {
				return "currency_data_unavailable"
			}
		} else if fx.Source != orderFXSourceExactSessionQuote || !rpc.IsLiveDataType(fx.DataType) || fx.EvidenceAt.Before(started) || fx.EvidenceAt.After(clock()) {
			return "currency_data_unavailable"
		}
	case read.contract.SecType == "OPT":
		read.model, err = src.option(ctx, read.contract)
		if err != nil || !optionexit.ModelValid(read.model, read.contract, started, clock()) || read.model.SessionEpoch != scope.SessionEpoch {
			return "exact_model_unavailable"
		}
	default:
		read.quote, err = src.quote(ctx, read.contract)
		q := read.quote
		if err != nil || !optionexit.LiveQuote(q) || q.PriceAt.Before(started) || q.PriceAt.After(clock()) || !exitQuoteInSession(read.contract, q) {
			return "portfolio_price_unavailable"
		}
	}
	return ""
}

func collectOptionExitEvidence(ctx context.Context, src optionExitEvidenceSource, pos *rpc.PositionsResult, pol risk.RulebookPolicy, now time.Time, clock func() time.Time) optionexit.Evidence {
	out := optionexit.Evidence{Failure: "portfolio_scope_invalid"}
	fail := func(reason string) optionexit.Evidence {
		return optionexit.Evidence{Failure: reason, Scope: out.Scope, Generation: out.Generation}
	}
	if src == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, optionexit.EvidenceBudget)
	defer cancel()
	scope, err := src.capture(ctx)
	if err != nil {
		if failure, ok := err.(optionExitScopeError); ok && optionexit.ScopeFailureMessage(string(failure)) != "" {
			out.Failure = string(failure)
		}
		return out
	}
	if failure := optionExitScopeFailure(scope, pos, clock()); failure != "" {
		return fail(failure)
	}
	out.Scope, out.Generation = optionExitScopeHash(scope), scope.Generation
	out.TerminalFingerprint = optionExitEvidenceHash(scope.Terminal)
	out.Current = func() bool { return src.current(scope) }
	// Prove known route support even when collection is deferred. Missing FX
	// identity or an unsupported currency is a blocker, not normal waiting.
	for _, row := range append(slices.Clone(pos.Stocks), pos.Options...) {
		if row.Quantity == 0 {
			continue
		}
		if row.Currency != scope.BaseCurrency {
			if _, _, err := fxrates.ReadPair(row.Currency, scope.BaseCurrency); err != nil {
				return fail("currency_data_unavailable")
			}
		}
	}
	session, sessionErr := marketcal.NewWithClock(clock).SessionAt(marketcal.MarketUSOptions, now)
	if sessionErr != nil || session.State == marketcal.StateUnknown {
		return fail("session_unknown")
	}
	if !session.IsOpen {
		out.Closed = src.current(scope)
		if out.Closed {
			out.Failure = "session_closed"
		}
		return out
	}
	reads := optionExitReads(scope, append(slices.Clone(pos.Stocks), pos.Options...))
	started := clock()
	if failure := readOptionExitBook(ctx, src, scope, reads, started, clock); failure != "" {
		return fail(failure)
	}
	// Assembled in book order, whichever read finished first: the fingerprint
	// hashes these lists.
	measured := &rpc.PositionsResult{}
	var receipts []*ibkr.OptionRiskMeasurement
	var quotes []rpc.OrderQuoteSnapshot
	underlyings := make(map[int]float64)
	fxs := make(map[string]orderNotionalAuthority)
	for _, read := range reads {
		row := read.row
		switch {
		case read.currency != "":
			fxs[read.currency] = read.fx
		case read.contract.SecType == "OPT":
			row.FXRate = new(fxs[row.Currency].BasePerContract)
			row.Delta, row.Underlying = cloneFloat64Ptr(read.model.Delta), cloneFloat64Ptr(read.model.Underlying)
			underlyings[row.ConID] = *read.model.Underlying
			receipts = append(receipts, read.model)
			measured.Options = append(measured.Options, row)
		default:
			row.FXRate = new(fxs[row.Currency].BasePerContract)
			row.Mark, row.Stale = (*read.quote.Bid+*read.quote.Ask)/2, false
			quotes = append(quotes, read.quote)
			measured.Stocks = append(measured.Stocks, row)
		}
	}
	completed := clock()
	if ctx.Err() != nil || completed.Sub(started) > optionexit.EvidenceBudget || !marketcal.USOptionsOpen(completed) || !src.current(scope) {
		return fail("portfolio_scope_invalid")
	}
	holdings.FillBaseValues(measured.Stocks, scope.BaseCurrency)
	holdings.FillBaseValues(measured.Options, scope.BaseCurrency)
	measured.ByUnderlying = holdings.GroupByUnderlying(measured.Stocks, measured.Options, scope.BaseCurrency, nil)
	classified, ok := risk.ClassifyCompleteIndexPutRoles(risk.RuleInputs{BaseCurrency: scope.BaseCurrency, Positions: risk.SourceState{Healthy: true}, Names: rulefacts.Names(measured, pol, scope.BaseCurrency)}, pol)
	if !ok {
		return fail("portfolio_scope_invalid")
	}
	out.Roles = make(map[int]string)
	for ni, group := range measured.ByUnderlying {
		for li, row := range group.Options {
			out.Roles[row.ConID] = classified.Names[ni].Legs[li].IndexPutRole
		}
	}
	// Every model, price and non-identity FX receipt is checked against this
	// request boundary. Expire from the boundary, not completion: a slow
	// collection must not grant its oldest observation another full lifetime.
	out.AsOf = started
	out.Failure = ""
	out.Underlyings = underlyings
	out.Fingerprint = optionExitEvidenceHash(struct {
		Scope  string
		Models []*ibkr.OptionRiskMeasurement
		Quotes []rpc.OrderQuoteSnapshot
		FX     map[string]orderNotionalAuthority
	}{out.Scope, receipts, quotes, fxs})
	return out
}

func (e *proposalEngine) optionExitEvidence(ctx context.Context, pos *rpc.PositionsResult, now time.Time) optionexit.Evidence {
	if e == nil || e.server == nil {
		return optionexit.Evidence{}
	}
	src := e.optionExitSource
	if src == nil {
		a, err := e.server.captureOrderPreviewBrokerAuthority()
		if err != nil || a == nil {
			return optionexit.Evidence{Failure: "broker_session_unavailable"}
		}
		src = optionExitBrokerSource{server: e.server, authority: a}
	}
	out := collectOptionExitEvidence(ctx, src, pos, e.rulebookPolicy(), now, e.clock)
	e.mu.Lock()
	defer e.mu.Unlock()
	// Closing the exchange does not resolve a known data/permission failure
	// from the same scope. Only a successful live read clears that failure.
	previous := e.lastOptionExitEvidence
	if out.Closed && out.Scope != "" && out.Scope == previous.Scope {
		switch previous.Failure {
		case "exact_model_unavailable", "currency_data_unavailable", "portfolio_price_unavailable":
			out.Closed, out.Failure = false, previous.Failure
		}
	}
	e.lastOptionExitEvidence = out
	return out
}

func sameOptionExitContract(a, b rpc.ContractParams) bool {
	return a.ConID > 0 && a.ConID == b.ConID && a.Symbol == b.Symbol && a.SecType == b.SecType && a.Expiry == b.Expiry &&
		a.Strike == b.Strike && a.Right == b.Right && a.Multiplier == b.Multiplier && a.Currency == b.Currency &&
		a.LocalSymbol == b.LocalSymbol && a.TradingClass == b.TradingClass && a.Exchange == b.Exchange
}

func (e *proposalEngine) optionExitPreviouslyProtection(conID int) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.snapshot.Proposals {
		if p.Contract.ConID == conID && p.OptionExit != nil && p.OptionExit.EconomicRole == risk.IndexPutRoleProtection {
			return true
		}
	}
	return false
}

// revalidateOptionExitEconomics runs after the ordinary preview/WhatIf. A
// fresh complete book must retain the reviewed scope and directional role.
// The resulting signed token binds that scope through admission and the
// existing structural portfolio wire guard; no token grants write authority.
func (e *proposalEngine) revalidateOptionExitEconomics(ctx context.Context, prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	return e.checkOptionExitEconomics(ctx, prop, preview, true)
}

// optionExitPurposeStandsAtPreview reports whether the purpose that produced
// an exit row of a hedge-listed put still stands, by the rule that produced it
// (optionexit.Purpose): the owner's current declaration for the contract, or
// the standing index-put default, under which the measured whole-book role
// decides and the caller requires it to read directional on fresh complete
// evidence, as the design's rule says. The preview once asked for a
// declaration the row never needed, so a put measured as directional got an
// exit card whose preview was always refused. An expired or future
// declaration still stops the exit, as it stops the row, and a contract no
// longer held admits nothing.
func optionExitPurposeStandsAtPreview(cfg policyfiles.TrailOption, conID int, pos *rpc.PositionsResult, legs map[int]bool, ambiguous map[string]bool, pol risk.RulebookPolicy, now time.Time) bool {
	if pos == nil || conID <= 0 {
		return false
	}
	for _, row := range pos.Options {
		if row.ConID != conID {
			continue
		}
		switch optionexit.Purpose(cfg, row, pos, legs, ambiguous, pol, now) {
		case "directional":
			return true
		case "protection":
			return cfg.DefaultIndexPutsProtection && pol.IsHedgeSymbol(row.Symbol)
		}
		return false
	}
	return false
}

// checkOptionExitEconomics only binds a fresh proof while creating a preview.
// A prepared submission must keep its original token, evidence and expiry.
func (e *proposalEngine) checkOptionExitEconomics(ctx context.Context, prop rpc.TradeProposal, preview *rpc.OrderPreviewResult, bindPreview bool) []rpc.TradingBlocker {
	reduction := prop.Bucket == rpc.TradeProposalBucketBudgetReduction || prop.Bucket == rpc.TradeProposalBucketMandateReduction
	if (prop.OptionExit == nil && !reduction) || !e.rulebookPolicy().IsHedgeSymbol(prop.Symbol) || prop.Contract.Right != "P" {
		return nil
	}
	blocked := func() []rpc.TradingBlocker {
		return []rpc.TradingBlocker{{Code: "option_exit_economic_evidence_changed", Message: "current exact-contract portfolio evidence no longer confirms this directional exit", Action: "Refresh proposals from a complete live portfolio and preview again."}}
	}
	if e.server == nil || e.server.orders.orderTokens == nil || preview == nil || (!reduction && prop.OptionExit.EconomicEvidence == nil) {
		return blocked()
	}
	pos, err := e.server.handlePositionsList(ctx, &rpc.Request{})
	if err != nil {
		return blocked()
	}
	pos = e.server.analysisPositions(pos, e.clock())
	policy, status := e.server.policies.protectionPolicies.Active()
	legs, ambiguous := optionexit.StrategyScope(pos, optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options), e.clock())
	if (!reduction && !optionExitPurposeStandsAtPreview(policy.Buckets.TrailingStop.Options, prop.Contract.ConID, pos, legs, ambiguous, e.rulebookPolicy(), e.clock())) ||
		status.Fingerprint != prop.PolicyFingerprint || len(status.Blockers) > 0 || legs[prop.Contract.ConID] || ambiguous[prop.Symbol] {
		return blocked()
	}
	evidence := e.optionExitEvidence(ctx, pos, e.clock())
	if (!reduction && evidence.Scope != prop.OptionExit.EconomicEvidence.Scope) || evidence.Scope == "" || evidence.Fingerprint == "" || evidence.Roles[prop.Contract.ConID] != risk.IndexPutRoleDirectional || evidence.Closed {
		return blocked()
	}
	payload, err := e.server.orders.orderTokens.verify(preview.PreviewToken)
	if err != nil || payload.PortfolioGeneration != evidence.Generation || payload.Draft.Contract != preview.Draft.Contract {
		return blocked()
	}
	if !bindPreview {
		if err := validatePreparedOptionExitEvidence(payload.OptionExitEconomics, evidence, e.clock()); err != nil {
			return blocked()
		}
		return nil
	}
	proof := &rpc.OptionExitEconomicEvidence{Scope: evidence.Scope, Fingerprint: evidence.Fingerprint, AsOf: evidence.AsOf, PortfolioGeneration: evidence.Generation}
	proof.TerminalFingerprint = evidence.TerminalFingerprint
	if validateOptionExitTokenEvidence(proof, evidence.Scope, payload.PortfolioGeneration, e.clock()) != nil {
		return blocked()
	}
	payload.OptionExitEconomics = proof
	if expires := proof.AsOf.Add(optionexit.EvidenceBudget); expires.Before(payload.ExpiresAt) {
		payload.ExpiresAt = expires
	}
	if _, currentControlGeneration := e.server.effectiveTradingControlSnapshot(); currentControlGeneration != payload.TradingControlGeneration {
		return []rpc.TradingBlocker{{Code: tradingControlsChangedBlockerCode, Message: "trading controls changed during preview; refresh and retry"}}
	}
	token, id, expires, err := e.server.orders.orderTokens.mint(payload)
	if err != nil {
		return blocked()
	}
	preview.PreviewToken, preview.PreviewTokenID, preview.PreviewTokenExpiresAt = token, id, expires
	return nil
}

func validateOptionExitTokenEvidence(proof *rpc.OptionExitEconomicEvidence, scope string, generation uint64, now time.Time) error {
	if proof == nil || proof.Scope == "" || proof.Fingerprint == "" || proof.Scope != scope || proof.PortfolioGeneration == 0 || proof.PortfolioGeneration != generation ||
		proof.AsOf.IsZero() || proof.AsOf.After(now) || !now.Before(proof.AsOf.Add(optionexit.EvidenceBudget)) {
		return fmt.Errorf("%w: option economic-role scope or freshness changed; refresh and preview again", ErrTradingDisabled)
	}
	return nil
}

// A new market read may confirm the original evidence, but cannot renew it.
func validatePreparedOptionExitEvidence(proof *rpc.OptionExitEconomicEvidence, current optionexit.Evidence, now time.Time) error {
	if err := validateOptionExitTokenEvidence(proof, current.Scope, current.Generation, now); err != nil {
		return err
	}
	if proof.TerminalFingerprint != current.TerminalFingerprint {
		return fmt.Errorf("%w: terminal exposure authority changed", ErrTradingDisabled)
	}
	return nil
}
