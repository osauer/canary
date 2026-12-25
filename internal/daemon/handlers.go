// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/fxledger"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/positionrows"
	"github.com/osauer/canary/v5/internal/daemon/quotecache"
	"github.com/osauer/canary/v5/internal/daemon/quoterow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	positionstrategy "github.com/osauer/canary/v5/internal/strategy"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// handlePositionsList fetches positions and applies the optional symbol/type filter.
func (s *Server) handlePositionsList(ctx context.Context, req *rpc.Request) (*rpc.PositionsResult, error) {
	return s.handlePositionsListCaptured(ctx, req, nil)
}

func (s *Server) handlePositionsListCaptured(ctx context.Context, req *rpc.Request, portfolioHealth *ibkrlib.PortfolioStreamHealth) (*rpc.PositionsResult, error) {
	return s.handlePositionsListCapturedForScope(ctx, req, portfolioHealth, s.currentBrokerStateScope())
}

// handlePositionsListCapturedForScope reads, enriches and values the book for
// one broker scope. The caller's portfolioHealth receives the stream health the
// rows were read under.
func (s *Server) handlePositionsListCapturedForScope(ctx context.Context, req *rpc.Request, portfolioHealth *ibkrlib.PortfolioStreamHealth, expectedScope stateio.BrokerScope) (healthResult *rpc.PositionsResult, healthErr error) {
	var p rpc.PositionsListParams
	if err := decodeFor(api.PositionsList, req.Params, &p); err != nil {
		return nil, err
	}
	if s.opendBroker.opend != nil {
		return s.opendPositions(ctx, p, portfolioHealth, expectedScope)
	}
	c := s.gatewayConnector()
	a := s.adapterFor(c)
	var healthBinding ibkrlib.ConnectorSessionBinding
	if c != nil {
		healthBinding, _ = c.CaptureSession()
	}
	defer func() {
		if healthErr == nil {
			markPortfolioHold(healthResult, c, s.testSeams.portfolioHoldFn)
			s.observeAccountRPC(healthResult, sessionOf(a), a.BindingFor(healthBinding))
		}
	}()

	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	session, sessionOK := c.CaptureSession()
	positions, receipt, err := a.Positions()
	if err != nil {
		return nil, err
	}
	// The daemon classifies the receipt on the client's own type, which the
	// seam's PositionsHealth mirrors field for field.
	health := brokerIBKR.StreamHealth(receipt)
	if !brokerScopeConcrete(expectedScope) {
		if portfolioHealth != nil {
			*portfolioHealth = health
		}
		return newPositionsResult(expectedScope, health, time.Now().UTC()), nil
	}
	if !positionsMatchBrokerScope(positions, expectedScope) {
		health.ScopeConflictAt = time.Now().UTC()
		if portfolioHealth != nil {
			*portfolioHealth = health
		}
		return newPositionsResult(expectedScope, health, time.Now().UTC()), nil
	}
	if portfolioHealth != nil {
		*portfolioHealth = health
	}
	res := newPositionsResult(expectedScope, health, time.Now().UTC())
	wantSym := normSym(p.Symbol)
	wantType := strings.ToLower(strings.TrimSpace(p.Type))

	conIDByPositionKey := appendPositionViews(res, positions, wantSym, wantType)

	// Reviewed terminal evidence settles a cancelled stock before any probe.
	reviewedTerminal := s.markReviewedTerminalStocks(res.Stocks, time.Now())
	// Only an unfiltered, completed stock read is the whole held set; a
	// filtered or partial read would wrongly lift other names.
	if wantSym == "" && wantType != "opt" && !health.InitialCompletedAt.IsZero() {
		s.publishReviewedTerminalHoldings(c, reviewedTerminal)
	}
	// Pre-warm held-stock quotes before deriving daily change.
	s.prewarmStockQuoteSummaries(ctx, c, res.Stocks)
	positionrows.FlagZeroValueStocks(res.Stocks)
	s.fillDailyChange(res.Stocks)
	// Options reuse their underlying's cached previous close as context;
	// a name held only through options reads its own.
	s.prewarmOptionUnderlyingCloses(ctx, c, res.Stocks, res.Options)
	s.fillOptionUnderlyingPrevClose(res.Options)
	// Briefly subscribe to each option leg to harvest model Greeks.
	s.prewarmOptionGreeks(ctx, c, res.Options)
	s.fillOptionGreeks(c, res.Options)
	// Before the open and after the close, value each option at its stock's
	// price then; needs the volatility the Greeks read filled.
	s.fillOptionValueAtStock(res.Stocks, res.Options, time.Now())
	// Compute option day change after previous-close enrichment.
	positionrows.FillOptionDayChange(res.Options)

	baseCcy, netLiquidationBase, ledger := s.positionsBaseValuation(ctx, c, a, res, expectedScope.Account)
	positionrows.FillFXRates(res.Stocks, ledger, baseCcy)
	positionrows.FillFXRates(res.Options, ledger, baseCcy)

	// Daily P&L: kick off reqPnLSingle subscriptions (idempotent — the
	// connector cache shorts repeated calls) and fill view.DailyPnL from
	// whatever the connector has cached so far. First call after daemon
	// startup pre-warms; subsequent calls within a few seconds read fresh
	// values. Nil pointer means "no frame yet" / "no entitlement" /
	// "DBL_MAX sentinel" — never zero-substituted.
	s.fillDailyPnL(c, res.Stocks, conIDByPositionKey, expectedScope.Account, baseCcy)
	s.fillDailyPnL(c, res.Options, conIDByPositionKey, expectedScope.Account, baseCcy)
	positionrows.FillBaseValues(res.Stocks, baseCcy)
	positionrows.FillBaseValues(res.Options, baseCcy)
	positionrows.FlagClosedOptionSession(res.Options, res.AsOf)
	positionrows.FlagOptionMarkOutsideBidAsk(res.Options)

	res.ByUnderlying = positionrows.GroupByUnderlying(res.Stocks, res.Options, baseCcy, netLiquidationBase)
	res.Strategies, res.StrategyIssues = positionstrategy.InferStrategies(res.Stocks, res.Options)
	res.Strategies, res.StrategyIssues = s.reconcileJournaledStrategyGroups(res.Stocks, res.Options, res.Strategies, res.StrategyIssues)
	res.Portfolio = positionrows.Totals(res.Stocks, res.Options, baseCcy)
	positionrows.AddBaseContext(res.Portfolio, res.ByUnderlying, baseCcy, netLiquidationBase)
	positionrows.AddFXSensitivity(res.Portfolio, ledger, baseCcy)
	s.attachProtectionCoverage(ctx, res, wantSym, wantType, health)
	// BOND rows stay in Stocks for every valuation; the bonds section
	// classifies them (bond_directory.go).
	res.Bonds = s.classifyBondPositions(ctx, res.Stocks, time.Now())
	res.BondRisk = s.measureBondPositions(ctx, res.Bonds, res.Stocks, netLiquidationBase, baseCcy, time.Now())
	completedAt := time.Now().UTC()
	res.Authority = positionsResultDataAuthority(expectedScope, health, completedAt)
	res.Authority.PortfolioComplete = wantSym == "" && wantType == "" && currentPortfolioAuthority(res.Authority)
	authorityScope := expectedScope
	if !s.bindPositionsSession(ctx, c, session, sessionOK, res, expectedScope) {
		authorityScope = stateio.BrokerScope{}
	}
	res.AsOf = positionsResultAuthorityAsOf(authorityScope, health, completedAt)
	return res, nil
}

