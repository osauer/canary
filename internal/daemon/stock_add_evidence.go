// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The reads of stockAddEvidence, in the order it makes them. Each returns
// the error that holds the Add; the order decides which one a caller sees.
// An Add is sized only when every read succeeded, so what cannot be measured
// holds it and is never taken as zero.

// stockAddReads is what one Add's evidence was collected from, filled read by
// read. The instrument and the broker session are on the evidence itself.
type stockAddReads struct {
	p          rpc.AddParams
	riskPolicy riskPolicySnapshot
	rulebook   risk.RulebookPolicy
	cashPolicy policyfiles.Protection

	scope         stateio.BrokerScope
	now           time.Time
	acct          *rpc.AccountResult
	acctAuthority accountSummaryAuthority
	pos           *rpc.PositionsResult
	health        ibkrlib.PortfolioStreamHealth

	// base is the account's currency, ledger the cash by currency, reserve
	// the account cash the policy keeps in base, and basePerUnit what one
	// unit of the stock's currency is worth in base.
	base        string
	ledger      map[string]cashplan.LedgerRow
	reserve     float64
	basePerUnit float64

	// inventory is the broker's open orders, staged the transmitted staging
	// records counted beside them, and committedBase what every pending
	// purchase may still cost in base.
	inventory     ibkrlib.OpenOrderSnapshot
	staged        []rpc.StagedOrder
	committedBase float64
	cash          *risk.StockAddCash
}

// stockAddReadPolicies requires the risk, Rulebook and cash policies to be
// current and owner-reviewed.
func (s *Server) stockAddReadPolicies(r *stockAddReads) error {
	r.riskPolicy = s.policies.riskPolicies.snapshot()
	if r.riskPolicy.policy == nil {
		return &stockAddProblem{kind: "policy", message: "the existing risk policy is unavailable"}
	}
	if r.riskPolicy.status != rpc.RiskPolicyStatusActive || r.riskPolicy.review == rpc.PolicyReviewUnreviewed {
		return &stockAddProblem{kind: "policy", message: "the risk policy must be current and owner-reviewed"}
	}
	var polStatus rpc.RulebookPolicyStatus
	r.rulebook, polStatus = s.activeRulebookPolicy()
	if polStatus.Review == rpc.PolicyReviewUnreviewed || polStatus.Status != "active" {
		return &stockAddProblem{kind: "policy", message: "the Rulebook policy must be current and owner-reviewed"}
	}
	var cashStatus rpc.ProtectionPolicyStatus
	r.cashPolicy, cashStatus = s.policies.protectionPolicies.Active()
	if cashStatus.Status != "active" || cashStatus.Review == rpc.PolicyReviewUnreviewed {
		return &stockAddProblem{kind: "policy", message: "the cash reserve policy must be current and owner-reviewed"}
	}
	return nil
}

// stockAddReadInstrument resolves the exact stock and its lot on the current
// broker session, and refuses one that is not the instrument selected.
func (s *Server) stockAddReadInstrument(ctx context.Context, r *stockAddReads, ev *stockAddEvidence) error {
	broker, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return err
	}
	if broker == nil {
		return fmt.Errorf("current broker session unavailable")
	}
	ev.broker = broker
	contract, lot, err := s.resolvePreviewOrderContractLot(ctx, broker, r.p.Contract, orderPreviewDefaultWait)
	if err != nil {
		return err
	}
	ev.lot = lot
	if contract.SecType != "STK" || contract.ConID <= 0 || contract.Symbol != r.p.Contract.Symbol || contract.Currency != r.p.Contract.Currency || (r.p.Contract.ConID > 0 && contract.ConID != r.p.Contract.ConID) {
		return fmt.Errorf("resolved stock identity differs from the selected instrument")
	}
	ev.contract = contract
	return nil
}

// stockAddReadPortfolio reads the account and every position, complete and
// from one broker session.
func (s *Server) stockAddReadPortfolio(ctx context.Context, r *stockAddReads, ev *stockAddEvidence) error {
	account, ok := stockAddAccountMarkFrom(ev.broker.connector.AccountSummaryRaw())
	if !ok {
		return fmt.Errorf("current account cash and margin evidence unavailable")
	}
	ev.account = account
	var err error
	r.acct, r.acctAuthority, err = s.buildAccountSummaryWithAuthority(ctx, false)
	if err != nil {
		return err
	}
	r.scope = s.currentBrokerStateScope()
	r.pos, err = s.handlePositionsListCapturedForScope(ctx, &rpc.Request{}, &r.health, r.scope)
	if err != nil {
		return err
	}
	r.now = s.orderNow()
	acct, pos := r.acct, r.pos
	if acct == nil || pos == nil || !stateio.AccountDataCurrent(acct.Authority) || !stateio.AccountDataCurrent(pos.Authority) || !pos.Authority.PortfolioComplete || acct.Authority.Scope != pos.Authority.Scope || acct.Authority.BrokerReadSession != pos.Authority.BrokerReadSession || proposalPositionsUnprimed(pos, acct, r.health) {
		return fmt.Errorf("a complete same-session account and position read is required")
	}
	return nil
}

