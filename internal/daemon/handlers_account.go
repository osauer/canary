// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// dailyPnLStaleGrace is how old the account daily-P&L frame may be before
// handleAccountSummary asks the connector to self-heal the reqPnL stream.
const dailyPnLStaleGrace = 90 * time.Second

// handleAccountSummary issues a one-shot reqAccountSummary and converts the
// result into the wire shape exposed to the CLI.
func (s *Server) handleAccountSummary(ctx context.Context) (*rpc.AccountResult, error) {
	return s.buildAccountSummary(ctx, true)
}

type accountSummaryAuthority struct {
	Provenance              broker.Provenance
	AsOf                    time.Time
	NetLiquidationAvailable bool
	TotalCashAvailable      bool
	AvailableFundsAvailable bool
	BaseCurrencyAvailable   bool
	// Rule 19's measure and its context: a field the broker did not send
	// stays nil in the Rulebook's inputs, never a zero.
	ExcessLiquidityAvailable          bool
	LookAheadExcessLiquidityAvailable bool
	InitialMarginAvailable            bool
	MaintenanceMarginAvailable        bool
}

// buildAccountSummary shares one builder across daemon compositions; observe
// controls capital-state observation without changing the typed result.
func (s *Server) buildAccountSummary(ctx context.Context, observe bool) (*rpc.AccountResult, error) {
	result, _, err := s.buildAccountSummaryWithAuthority(ctx, observe)
	return result, err
}

// buildAccountSummaryWithAuthority preserves display fallback while returning
// typed provenance. Cached fallback is never fresh Rulebook evidence.
func (s *Server) buildAccountSummaryWithAuthority(ctx context.Context, observe bool) (healthResult *rpc.AccountResult, healthAuthority accountSummaryAuthority, healthErr error) {
	if s.opendBroker.opend != nil {
		return s.opendAccountSummary(ctx)
	}
	c := s.gatewayConnector()
	a := s.adapterFor(c)
	var healthBinding ibkrlib.ConnectorSessionBinding
	if c != nil {
		healthBinding, _ = c.CaptureSession()
	}
	scope := s.currentBrokerStateScope()
	defer func() {
		if healthErr == nil {
			healthAuthority = finalizeAccountSummarySession(healthResult, healthAuthority,
				c != nil && c.SessionCurrent(healthBinding) && sameBrokerScope(scope, s.currentBrokerStateScope()))
			s.observeAccountRPC(healthResult, sessionOf(a), a.BindingFor(healthBinding))
			s.recordOrderLimitsNLV(healthResult)
		}
	}()

	if c == nil {
		return nil, accountSummaryAuthority{}, s.gatewayUnavailableError()
	}
	if !brokerScopeConcrete(scope) {
		return nil, accountSummaryAuthority{}, errors.New("account summary requires one selected account; configure an account pin for a multi-account login")
	}
	snapshot, err := s.readAccountSnapshot(ctx, a)
	raw := snapshot.raw
	provenance := snapshot.provenance
	observedAt := snapshot.observedAt
	if err != nil {
		if cached := c.CachedAccountSummary(); cached != nil {
			s.logger.Debugf("account summary one-shot failed; using cached account update snapshot: %v", err)
			raw = brokerIBKR.Summary(cached)
			provenance = broker.ProvenanceCachedFallback
			observedAt = time.Time{}
		} else {
			return nil, accountSummaryAuthority{}, err
		}
	}
	if raw == nil {
		return nil, accountSummaryAuthority{}, errors.New("account summary unavailable")
	}
	if !strings.EqualFold(strings.TrimSpace(raw.AccountID), strings.TrimSpace(scope.Account)) {
		return nil, accountSummaryAuthority{}, errors.New("account summary account scope conflict")
	}
	read := accountSummaryRead{conn: c, binding: healthBinding, scope: scope, raw: raw, provenance: provenance}
	authority := accountSummaryAuthorityOf(raw, provenance, observedAt)
	baseCurrency := ""
	if authority.BaseCurrencyAvailable {
		baseCurrency = normCcy(raw.BaseCurrency)
	}
	res := &rpc.AccountResult{
		SettlementObservation: accountSettlementObservation(raw.Settlement, provenance),
		StreamObservation:     accountStreamObservation(c.CaptureAccountStreamObservationForSession(healthBinding, scope.Account)),
		AccountID:             raw.AccountID,
		AccountType:           raw.AccountType,
		BaseCurrency:          baseCurrency,
		AsOf:                  accountResultAuthorityAsOf(authority, time.Now().UTC()),
	}
	copyReportedAccountAmounts(res, raw)
	if res.BaseCurrency != "" {
		ledger := s.repairCurrencyLedgerFXRatesCached(ctx, c, raw.CurrencyLedger, res.BaseCurrency)
		res.CurrencyExposure = buildCurrencyExposure(ledger, res.BaseCurrency)
		cashplan.AnnotateLedgerCash(res, ledger, raw.Raw)
		cashplan.AnnotateSettledSchedules(res, c.CaptureSettledCashSchedulesForSession(healthBinding, scope.Account))
	}
	s.annotateCashInterest(res)
	s.annotateWebCash(ctx, res, c, healthBinding, scope, authority)
	snap, observed := s.fillAccountDailyPnL(ctx, c, res, scope.Account)
	pnlSessionKey := s.observeAccountDailyPnL(res, scope, snap, observed)
	res.Authority = accountResultDataAuthority(scope, raw, provenance, res)
	if stateio.AccountDataCurrent(res.Authority) && provenance == broker.ProvenanceRequest {
		// The wire value carries the client's own socket epoch, so the read's
		// session goes back through the adapter that captured it.
		origin, _ := a.Concrete(snapshot.source.binding)
		res.Authority.BrokerReadSession = s.cashSweepReadSession(c, origin)
	}
	// Successful account reads feed the cash-flow-adjusted capital state.
	if observe && s.policies.riskCapital != nil && res.NetLiquidation > 0 {
		s.observeAccountCapital(ctx, read, res, pnlSessionKey)
	}
	return res, authority, nil
}