// appendPositionViews adds the positions the filter keeps to the result, each
// leg type sorted, and returns the contract ids by position key: they stay
// beside the display rows so the daily-P&L lookup is exact.
func appendPositionViews(res *rpc.PositionsResult, positions []broker.Position, wantSym, wantType string) map[string]int {
	conIDByPositionKey := map[string]int{}

	for _, pos := range positions {
		in := pos.Instrument
		isOpt := in.SecType == "OPT"
		if wantType == "stk" && isOpt {
			continue
		}
		if wantType == "opt" && !isOpt {
			continue
		}
		sym := in.Symbol
		if wantSym != "" && wantSym != strings.ToUpper(sym) {
			continue
		}
		multiplier := positionViewMultiplier(in.SecType, in.Multiplier)
		conID, _ := in.IDInt()
		view := rpc.PositionView{
			Symbol:        sym,
			SecType:       positionSecType(in.SecType),
			ConID:         conID,
			Exchange:      in.Venue,
			PrimaryExch:   in.Primary,
			Currency:      in.Currency,
			LocalSymbol:   in.LocalSymbol,
			TradingClass:  in.TradingClass,
			Quantity:      pos.Quantity,
			Multiplier:    multiplier,
			AvgCost:       pos.AverageCost,
			Mark:          pos.MarketPrice,
			ValuationMark: pos.MarketPrice,
			// Use broker market value; price × quantity is wrong for bonds.
			MarketValue:   pos.MarketValue,
			UnrealizedPnL: pos.UnrealizedPnL,
			RealizedPnL:   pos.RealizedPnL,
		}
		if isOpt {
			view.Expiry = in.Expiry
			view.Right = in.Right
			view.Strike = in.Strike
			res.Options = append(res.Options, view)
		} else {
			if in.SecType == "FUT" {
				// A future's month names the contract (the hedge's roll
				// reads it); a stock has none.
				view.Expiry = in.Expiry
			}
			res.Stocks = append(res.Stocks, view)
		}
		if conID > 0 {
			conIDByPositionKey[positionViewKey(view)] = conID
		}
	}
	slices.SortStableFunc(res.Stocks, func(a, b rpc.PositionView) int { return cmp.Compare(a.Symbol, b.Symbol) })
	slices.SortStableFunc(res.Options, func(a, b rpc.PositionView) int {
		if c := cmp.Compare(a.Symbol, b.Symbol); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Expiry, b.Expiry); c != 0 {
			return c
		}
		return cmp.Compare(a.Strike, b.Strike)
	})
	return conIDByPositionKey
}