// stockAddReadCash reads settled cash by currency and the reserve the policy
// keeps. A currency the account has never held counts as zero only where the
// policy lets the stock be bought on borrowed currency.
func (s *Server) stockAddReadCash(ctx context.Context, r *stockAddReads, ev *stockAddEvidence) error {
	acct := r.acct
	base, ledger, why := cashplan.LedgerAt(acct, r.now)
	if why != "" {
		return fmt.Errorf("%s", why)
	}
	bucket := r.cashPolicy.Cash.Sweep
	borrow := bucket.StockBuysMayBorrow()
	absent, err := stockAddNativeCash(borrow, base, ledger, ev.contract.Currency)
	if err != nil {
		return err
	}
	if bucket == nil || bucket.ReserveFloorBase == nil || bucket.ReservePctNLV == nil || bucket.NoBuyWhileBorrowed == nil {
		return &stockAddProblem{kind: "policy", message: "account cash reserve is unapproved"}
	}
	if !r.acctAuthority.NetLiquidationAvailable || !r.acctAuthority.BaseCurrencyAvailable || !r.acctAuthority.ExcessLiquidityAvailable || acct.NetLiquidation <= 0 {
		return fmt.Errorf("net liquidation, base currency and margin headroom must be measured")
	}
	borrowing := cashplan.BorrowingFor(bucket, cashplan.Input{Ledger: ledger}, slices.Sorted(maps.Keys(ledger)))
	// With borrowing allowed, a debit no longer holds the add by itself: the
	// funding below counts it against the other currencies' cash. Unknown cash
	// still holds.
	if stockAddBorrowingHolds(borrow, borrowing) {
		return fmt.Errorf("the approved cash policy holds new purchases while any currency is borrowed or unknown")
	}
	n, err := s.captureOrderNotionalAuthority(ctx, ev.broker, r.p.LimitPrice, ev.contract.Currency, base, orderPreviewDefaultWait)
	if err != nil {
		return err
	}
	if absent {
		if !positiveFinite(n.BasePerContract) {
			return fmt.Errorf("native settled cash is unavailable for %s", ev.contract.Currency)
		}
		ledger = maps.Clone(ledger)
		ledger[ev.contract.Currency] = cashplan.LedgerRow{Observed: true, Settled: new(0.), ExchangeRate: n.BasePerContract}
	}
	r.base, r.ledger, r.basePerUnit = base, ledger, n.BasePerContract
	r.reserve = max(*bucket.ReserveFloorBase, acct.NetLiquidation*(*bucket.ReservePctNLV)/100)
	return nil
}

// stockAddReadCommitments counts what pending purchases may still cost, from
// the broker's orders, queued instructions and staged orders, and what cash
// that leaves the Add. An armed queued instruction holds every other Add.
func (s *Server) stockAddReadCommitments(ctx context.Context, r *stockAddReads, ev *stockAddEvidence) error {
	inventory, orderScope, err := s.brokerOpenOrderInventory(ctx, true)
	if err != nil {
		return err
	}
	if !sameBrokerScope(r.scope, orderScope) {
		return fmt.Errorf("orders belong to another account session")
	}
	journal, err := s.readOrderJournal()
	if err != nil {
		return err
	}
	queued := s.stockAddQueueRecords(r.scope, ev.queueAdmission)
	for _, q := range queued {
		if q.liveIntent() && sameBrokerScope(q.scope(), r.scope) {
			return fmt.Errorf("an armed queued instruction must resolve before an equity Add can be sized")
		}
	}
	// A staged buy a person transmitted works at the broker with no journal
	// send attempt to carry its commission bound; its staging record does.
	// Those buys are counted here from the record's bound, and the rest as
	// before; a transmitted record without a bound stays with the rest and
	// holds the Add, as a working buy of unknown fee does.
	judged, _ := ctx.Value(stockAddJudgedRefKey{}).(string)
	commitments, staged, err := s.commitmentsWithStaged(inventory.Orders, queued, r.scope, journal, r.now, s.currentTradingStatus().Endpoint, judged)
	if err != nil {
		return fmt.Errorf("%v, so pending purchases are unknown", err)
	}
	if !commitments.Known || len(commitments.Unknown) > 0 {
		return fmt.Errorf("all purchase commitments and their fee bounds must be known across currencies")
	}
	for ccy, amount := range commitments.ByCurrency {
		rate := r.ledger[ccy].ExchangeRate
		if !positiveFinite(rate) {
			return fmt.Errorf("a committed currency has no measured conversion")
		}
		r.committedBase += amount * rate
	}
	r.cash, err = stockAddFunding(r.cashPolicy.Cash.Sweep, r.ledger, commitments, ev.contract.Currency, r.reserve, r.basePerUnit, r.p)
	if err != nil {
		return err
	}
	r.inventory, r.staged = inventory, staged
	return nil
}