// accountSummaryRead is one account read with the connector session and the
// broker scope it was taken in.
type accountSummaryRead struct {
	conn       *ibkrlib.Connector
	binding    ibkrlib.ConnectorSessionBinding
	scope      stateio.BrokerScope
	raw        *broker.AccountSummary
	provenance broker.Provenance
}

// accountSummaryAuthorityOf records which figures the broker sent, so a
// missing one is never read as zero.
func accountSummaryAuthorityOf(raw *broker.AccountSummary, provenance broker.Provenance, observedAt time.Time) accountSummaryAuthority {
	return accountSummaryAuthority{
		Provenance: provenance, AsOf: observedAt.UTC(),
		NetLiquidationAvailable: raw.NetLiquidation != nil,
		TotalCashAvailable:      raw.TotalCashValue != nil,
		AvailableFundsAvailable: raw.AvailableFunds != nil,
		BaseCurrencyAvailable:   raw.BaseCurrencyProvenance.Proven() && strings.TrimSpace(raw.BaseCurrency) != "",
		// Rule 19 (amendments 18 and 19).
		ExcessLiquidityAvailable:          raw.ExcessLiquidity != nil,
		LookAheadExcessLiquidityAvailable: raw.LookAheadExcess != nil,
		InitialMarginAvailable:            raw.InitMarginReq != nil,
		MaintenanceMarginAvailable:        raw.MaintenanceMargin != nil,
	}
}