// positionsBaseValuation returns the account's base currency, its net
// liquidation value and the exchange rates the rows are valued with; each
// stays empty when neither the cache nor one bounded refresh has it. It
// prefers the per-currency snapshot the daemon's reqAccountUpdates
// subscription maintains, and refreshes the account once when that cache lacks
// the base currency, the net liquidation value or a held currency's rate.
func (s *Server) positionsBaseValuation(ctx context.Context, c *ibkrlib.Connector, a *brokerIBKR.Adapter, res *rpc.PositionsResult, account string) (string, *float64, map[string]broker.CurrencyLedger) {
	baseCcy := ""
	var netLiquidationBase *float64
	ledger := brokerIBKR.Ledger(c.CurrencyLedgerSnapshot())
	if cachedAccount := c.CachedAccountSummary(); cachedAccount != nil &&
		strings.EqualFold(strings.TrimSpace(cachedAccount.AccountID), strings.TrimSpace(account)) {
		if cachedAccount.BaseCurrencyProvenance.Proven() {
			baseCcy = normCcy(cachedAccount.BaseCurrency)
		}
		if baseCcy != "" {
			netLiquidationBase = cachedAccount.NetLiquidation
			ledger = fxledger.Merge(brokerIBKR.Ledger(cachedAccount.CurrencyLedger), ledger)
		}
	}
	ledger = s.repairCurrencyLedgerFXRatesCached(ctx, c, ledger, baseCcy)
	missing := fxledger.MissingRates(res.Stocks, res.Options, ledger, baseCcy)
	if baseCcy == "" || netLiquidationBase == nil || len(missing) > 0 {
		// Reuse the shared account-snapshot flight across position polls.
		refreshCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		snapshot, err := s.readAccountSnapshot(refreshCtx, a)
		cancel()
		if raw := snapshot.raw; err == nil && raw != nil {
			if baseCcy == "" && raw.BaseCurrencyProvenance.Proven() {
				baseCcy = normCcy(raw.BaseCurrency)
			}
			if netLiquidationBase == nil && baseCcy != "" {
				netLiquidationBase = raw.NetLiquidation
			}
			if baseCcy != "" {
				freshLedger := s.repairCurrencyLedgerFXRatesCached(ctx, c, raw.CurrencyLedger, baseCcy)
				ledger = fxledger.Merge(freshLedger, ledger)
			}
		} else {
			s.logger.Debugf("positions FX ledger refresh failed for %v: %v", missing, err)
		}
	}
	return baseCcy, netLiquidationBase, ledger
}