// stockAddReadRules builds what the Add is sized on: the reads above with
// the Rulebook's exposures, margin, regime stage, capital tier and per-order
// limit. It asks no provider to refresh.
func (s *Server) stockAddReadRules(ctx context.Context, r *stockAddReads, contract rpc.ContractParams) (risk.StockAddInput, error) {
	p, pol, acct, pos, base, now := r.p, r.rulebook, r.acct, r.pos, r.base, r.now
	input := risk.StockAddInput{Policy: r.riskPolicy.policy.PositionAdd, Manual: p.Quantity > 0, Symbol: contract.Symbol, ConID: contract.ConID, Price: p.LimitPrice, FX: r.basePerUnit, Requested: p.Quantity, FreeCash: r.cash.Spendable, Cash: r.cash, PendingCostBase: r.committedBase, Rulebook: pol,
		Rules: risk.RuleInputs{AsOf: now, BaseCurrency: base, Positions: risk.SourceState{Healthy: true}, Account: risk.SourceState{Healthy: true}, NLVBase: new(acct.NetLiquidation), RiskCapital: s.rulebookRiskCapital(acct, nil, base, now), Names: rulefacts.Names(pos, pol, base)}}
	input.Rules.NonBaseNLVBase, input.Rules.NonBaseCurrencies = rulefacts.NonBaseExposure(acct, pos)
	input.Rules.ExcessLiquidityBase, input.Rules.LookAheadExcessLiquidityBase, input.Rules.InitialMarginBase, input.Rules.MaintenanceMarginBase = rulebookMarginInputs(acct, r.acctAuthority)
	if input.Rules.ExcessLiquidityBase != nil {
		input.Rules.ExcessLiquidityBase = new(*input.Rules.ExcessLiquidityBase - r.committedBase)
	}
	if input.Rules.LookAheadExcessLiquidityBase != nil {
		input.Rules.LookAheadExcessLiquidityBase = new(*input.Rules.LookAheadExcessLiquidityBase - r.committedBase)
	}
	if st, carried := s.rulebookRegimeStage(pol, now); st.Bucket != "" && !carried {
		input.Rules.RegimeStage = st.Bucket
		input.Rules.RegimeStageAsOf = st.AsOf
		input.Rules.RegimeStageCarried = carried
	} else {
		return risk.StockAddInput{}, fmt.Errorf("current regime evidence is unavailable")
	}
	capital := s.policies.riskCapital.Report(r.riskPolicy.policy, &risk.CapitalObservation{EquityBase: acct.NetLiquidation, AsOf: acct.AsOf}, r.scope)
	if (!input.Manual && capital.Tier != risk.CapitalTierOK) || capital.EquityStale || capital.ReconcileStale {
		return risk.StockAddInput{}, fmt.Errorf("capital policy is not ready for new risk: %s", capital.Tier)
	}
	limits := s.orderLimitsInForceForPreview(ctx, base)
	if !limits.Complete {
		return risk.StockAddInput{}, fmt.Errorf("per-order limits are incomplete")
	}
	input.OrderCapBase = limits.CapBase
	if err := stockAddHeldStocks(&input, pos, contract, base); err != nil {
		return risk.StockAddInput{}, err
	}
	if err := stockAddPending(&input, append(slices.Clone(r.inventory.Orders), stagedOrderEvents(r.staged)...), r.ledger, contract, r.scope); err != nil {
		return risk.StockAddInput{}, err
	}
	// Use the same earnings-aware option economics and liquidity evidence as
	// the Rulebook. No provider refresh or model recommendation is triggered.
	if !slices.ContainsFunc(input.Rules.Names, func(n risk.NameInput) bool { return n.Symbol == contract.Symbol }) {
		input.Rules.Names = append(input.Rules.Names, risk.NameInput{Symbol: contract.Symbol, StockConID: contract.ConID, StockSecType: "STK", UnderlyingSecType: "STK", ExposureBaseComplete: true})
	}
	s.attachRulebookLiquidity(ctx, input.Rules.Names, pos, now, false)
	input.Rules.Earnings, _ = s.assembleEarnings(ctx, input.Rules.Names, pol, marketcal.New(), now, false)
	if e := input.Rules.Earnings[contract.Symbol]; e.TerminalNonReporting {
		return risk.StockAddInput{}, fmt.Errorf("this instrument is terminal and cannot receive new investment")
	}
	input.Rules.Names = rulefacts.EconomicNames(input.Rules.Names, input.Rules.Earnings)
	return input, nil
}