// copyReportedAccountAmounts copies the amounts the broker sent; an amount it
// did not send leaves the display field at zero, and the authority says so.
func copyReportedAccountAmounts(res *rpc.AccountResult, raw *broker.AccountSummary) {
	if raw.NetLiquidation != nil {
		res.NetLiquidation = *raw.NetLiquidation
	}
	if raw.BuyingPower != nil {
		res.BuyingPower = *raw.BuyingPower
	}
	if raw.AvailableFunds != nil {
		res.AvailableFunds = *raw.AvailableFunds
	}
	if raw.ExcessLiquidity != nil {
		res.ExcessLiquidity = *raw.ExcessLiquidity
	}
	if raw.TotalCashValue != nil {
		res.TotalCash = *raw.TotalCashValue
	}
	if raw.MaintenanceMargin != nil {
		res.MaintenanceMargin = *raw.MaintenanceMargin
	}
	if raw.InitMarginReq != nil {
		res.InitialMargin = *raw.InitMarginReq
	}
	if raw.GrossPositionValue != nil {
		res.GrossPositionValue = *raw.GrossPositionValue
	}
	if raw.UnrealizedPnL != nil {
		res.UnrealizedPnL = *raw.UnrealizedPnL
	}
	if raw.RealizedPnL != nil {
		res.RealizedPnL = *raw.RealizedPnL
	}
	if raw.Cushion != nil {
		res.Cushion = *raw.Cushion
	}
	if raw.LookAheadInitMargin != nil {
		res.LookAheadInitMargin = *raw.LookAheadInitMargin
	}
	if raw.LookAheadMaintMargin != nil {
		res.LookAheadMaintMargin = *raw.LookAheadMaintMargin
	}
	if raw.LookAheadAvailable != nil {
		res.LookAheadAvailable = *raw.LookAheadAvailable
	}
	if raw.LookAheadExcess != nil {
		res.LookAheadExcess = *raw.LookAheadExcess
	}
}

// fillAccountDailyPnL copies the account's reqPnL frame to the result. It
// returns the frame and whether one was seen at all.
func (s *Server) fillAccountDailyPnL(ctx context.Context, c *ibkrlib.Connector, res *rpc.AccountResult, account string) (ibkrlib.AccountDailyPnL, bool) {
	// Read the latest reqPnL frame; absence starts the idempotent subscription.
	// connect setup skips the subscribe in auto-detect mode (ep.Account is
	// empty until the gateway emits managedAccounts after handshake), so
	// the first `account` call doubles as the kickoff. SubscribeAccountPnL
	// is idempotent, so later reads reuse the same account subscription.
	snap, ok := c.AccountDailyPnL()
	if !ok {
		if stateio.BrokerScopeAccountConcrete(account) {
			if err := c.SubscribeAccountPnL(account); err != nil {
				s.logger.Debugf("SubscribeAccountPnL(%s) failed: %v", account, err)
			}
			snap, ok = waitForAccountDailyPnL(ctx, c, time.Now().Add(750*time.Millisecond))
		}
	}
	if ok {
		res.DailyPnL = snap.DailyPnL
		res.PnLUnrealizedTotal = snap.UnrealizedTotalPnL
		res.PnLRealizedTotal = snap.RealizedTotalPnL
		// Self-heal reqPnL when account updates remain live but P&L goes stale.
		if !snap.AsOf.IsZero() && time.Since(snap.AsOf) >= dailyPnLStaleGrace {
			marketOpen := false
			if ses, sErr := marketcal.New().SessionAt(marketcal.MarketUSEquity, time.Now()); sErr == nil {
				marketOpen = ses.IsOpen
			}
			if c.MaybeResubscribeStaleDailyPnL(marketOpen) {
				if fresh, freshOK := waitForAccountDailyPnL(ctx, c, time.Now().Add(750*time.Millisecond)); freshOK {
					snap = fresh
					res.DailyPnL = fresh.DailyPnL
					res.PnLUnrealizedTotal = fresh.UnrealizedTotalPnL
					res.PnLRealizedTotal = fresh.RealizedTotalPnL
				}
			}
		}
	}
	return snap, ok || !snap.AsOf.IsZero()
}