// bindPositionsSession binds a current read to its broker session and adds the
// lending annotations. It reports false, with the authority withdrawn, when
// the session or the broker scope changed since the rows were read, before or
// during the annotation.
func (s *Server) bindPositionsSession(ctx context.Context, c *ibkrlib.Connector, session ibkrlib.ConnectorSessionBinding, sessionOK bool, res *rpc.PositionsResult, scope stateio.BrokerScope) bool {
	if !sessionOK || !c.SessionCurrent(session) || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		withdrawPositionsAuthority(res)
		return false
	}
	if !currentPortfolioAuthority(res.Authority) {
		return true
	}
	res.Authority.BrokerReadSession = s.cashSweepReadSession(c, session)
	s.attachLendingAnnotations(ctx, res, scope)
	if !c.SessionCurrent(session) || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		withdrawPositionsAuthority(res)
		res.Authority.BrokerReadSession = rpc.BrokerReadSession{}
		for i := range res.Stocks {
			res.Stocks[i].Lending = nil
		}
		for i := range res.ByUnderlying {
			if res.ByUnderlying[i].Stock != nil {
				res.ByUnderlying[i].Stock.Lending = nil
			}
		}
		return false
	}
	return true
}

// withdrawPositionsAuthority marks the read as belonging to a session that is
// no longer current.
func withdrawPositionsAuthority(res *rpc.PositionsResult) {
	res.Authority.Availability = rpc.AccountDataUnavailable
	res.Authority.Freshness = rpc.AccountDataFreshnessUnknown
	res.Authority.Reason = rpc.AccountDataReasonSessionChanged
}

// markPortfolioHold stamps an unavailable positions read with the start of a
// held book, so a reader can say how long the book has been held.
func markPortfolioHold(res *rpc.PositionsResult, c *ibkrlib.Connector, holdFn func(*ibkrlib.Connector) (ibkrlib.PortfolioHold, bool)) {
	if res == nil || res.Authority == nil || res.Authority.Availability != rpc.AccountDataUnavailable || c == nil {
		return
	}
	if holdFn == nil {
		holdFn = (*ibkrlib.Connector).PortfolioHold
	}
	if hold, held := holdFn(c); held {
		res.Authority.HeldSince = hold.Since.UTC()
	}
}

func newPositionsResult(scope stateio.BrokerScope, health ibkrlib.PortfolioStreamHealth, completedAt time.Time) *rpc.PositionsResult {
	result := &rpc.PositionsResult{
		Stocks: []rpc.PositionView{}, Options: []rpc.PositionView{},
		Authority: positionsResultDataAuthority(scope, health, completedAt.UTC()),
	}
	if stateio.BrokerScopeAccountConcrete(scope.Account) {
		result.AccountID = strings.TrimSpace(scope.Account)
	}
	result.AsOf = positionsResultAuthorityAsOf(scope, health, completedAt.UTC())
	return result
}

func positionsResultDataAuthority(scope stateio.BrokerScope, health ibkrlib.PortfolioStreamHealth, completedAt time.Time) *rpc.AccountDataAuthority {
	status, arm := classifyPortfolioStreamHealthArm(scope, health, completedAt.UTC())
	authority := &rpc.AccountDataAuthority{
		Scope:  accountDataScope(scope),
		Source: rpc.AccountDataSourcePortfolioStream,
		AsOf:   portfolioStreamEvidenceAsOf(health),
	}
	switch status {
	case alertshadow.OrderIntegrityHealthCurrent:
		authority.Availability = rpc.AccountDataAvailable
		authority.Freshness = rpc.AccountDataFreshnessCurrent
	case alertshadow.OrderIntegrityHealthStale:
		authority.Availability = rpc.AccountDataUnavailable
		authority.Freshness = rpc.AccountDataFreshnessStale
	default:
		authority.Availability = rpc.AccountDataUnavailable
		authority.Freshness = rpc.AccountDataFreshnessUnknown
	}
	authority.Reason = positionsAccountDataReason(arm)
	return authority
}

func accountDataScope(scope stateio.BrokerScope) rpc.AccountDataScope {
	out := rpc.AccountDataScope{Broker: scope.BrokerField(), AccountMode: scope.Mode}
	if stateio.BrokerScopeAccountConcrete(scope.Account) {
		out.AccountID = strings.TrimSpace(scope.Account)
	}
	return out
}

func positionsAccountDataReason(arm string) rpc.AccountDataReason {
	switch arm {
	case "":
		return ""
	case "stream_scope_conflict_latched":
		return rpc.AccountDataReasonScopeConflict
	case "stream_invalid_payload":
		return rpc.AccountDataReasonInvalidPayload
	case "daemon_scope_not_concrete":
		return rpc.AccountDataReasonScopeUnresolved
	case "stream_account_unbound":
		return rpc.AccountDataReasonAccountUnbound
	case "stream_account_mismatch":
		return rpc.AccountDataReasonAccountMismatch
	case "initial_download_incomplete", "download_short_of_gross_position_value":
		return rpc.AccountDataReasonUnprimed
	case "evidence_time_in_future":
		return rpc.AccountDataReasonClockInvalid
	case "receipt_stale":
		return rpc.AccountDataReasonReceiptStale
	default:
		return rpc.AccountDataReasonInvalidPayload
	}
}

// positionsResultAuthorityAsOf stamps only a complete, current, account-scoped
// portfolio projection. Cached rows remain useful context when the stream is
// unprimed or stale, but a zero timestamp makes that uncertainty explicit to
// Stress and every other consumer instead of laundering the handler time into
// a fresh empty-book receipt.
func positionsResultAuthorityAsOf(scope stateio.BrokerScope, health ibkrlib.PortfolioStreamHealth, completedAt time.Time) time.Time {
	if classifyPortfolioStreamHealth(scope, health, completedAt.UTC()) != alertshadow.OrderIntegrityHealthCurrent {
		return time.Time{}
	}
	return portfolioStreamEvidenceAsOf(health)
}

// positionStockQuoteBudget is the per-symbol wait for enriching held stock
// positions with the same quote summary fields watchlist/quote render.
// Short by design: positions already have portfolio marks, so this path is
// opportunistic context, not the source of truth for holdings.
const positionStockQuoteBudget = 1500 * time.Millisecond