// observeAccountDailyPnL records the frame against the current US equity
// session, attaches the observation to the result and returns the session's
// key.
func (s *Server) observeAccountDailyPnL(res *rpc.AccountResult, scope stateio.BrokerScope, snap ibkrlib.AccountDailyPnL, observed bool) string {
	pnlNow := s.nowUTC()
	pnlDue := true
	pnlSessionKey := stateio.NYSessionKey(pnlNow)
	if session, sessionErr := marketcal.New().SessionAt(marketcal.MarketUSEquity, pnlNow); sessionErr == nil && session.State != marketcal.StateUnknown {
		pnlDue = session.IsOpen
		pnlSessionKey = session.Date
	}
	pnlSource := dailyPnLScopeSource(scope)
	pnlObservation, pnlObservationErr := s.accounts.dailyPnLObservations.observe(context.Background(), pnlSource, pnlSessionKey, pnlNow, pnlDue, snap, observed)
	if pnlObservationErr != nil {
		s.logger.Warnf("Daily P&L observation authority degraded: %v", pnlObservationErr)
	}
	res.DailyPnLObservation = &pnlObservation
	return pnlSessionKey
}

// observeAccountCapital feeds one successful account read to the
// cash-flow-adjusted capital state. Only a read in the policy's base currency,
// from the session and scope still current, is observed.
func (s *Server) observeAccountCapital(ctx context.Context, read accountSummaryRead, res *rpc.AccountResult, pnlSessionKey string) {
	c, scope := read.conn, read.scope
	var pol *risk.Constitution
	recoveryAllowed := false
	if s.policies.riskPolicies != nil {
		current := s.policies.riskPolicies.snapshot()
		pol = current.policy
		recoveryAllowed = current.status == rpc.RiskPolicyStatusActive
	}
	if pol == nil || pol.Capital.BaseCurrency == "" || res.BaseCurrency == "" ||
		!strings.EqualFold(pol.Capital.BaseCurrency, res.BaseCurrency) || !c.SessionCurrent(read.binding) || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return
	}
	pnl, valuation := s.accountCapitalReading(ctx, read, res, pnlSessionKey)
	// 23/5 mixed-mark policy:
	// advance ratcheting peaks only while the US options session is open;
	// the drawdown brake latch itself remains live 24/7.
	if firstDailyObservation := s.policies.riskCapital.ObserveWithValuationAndSession(res.NetLiquidation, pnl, res.AsOf, pol, scope, recoveryAllowed, valuation, marketcal.USOptionsOpen(res.AsOf)); firstDailyObservation {
		// Re-evaluate when today's first runtime account observation arrives.
		s.evaluateRiskPolicyV3Reconciliation()
	}
	// Account observation is the authority that can open the latch. A
	// bounded post-latch Flex check belongs here, not on a read-only
	// policy or Brief request. The fetch state suppresses repeats.
	if open, _, latchedAt := s.policies.riskCapital.NudgeLatchForScope(scope); open {
		s.maybeFetchFlexForLatch(context.Background(), latchedAt)
	}
}

// accountCapitalReading is what the capital state is told beside the net
// liquidation value: the day's P&L, the cash when the broker sent it, and the
// book's quantities and valuation when the portfolio cache can vouch for them.
func (s *Server) accountCapitalReading(ctx context.Context, read accountSummaryRead, res *rpc.AccountResult, pnlSessionKey string) (riskcapital.MandatePnLReading, *rpc.ReconRuntimeValuation) {
	scope := read.scope
	pnl := riskcapital.MandatePnLReading{DailyBase: cloneFloat64Ptr(res.DailyPnL), Session: pnlSessionKey}
	if f := res.Authority.Fields; f != nil && f.TotalCash {
		cash := res.TotalCash
		pnl.CashBase = &cash
	}
	// The book's quantities from the portfolio cache, only while it
	// is current and in scope; a stale or foreign cache leaves the
	// key empty and the flow check without the mark shortcut. The
	// cache is judged at the clock of this read, not at the
	// snapshot's parse time: a frame that lands during the read's
	// own waits is evidence, not the future.
	var valuation *rpc.ReconRuntimeValuation
	if positions, health, err := s.readOrderIntegrityCachedPositions(ctx); err == nil && cachedPositionsMatchBrokerScope(positions, scope) && classifyPortfolioStreamHealth(scope, health, s.nowUTC()) == alertshadow.OrderIntegrityHealthCurrent {
		pnl.PositionsKey = riskcapital.MandatePositionsKey(positions)
		pnl.Quantities = riskcapital.MandateQuantities(positions)
		if s.accounts.fillQuotes != nil {
			pnl.Fills = func(from, to time.Time) ([]rpc.FillQuoteRecord, bool) { return s.mandateFillsBetween(scope, from, to) }
		}
		if stateio.AccountDataCurrent(res.Authority) && read.provenance == broker.ProvenanceRequest {
			valuation = reconcile.CaptureValuation(read.raw, positions, res.AsOf, s.marketCaches.reconFX.quotes(ctx, read.raw, s.nowUTC(), s.fetchReconFXQuote))
		}
	}
	return pnl, valuation
}