// prewarmStockQuoteSummaries dispatches brief refcounted market-data holds
// for held stock rows and copies quote-context fields onto the position
// views. It also writes the latest completed regular-session close into the
// existing cache so fillDailyChange and option-underlying context reuse the
// same value.
func (s *Server) prewarmStockQuoteSummaries(ctx context.Context, c *ibkrlib.Connector, stocks []rpc.PositionView) {
	if c == nil || len(stocks) == 0 {
		return
	}
	type job struct {
		index    int
		contract rpc.ContractParams
	}
	jobs := make([]job, 0, len(stocks))
	seen := map[string]bool{}
	for i := range stocks {
		// The non-option slice carries every secType that is not OPT — bonds,
		// bills, funds, futures, cash. They share the slice, not the
		// semantics: probing one as STK on its bare symbol returns the
		// same-ticker equity, and a treasury symbolled "T" would be decorated
		// with, and day-changed against, AT&T. Those rows keep the broker's
		// own mark and no quote context.
		if !positionQuotesAsStock(stocks[i]) || !rpc.ExpectsMarketData(stocks[i]) {
			continue
		}
		sym := normSym(stocks[i].Symbol)
		key := prevCloseContractKey(rpc.ContractParams{Symbol: sym, SecType: "STK", Currency: stocks[i].Currency})
		if key == "" || seen[key] {
			continue
		}
		// Zero-value rows are probed too: the probe is the evidence that
		// either disproves inactivity (live quote) or reaches the broker's
		// terminal verdict; the connector's inactive marks keep repeat
		// probes of genuinely dead names cheap.
		seen[key] = true
		jobs = append(jobs, job{
			index: i,
			contract: rpc.ContractParams{
				Symbol:   sym,
				SecType:  "STK",
				Exchange: stocks[i].Exchange,
				Currency: stocks[i].Currency,
			},
		})
	}
	ibkrpoll.RunBounded(jobs, positionsPrewarmWorkers, func(j job) {
		if ctx.Err() != nil {
			return
		}
		q, ok, terminal := s.snapshotHeldStockQuote(ctx, c, j.contract, positionStockQuoteBudget)
		if terminal {
			p := &stocks[j.index]
			p.QuoteExpectation = rpc.QuoteExpectationNone
			p.QuoteExpectationReason = rpc.QuoteExpectationReasonTerminal
		}
		if !ok {
			if s.marketCaches.prevCloses != nil {
				s.marketCaches.prevCloses.Put(prevCloseContractKey(j.contract), quotecache.PrevClose{}, time.Now())
			}
			return
		}
		closeAnchor := q.RegularClose
		if closeAnchor == nil {
			closeAnchor = q.PrevClose
		}
		if closeAnchor != nil && s.marketCaches.prevCloses != nil {
			s.marketCaches.prevCloses.Put(prevCloseContractKey(j.contract), quotecache.PrevClose{Value: *closeAnchor}, time.Now())
		}
		p := &stocks[j.index]
		p.DataType = q.DataType
		p.PriceSource = "portfolio_mark"
		p.RegularClose = q.RegularClose
		p.RegularCloseAt = q.RegularCloseAt
		p.PriorRegularClose = q.PriorRegularClose
		p.RegularChange = q.RegularChange
		p.RegularChangePct = q.RegularChangePct
		p.QuotePrice = q.QuotePrice
		p.QuotePriceSource = q.QuotePriceSource
		p.QuotePriceAt = q.QuotePriceAt
		p.TradeAt = q.TradeAt
		p.TradePhase = q.TradePhase
		p.QuotePriceAsOf = q.QuotePriceAsOf
		p.QuoteChange = q.QuoteChange
		p.QuoteChangePct = q.QuoteChangePct
		p.PrevClose = closeAnchor
		p.Bid = q.Bid
		p.Ask = q.Ask
		p.DayHigh = q.DayHigh
		p.DayLow = q.DayLow
		p.Week52High = q.Week52High
		p.Week52Low = q.Week52Low
		p.Volume = q.Volume
		p.AvgVolume = q.AvgVolume
		p.FeedType = q.FeedType
		p.SpreadPct = q.SpreadPct
		p.QuoteQuality = q.QuoteQuality
		p.Indicative = q.Indicative
		p.VolumePhase = q.VolumePhase
		p.Stale = q.Stale
		p.StaleReason = q.StaleReason
		p.WarningDetails = q.WarningDetails
		p.SessionContext = q.SessionContext
	})
}

// markReviewedTerminalStocks mints QuoteExpectationNone for held stocks whose
// exact ConID, symbol and STK type match a current reviewed terminal-evidence
// record. That record is the same authority analysisPositions and the rulebook
// use; an expired, conflicting or absent record leaves the row to be probed.
// It returns the matched stocks keyed by upper-case symbol, for the connector's
// reviewed terminal set; it is nil when nothing matched.
func (s *Server) markReviewedTerminalStocks(stocks []rpc.PositionView, now time.Time) (matched map[string]ibkrlib.ReviewedTerminalStock) {
	if s == nil || s.earningsState.earningsTerminal == nil {
		return nil
	}
	for i := range stocks {
		p := &stocks[i]
		match, found := s.earningsState.earningsTerminal.TerminalEarningsFor(risk.NameInput{
			Symbol:       p.Symbol,
			StockConID:   p.ConID,
			StockSecType: p.SecType,
		}, now)
		if found && match.Status == rpc.EarningsStatusTerminalNonReporting {
			p.QuoteExpectation = rpc.QuoteExpectationNone
			p.QuoteExpectationReason = rpc.QuoteExpectationReasonTerminal
			if p.ConID > 0 {
				if matched == nil {
					matched = make(map[string]ibkrlib.ReviewedTerminalStock, 1)
				}
				matched[strings.ToUpper(strings.TrimSpace(p.Symbol))] = ibkrlib.ReviewedTerminalStock{
					ConID:               p.ConID,
					Reason:              reviewedTerminalHoldingReason,
					ValidUntil:          match.Info.RevalidateAfter,
					EvidenceFingerprint: match.Info.AuthorityBinding,
				}
			}
		}
	}
	return matched
}

// snapshotHeldStockQuote probes one held stock for a quote summary.
// terminal reports the broker's own non-reporting verdict (the connector's
// guarded inactive mark, minted from confirmed "no security definition"
// answers). With reviewed terminal evidence (markReviewedTerminalStocks) it
// is the only evidence allowed to mint QuoteExpectationNone. A probe that
// merely times out or fails transiently is not terminal.
func (s *Server) snapshotHeldStockQuote(ctx context.Context, c *ibkrlib.Connector, contract rpc.ContractParams, timeout time.Duration) (q rpc.Quote, ok, terminal bool) {
	if s == nil || s.marketCaches.subs == nil {
		return rpc.Quote{}, false, false
	}
	routeContract, echoedContract, routedQuote, err := normaliseStockQuoteContract(contract)
	if err != nil {
		return rpc.Quote{}, false, false
	}
	sessionMarket, hasSessionMarket := quoterow.SessionMarket(echoedContract)
	sym := echoedContract.Symbol

	pollKey := sym
	var releaseSub func()
	if routedQuote {
		key, release, err := s.marketCaches.subs.HoldContract(ctx, routeContract)
		if err != nil {
			return rpc.Quote{}, false, errors.Is(err, ibkrlib.ErrSymbolInactive)
		}
		pollKey = key
		releaseSub = func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			release(cleanup)
		}
	} else {
		release, err := s.marketCaches.subs.Hold(ctx, sym)
		if err != nil {
			return rpc.Quote{}, false, errors.Is(err, ibkrlib.ErrSymbolInactive)
		}
		releaseSub = release
	}
	defer releaseSub()

	q = rpc.Quote{
		Symbol:   sym,
		Contract: echoedContract,
		IVStatus: "unavailable",
		AsOf:     time.Now(),
	}
	var seen bool
	var burst quoterow.Burst
	pollStarted := time.Now()
	_ = ibkrpoll.MarketData(ctx, c, pollKey, pollStarted.Add(timeout), func(d *ibkrlib.MarketData) bool {
		quoterow.FillTicks(&q, d)
		quoterow.LabelCurrency(&q, d)
		seen = true
		priced := q.Bid != nil || q.Ask != nil || q.Last != nil
		fallback := quoterow.FallbackReady(&q, pollStarted, timeout)
		if priced || fallback {
			q.DataType = quoterow.DataTypeName(d.FeedType, priced, fallback)
		}
		return burst.Settled(&q, d, time.Now(), timeout) || !priced && fallback
	})
	if !seen {
		return rpc.Quote{}, false, false
	}
	q.AsOf = time.Now()
	if market, ok := quoterow.BarsMarket(&q, sessionMarket, hasSessionMarket); ok {
		s.fillQuoteHistoricalFallback(ctx, c, &q, market, timeout)
	}
	if hasSessionMarket {
		s.attachQuoteSessionContext(&q, sessionMarket)
	}
	quoterow.Decorate(&q, sessionMarket)
	return q, true, false
}