// The account read can finish HTTP, journal and P&L work after its original
// connector or account has changed. Preserve display context while retiring
// every decision-authority projection together at the final return boundary.
func finalizeAccountSummarySession(res *rpc.AccountResult, authority accountSummaryAuthority, current bool) accountSummaryAuthority {
	if current {
		return authority
	}
	if res != nil {
		res.SettlementObservation = nil
		res.StreamObservation = nil
		if res.Authority != nil {
			res.Authority.BrokerReadSession = rpc.BrokerReadSession{}
			res.Authority.Availability = rpc.AccountDataUnavailable
			res.Authority.Freshness = rpc.AccountDataFreshnessUnknown
			res.Authority.Reason = rpc.AccountDataReasonSessionChanged
		}
		if res.BaseCurrencyLedger != nil {
			res.BaseCurrencyLedger.WebCash = nil
		}
		for i := range res.CurrencyExposure {
			res.CurrencyExposure[i].WebCash = nil
		}
		if res.CashLedger != nil {
			res.CashLedger.Status, res.CashLedger.AsOf = "unavailable", time.Time{}
			res.CashLedger.Reason = "broker account or connector session changed before the account read completed"
		}
	}
	return accountSummaryAuthority{}
}

// accountResultDataAuthority projects the daemon's internal account summary
// evidence onto the shared RPC truth contract. The legacy scalar values remain
// float64 for compatibility; Fields distinguishes missing from a real zero.
func accountResultDataAuthority(scope stateio.BrokerScope, raw *broker.AccountSummary, provenance broker.Provenance, res *rpc.AccountResult) *rpc.AccountDataAuthority {
	authority := &rpc.AccountDataAuthority{
		Scope:        accountDataScope(scope),
		Availability: rpc.AccountDataAvailable,
		Freshness:    rpc.AccountDataFreshnessUnknown,
		Fields:       &rpc.AccountFieldAvailability{},
	}
	if raw == nil || res == nil {
		authority.Availability = rpc.AccountDataUnavailable
		authority.Reason = rpc.AccountDataReasonInvalidPayload
		return authority
	}
	authority.Fields = &rpc.AccountFieldAvailability{
		AccountType:          strings.TrimSpace(raw.AccountType) != "",
		BaseCurrency:         raw.BaseCurrencyProvenance.Proven() && strings.TrimSpace(raw.BaseCurrency) != "",
		NetLiquidation:       raw.NetLiquidation != nil,
		BuyingPower:          raw.BuyingPower != nil,
		AvailableFunds:       raw.AvailableFunds != nil,
		ExcessLiquidity:      raw.ExcessLiquidity != nil,
		TotalCash:            raw.TotalCashValue != nil,
		MaintenanceMargin:    raw.MaintenanceMargin != nil,
		InitialMargin:        raw.InitMarginReq != nil,
		GrossPositionValue:   raw.GrossPositionValue != nil,
		UnrealizedPnL:        raw.UnrealizedPnL != nil,
		RealizedPnL:          raw.RealizedPnL != nil,
		Cushion:              raw.Cushion != nil,
		LookAheadInitMargin:  raw.LookAheadInitMargin != nil,
		LookAheadMaintMargin: raw.LookAheadMaintMargin != nil,
		LookAheadAvailable:   raw.LookAheadAvailable != nil,
		LookAheadExcess:      raw.LookAheadExcess != nil,
		DailyPnL:             res.DailyPnL != nil,
		PnLUnrealizedTotal:   res.PnLUnrealizedTotal != nil,
		PnLRealizedTotal:     res.PnLRealizedTotal != nil,
		CurrencyExposure:     provenance == broker.ProvenanceRequest && res.BaseCurrency != "",
	}
	switch provenance {
	case broker.ProvenanceRequest:
		authority.Source = rpc.AccountDataSourceAccountSummaryRequest
		authority.LedgerCurrencyCount = len(raw.CurrencyLedger)
		authority.AsOf = res.AsOf.UTC()
		if res.AsOf.IsZero() {
			authority.Availability = rpc.AccountDataUnavailable
			authority.Reason = rpc.AccountDataReasonClockInvalid
		} else {
			authority.Freshness = rpc.AccountDataFreshnessCurrent
		}
	case broker.ProvenanceCachedFallback:
		authority.Source = rpc.AccountDataSourceAccountUpdatesCache
		authority.Reason = rpc.AccountDataReasonUnstampedCache
	default:
		authority.Availability = rpc.AccountDataUnavailable
		authority.Reason = rpc.AccountDataReasonInvalidPayload
	}
	return authority
}

// accountResultAuthorityAsOf keeps display context separate from decision
// authority. Cached account-update rows are reparsed and stamped at read time,
// so only a completed one-shot request supplies an authoritative observation.
func accountResultAuthorityAsOf(authority accountSummaryAuthority, completedAt time.Time) time.Time {
	asOf := authority.AsOf.UTC()
	if authority.Provenance != broker.ProvenanceRequest ||
		asOf.IsZero() || asOf.After(completedAt.UTC()) {
		return time.Time{}
	}
	return asOf
}

type accountDailyPnLReader interface {
	AccountDailyPnL() (ibkrlib.AccountDailyPnL, bool)
}

func waitForAccountDailyPnL(ctx context.Context, reader accountDailyPnLReader, deadline time.Time) (ibkrlib.AccountDailyPnL, bool) {
	if reader == nil {
		return ibkrlib.AccountDailyPnL{}, false
	}
	var snap ibkrlib.AccountDailyPnL
	var ok bool
	_ = ibkrpoll.Until(ctx, deadline, func() bool {
		snap, ok = reader.AccountDailyPnL()
		return ok && snap.DailyPnL != nil
	})
	return snap, ok && snap.DailyPnL != nil
}

// buildCurrencyExposure flattens RawAccountSummary.CurrencyLedger into the
// wire-shape CurrencyExposure rows, sorted by currency for stable output.
// It drops the base row and invalid exchange rates; when base is unknown, a
// rate of exactly one is conservatively treated as the likely base row.
func buildCurrencyExposure(ledger map[string]broker.CurrencyLedger, baseCcy string) []rpc.CurrencyExposure {
	if len(ledger) == 0 {
		return nil
	}
	baseCcy = normCcy(baseCcy)
	out := make([]rpc.CurrencyExposure, 0, len(ledger))
	for ccy, row := range ledger {
		upper := normCcy(ccy)
		if upper == baseCcy {
			continue
		}
		if row.ExchangeRate <= 0 {
			continue
		}
		// ExchangeRate==1 is the conservative fallback when base is unknown.
		if baseCcy == "" && row.ExchangeRate == 1.0 {
			continue
		}
		nlBase := row.NetLiquidationByCurrency * row.ExchangeRate
		out = append(out, rpc.CurrencyExposure{
			Currency:               upper,
			NetLiquidationCcy:      row.NetLiquidationByCurrency,
			CashCcy:                row.CashBalance,
			StockMarketValueCcy:    row.StockMarketValue,
			OptionMarketValueCcy:   row.OptionMarketValue,
			UnrealizedPnLCcy:       row.UnrealizedPnL,
			RealizedPnLCcy:         row.RealizedPnL,
			ExchangeRate:           row.ExchangeRate,
			ExchangeRateImplied:    row.ExchangeRateImplied,
			NetLiquidationBase:     nlBase,
			NetLiquidationObserved: row.NetLiquidationObserved,
		})
	}
	slices.SortStableFunc(out, func(a, b rpc.CurrencyExposure) int { return cmp.Compare(a.Currency, b.Currency) })
	return out
}