// positionViewMultiplier normalises a raw wire multiplier to the per-row
// semantics PositionView reports. Stocks may carry 100 on the wire where the
// wire-shape contract is per-share, so that one case is coerced to 1. The
// coercion is STK-only because a future multiplier of 100 is meaningful.
func positionViewMultiplier(secType string, raw int) int {
	// Futures have no per-share default: missing contract terms stay unknown.
	if secType == "FUT" || secType == rpc.SecTypeFuture {
		return raw
	}
	multiplier := max(raw, 1)
	if secType == "STK" && multiplier == 100 {
		return 1
	}
	return multiplier
}

// positionSecType maps IBKR's raw SecType codes ("STK", "OPT", "FUT", "IND")
// to the canonical wire values carried on PositionView.SecType.
func positionSecType(raw string) string {
	switch raw {
	case "STK":
		return rpc.SecTypeStock
	case "OPT":
		return rpc.SecTypeOption
	case "FUT":
		return rpc.SecTypeFuture
	case "IND":
		return rpc.SecTypeIndex
	}
	return raw
}

// positionViewKey produces a stable identifier for a PositionView,
// pointer) without threading those fields through the wire shape. Two
// Every identity field participates and SecType namespaces the key.
func positionViewKey(v rpc.PositionView) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s|%.4f", v.SecType, v.Symbol, v.ConID, v.Expiry, v.Right, v.Strike)
}

// maxDailyPnLSubscriptions caps the per-positions-call fan-out of
// reqPnLSingle subscriptions. IBKR doesn't document a hard limit, but
// accounts above the cap receive per-position P&L only for the first rows.
const maxDailyPnLSubscriptions = 50

// fillDailyPnL reuses bounded reqPnLSingle subscriptions and projects their
// account-base amounts into both base and native position fields.
func (s *Server) fillDailyPnL(c *ibkrlib.Connector, rows []rpc.PositionView, conIDs map[string]int, account, baseCcy string) {
	if c == nil || len(rows) == 0 {
		return
	}
	if !stateio.BrokerScopeAccountConcrete(account) {
		account = ""
	}
	for i := range rows {
		view := &rows[i]
		conID, ok := conIDs[positionViewKey(*view)]
		if !ok || conID <= 0 {
			continue
		}
		if _, exists := c.PositionDailyPnL(conID); !exists && account != "" {
			if s.activeDailyPnLCount(c) >= maxDailyPnLSubscriptions {
				continue
			}
			if err := c.SubscribePositionDailyPnL(account, conID); err != nil {
				continue
			}
		}
		if snap, exists := c.PositionDailyPnL(conID); exists {
			fillPositionDailyPnL(view, snap.DailyPnL, baseCcy)
		}
	}
}

// reqPnLSingle is account-base money. Retain that amount independently of
// whether a native-currency conversion is available, without applying FX twice.
func fillPositionDailyPnL(view *rpc.PositionView, amount *float64, baseCcy string) {
	view.DailyPnL, view.DailyPnLBase = nil, nil
	if amount == nil || normCcy(baseCcy) == "" {
		return
	}
	view.DailyPnLBase = displayNumber(*amount)
	if rate, ok := bookdelta.BaseRate(*view, baseCcy); ok {
		view.DailyPnL = nativePositionPnL(amount, rate)
	}
}

func nativePositionPnL(amount *float64, basePerCurrency float64) *float64 {
	if amount == nil || displayNumber(*amount) == nil || basePerCurrency <= 0 || displayNumber(basePerCurrency) == nil {
		return nil
	}
	return displayNumber(*amount / basePerCurrency)
}

// activeDailyPnLCount is a thin probe of how many per-conId PnL
// subscriptions the connector currently holds. Exposed via the
// connector's cache; the daemon uses it to honor maxDailyPnLSubscriptions
// without reaching into pkg/ibkr internals.
func (s *Server) activeDailyPnLCount(c *ibkrlib.Connector) int {
	return c.ActiveDailyPnLSubscriptions()
}
