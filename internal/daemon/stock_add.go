// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

type stockAddEvidence struct {
	queueAdmission      *ownerQueueAdmission
	input               risk.StockAddInput
	contract            rpc.ContractParams
	review              rpc.AddReview
	broker              *orderPreviewBrokerAuthority
	ordersGeneration    uint64
	portfolioGeneration uint64
	// account and ordersMark are what the Add sized from (stock_add_marks.go).
	account    stockAddAccountMark
	ordersMark string
	// lot is the broker's lot for the resolved stock.
	lot stockLot
}

// stockLot is a stock's order size rule in whole shares: at least min and a
// whole number of increments above it. Zero values read as one share.
type stockLot struct{ min, increment int }

func (l stockLot) normal() stockLot {
	return stockLot{min: max(l.min, 1), increment: max(l.increment, 1)}
}

// fits reports whether q shares is a whole lot.
func (l stockLot) fits(q int) bool {
	return q >= l.min && (q-l.min)%l.increment == 0
}

// shares is n whole lots in shares (0 for none).
func (l stockLot) shares(n int) int {
	if n <= 0 {
		return 0
	}
	return l.min + (n-1)*l.increment
}

// within is the most whole lots in q shares.
func (l stockLot) within(q int) int {
	if q < l.min {
		return 0
	}
	return (q-l.min)/l.increment + 1
}

func (l stockLot) sentence(symbol string) string {
	if l.min == l.increment {
		return fmt.Sprintf("%s trades in lots of %d shares; choose a multiple of %d.", symbol, l.increment, l.increment)
	}
	return fmt.Sprintf("%s trades from %d shares in steps of %d; choose %d shares plus a multiple of %d.", symbol, l.min, l.increment, l.min, l.increment)
}

// stockAddProblem preserves the reason category across daemon evidence collection.
type stockAddProblem struct{ kind, message string }

func (p *stockAddProblem) Error() string { return p.message }

func (s *Server) addHeld(p rpc.AddParams, code, message string) *rpc.AddPlanResult {
	return &rpc.AddPlanResult{StopPrice: p.StopPrice, AsOf: s.orderNow(), Contract: p.Contract, LimitPrice: p.LimitPrice, Currency: p.Contract.Currency, Blockers: []risk.StockAddBlocker{{Kind: "evidence", Code: code, Message: message}}}
}

func (s *Server) handleAddPlan(ctx context.Context, req *rpc.Request) (*rpc.AddPlanResult, error) {
	var p rpc.AddParams
	d := json.NewDecoder(bytes.NewReader(req.Params))
	d.DisallowUnknownFields()
	if err := d.Decode(paramsFor(api.AddPlan, &p)); err != nil {
		return nil, errBadRequest(err.Error())
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errBadRequest("one Add parameter object required")
	}
	var err error
	p, err = rpc.NormalizeAddParams(p)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	return s.planStockAdd(ctx, p)
}

func (s *Server) handleAddPreview(ctx context.Context, req *rpc.Request) (*rpc.OrderPreviewResult, error) {
	var requested rpc.AddParams
	if err := json.Unmarshal(req.Params, paramsFor(api.AddPreview, &requested)); err != nil {
		return nil, errBadRequest("invalid Add parameters")
	}
	plan, err := s.handleAddPlan(ctx, req)
	if err != nil {
		return nil, err
	}
	if len(plan.Blockers) > 0 || plan.Quantity <= 0 {
		return nil, errBadRequest("Add held: " + addBlockerText(plan.StockAddPlan))
	}
	var stop *rpc.AttachedStockStop
	if requested.StopPrice > 0 {
		stop = &rpc.AttachedStockStop{Price: requested.StopPrice}
	}
	return s.previewOrder(ctx, rpc.OrderPreviewParams{AttachedStop: stop, AdaptivePriority: requested.AdaptivePriority, Action: rpc.OrderActionBuy, Contract: plan.Contract, Quantity: plan.Quantity, OrderType: "LMT", LimitPrice: new(plan.LimitPrice), Strategy: "explicit-limit", TIF: "DAY", Add: true})
}

func addBlockerText(p risk.StockAddPlan) string {
	if len(p.Blockers) > 0 {
		return p.Blockers[0].Message
	}
	return "no permitted quantity"
}

// stockAddQuoteBudget bounds broker work, not investment size or owner policy.
// A maximum is claimed only when every greater candidate up to the proven
// arithmetic upper bound has been ruled out. No fee monotonicity is assumed.
const stockAddQuoteBudget = 24

func (s *Server) planStockAdd(ctx context.Context, p rpc.AddParams) (*rpc.AddPlanResult, error) {
	ev, err := s.stockAddEvidence(ctx, p)
	if errors.Is(err, errStockAddEvidenceMoved) {
		// What it sized from moved while it was collected: collect once more.
		ev, err = s.stockAddEvidence(ctx, p)
	}
	if err != nil {
		out := s.addHeld(p, "add_evidence_unavailable", err.Error())
		if problem, ok := errors.AsType[*stockAddProblem](err); ok {
			out.Blockers[0].Kind = problem.kind
		}
		return out, nil
	}
	capacityInput := ev.input
	capacityInput.Requested, capacityInput.Fee, capacityInput.BrokerMargin = 0, 0, nil
	capacity := risk.SizeStockAdd(capacityInput)
	upper := capacity.MaxQuantity
	capacity.OrderUpperBound, capacity.MaxQuantity = upper, 0
	capacity.Quantity, capacity.After, capacity.Cost, capacity.CashAfter = 0, capacity.Before, 0, ev.input.FreeCash
	capacity.StockPctAfter, capacity.UnderlyingPctAfter = capacity.StockPctBefore, capacity.UnderlyingPctBefore
	if capacity.Protection != nil {
		capacity.Protection.UncoveredAfter = capacity.Protection.UncoveredBefore
	}
	capacity.Sizing = "quantity"
	if p.Max {
		capacity.Sizing = "max"
	}
	capacity.RequestedQuantity = p.Quantity
	out := &rpc.AddPlanResult{StopPrice: p.StopPrice, StockAddPlan: capacity, Contract: ev.contract, LimitPrice: p.LimitPrice, Currency: ev.contract.Currency, BaseCurrency: ev.input.Rules.BaseCurrency, AsOf: s.orderNow()}
	held := func(kind, code, message string) (*rpc.AddPlanResult, error) {
		out.Quantity = 0
		out.Review = nil
		out.Blockers = append(out.Blockers, risk.StockAddBlocker{Kind: kind, Code: code, Message: message})
		return out, nil
	}
	if len(capacity.Blockers) > 0 {
		return out, nil
	}
	if refusal := adaptiveRefusal(ev.contract); p.AdaptivePriority != "" && refusal != "" {
		return held("evidence", "add_adaptive_unsupported", refusal)
	}
	if p.Quantity > upper {
		return held("capacity", "add_quantity_above_max", "The requested addition exceeds the current order allowance before broker costs.")
	}
	lot := ev.lot.normal()
	if !p.Max && !lot.fits(p.Quantity) {
		return held("capacity", "add_lot_size", lot.sentence(ev.contract.Symbol))
	}
	// The maximum is searched over whole lots: n lots is lot.shares(n).
	upperLots := lot.within(upper)
	if p.Max && upper > 0 && upperLots == 0 {
		return held("capacity", "add_lot_size", lot.sentence(ev.contract.Symbol))
	}
	type candidate struct {
		plan risk.StockAddPlan
		fee  float64
	}
	checked := map[int]candidate{}
	quote := func(q int) (candidate, error) {
		if !s.stockAddEvidenceCurrent(ctx, &ev) {
			return candidate{}, fmt.Errorf("account, orders or policy changed while sizing; calculate again")
		}
		draft := rpc.OrderDraft{AdaptivePriority: p.AdaptivePriority, Action: rpc.OrderActionBuy, Contract: ev.contract, Quantity: q, OrderType: "LMT", LimitPrice: p.LimitPrice, TIF: "DAY", Strategy: "explicit-limit"}
		w, err := s.fetchPreviewWhatIfBound(ctx, s.currentTradingStatus(), draft, orderPreviewDefaultWait, ev.broker)
		if err != nil {
			return candidate{}, err
		}
		fee, ok := cashSweepFeeUpper(&rpc.OrderPreviewResult{WhatIf: w}, ev.contract.Currency)
		if !ok {
			return candidate{}, fmt.Errorf("the exact candidate needs an accepted broker commission bound in its cash currency: %s", stockAddFeeProblem(w, ev.contract.Currency))
		}
		input := ev.input
		input.Requested, input.Fee = q, fee
		input.BrokerMargin, err = stockAddWhatIfMargin(input, w, q)
		if err != nil {
			return candidate{}, err
		}
		c := candidate{plan: risk.CheckStockAdd(input), fee: fee}
		checked[q] = c
		return c, nil
	}
	finish := func(c candidate, maximum bool) (*rpc.AddPlanResult, error) {
		if !s.stockAddEvidenceCurrent(ctx, &ev) {
			return held("evidence", "add_evidence_changed", "Account, orders or policy changed while sizing; calculate again.")
		}
		out.StockAddPlan = c.plan
		out.Sizing = capacity.Sizing
		out.RequestedQuantity = p.Quantity
		out.MaxCommission = new(c.fee)
		if maximum {
			out.MaxQuantity, out.MaximumKnown = c.plan.Quantity, true
		}
		if len(c.plan.Blockers) == 0 && c.plan.Quantity > 0 {
			ev.review.Plan = out.StockAddPlan
			out.Review = &ev.review
		}
		return out, nil
	}
	if !p.Max {
		c, err := quote(p.Quantity)
		if err != nil {
			return held("evidence", "add_broker_evidence_unavailable", err.Error())
		}
		return finish(c, false)
	}
	// n counts whole lots; with lots of one share, n is the share count.
	n, best := upperLots, 0
	for range stockAddQuoteBudget {
		if err := ctx.Err(); err != nil {
			return held("evidence", "add_search_incomplete", "The planning time budget ended before a maximum was established.")
		}
		c, err := quote(lot.shares(n))
		if err != nil {
			return held("evidence", "add_broker_evidence_unavailable", err.Error())
		}
		if c.plan.Quantity > lot.shares(best) && len(c.plan.Blockers) == 0 {
			best = n
		}
		out.SupportedQuantity = lot.shares(best)
		// Certification is exhaustive above the best accepted quantity. Even a
		// discontinuous fee schedule cannot make an untested larger lot disappear.
		next := upperLots
		for next > best {
			if _, seen := checked[lot.shares(next)]; !seen {
				break
			}
			next--
		}
		if next == best {
			if best == 0 {
				return held("capacity", "add_no_capacity", "Every quantity within the order allowance failed its exact cash or margin check.")
			}
			return finish(checked[lot.shares(best)], true)
		}
		if best == 0 {
			// Find one affordable witness early, but never use its fee to certify
			// a different quantity. The untested upper interval is still checked.
			affordable := lot.within(max(0, int(math.Floor((ev.input.FreeCash-c.fee)/ev.input.Price))))
			next = min(next, affordable)
			if next >= n {
				next = n / 2
			}
			if next == 0 {
				next = 1
			}
			if _, seen := checked[lot.shares(next)]; seen {
				next = upperLots
				for next > 0 {
					if _, seen := checked[lot.shares(next)]; !seen {
						break
					}
					next--
				}
			}
		}
		n = next
	}
	return held("evidence", "add_search_incomplete", fmt.Sprintf("Maximum not established within the bounded broker search. %d additional shares passed an exact check; use an explicit quantity for a fresh review.", lot.shares(best)))
}

// stockAddWhatIfMargin applies only this draft's simulated margin change. The
// broker must identify the account-base denomination of margin amounts;
// commission has its own native currency. Missing currency supplies no credit.
func stockAddWhatIfMargin(in risk.StockAddInput, w rpc.OrderWhatIfResult, quantity int) (*risk.StockAddMargin, error) {
	m := w.Margin
	if w.Status != rpc.OrderWhatIfStatusAccepted || m == nil || (m.Currency == "" || m.Currency != in.Rules.BaseCurrency) {
		return nil, fmt.Errorf("the exact order needs accepted broker margin evidence in account base currency")
	}
	for _, v := range []*float64{m.InitialMarginBefore, m.InitialMarginAfter, m.MaintenanceMarginBefore, m.MaintenanceMarginAfter, m.EquityWithLoanBefore, m.EquityWithLoanAfter, in.Rules.ExcessLiquidityBase} {
		if v == nil || !finiteProtectionOptionPolicyValue(*v) {
			return nil, fmt.Errorf("the exact order needs complete before and after broker margin evidence")
		}
	}
	if *m.InitialMarginBefore < 0 || *m.InitialMarginAfter < 0 || *m.MaintenanceMarginBefore < 0 || *m.MaintenanceMarginAfter < 0 {
		return nil, fmt.Errorf("broker margin evidence is invalid")
	}
	before := *m.EquityWithLoanBefore - *m.MaintenanceMarginBefore
	after := *m.EquityWithLoanAfter - *m.MaintenanceMarginAfter
	// Pending purchases are already charged against observed headroom. Keep
	// their full debit; never give a margin-release credit to this new purchase.
	change := min(0, after-before) - in.Fee*in.FX
	out := &risk.StockAddMargin{Quantity: quantity, ExcessLiquidityBase: min(*in.Rules.ExcessLiquidityBase+in.PendingCostBase, before) - in.PendingCostBase + change, InitialMarginBase: *m.InitialMarginAfter, MaintenanceMarginBase: *m.MaintenanceMarginAfter}
	if in.Rules.LookAheadExcessLiquidityBase != nil {
		out.LookAheadExcessBase = new(min(*in.Rules.LookAheadExcessLiquidityBase+in.PendingCostBase, before) - in.PendingCostBase + change)
	}
	return out, nil
}

// stockAddCashFunding leaves the account reserve funded once across measured
// cash currencies, after every currency's float and fee-inclusive commitments.
// Spendable is paid from the selected currency only; no FX or borrowing is
// created. With borrow (buy_stock_on_borrowed_currency) it also measures
// BorrowSpendable = own free cash + (other free cash in base - reserve) /
// rate: what the selected currency may spend going negative while the other
// currencies' free cash beyond the reserve covers it. It is never below
// Spendable and never lets the account's cash in base fall below the
// reserve. A debit counts against the other currencies' cash; a debit
// currency, or the selected one, with no float written keeps none.
func stockAddCashFunding(bucket *protectionCashSweepPolicy, ledger map[string]cashSweepLedgerRow, commitments cashSweepCommitments, currency string, reserve, rate float64, borrow bool) (*risk.StockAddCash, error) {
	out := &risk.StockAddCash{AccountReserveBase: reserve}
	for _, ccy := range slices.Sorted(maps.Keys(ledger)) {
		row := ledger[ccy]
		keep, known := bucket.keepCash(ccy)
		if !known && borrow && row.Observed && (ccy == currency || row.TradeDate < 0 || row.Settled != nil && *row.Settled < 0) {
			keep, known = 0, true
		}
		if !known || !row.Observed || row.Settled == nil || !finiteProtectionOptionPolicyValue(*row.Settled) || !finiteProtectionOptionPolicyValue(row.TradeDate) || !positiveFinite(row.ExchangeRate) {
			return nil, fmt.Errorf("settled cash, currency float and conversion are required for account reserve funding in %s", ccy)
		}
		available := min(row.TradeDate, *row.Settled)
		committed := commitments.ByCurrency[ccy]
		free := available - committed - keep
		if ccy == currency {
			out.Available, out.Committed, out.CurrencyFloat = available, committed, keep
		} else {
			out.OtherReserveFundingBase += free * row.ExchangeRate
		}
	}
	if _, ok := ledger[currency]; !ok || !positiveFinite(rate) {
		return nil, fmt.Errorf("selected currency cash is unavailable")
	}
	out.ReserveInCurrency = max(0, reserve-out.OtherReserveFundingBase) / rate
	out.Spendable = out.Available - out.Committed - out.CurrencyFloat - out.ReserveInCurrency
	if borrow {
		out.BorrowSpendable = max(out.Spendable, out.Available-out.Committed-out.CurrencyFloat+(out.OtherReserveFundingBase-reserve)/rate)
	}
	return out, nil
}

// stockAddNativeCash checks the stock's own currency row. With borrowing
// allowed, a currency the account has never held has no ledger row: it reads
// as observed zero (absent), for the stock's own currency only and only while
// the base currency row is observed.
func stockAddNativeCash(borrow bool, base string, ledger map[string]cashSweepLedgerRow, currency string) (absent bool, err error) {
	row, ok := ledger[currency]
	baseRow, baseOK := ledger[base]
	absent = !ok && borrow && baseOK && baseRow.Observed && baseRow.Settled != nil && finiteProtectionOptionPolicyValue(*baseRow.Settled)
	if !absent && (!ok || !row.Observed || row.Settled == nil || !finiteProtectionOptionPolicyValue(*row.Settled)) {
		return false, fmt.Errorf("native settled cash is unavailable for %s", currency)
	}
	return absent, nil
}

// stockAddBorrowingHolds applies no_buy_while_borrowed to a stock add. With
// borrowing allowed a debit no longer holds the add by itself: the funding
// counts it against the other currencies' cash. Unknown cash still holds.
func stockAddBorrowingHolds(borrow bool, b *rpc.CashSweepBorrowing) bool {
	return b.HoldsBuys && (!borrow || len(b.Unknown) > 0)
}

// stockAddFunding is the add's cash: the native rule, unless a stated
// purchase the currency's own cash cannot pay without going negative may
// borrow it (buy_stock_on_borrowed_currency); the plan then warns with the
// amount. Every other add, and every maximum, keeps the native rule.
func stockAddFunding(bucket *protectionCashSweepPolicy, ledger map[string]cashSweepLedgerRow, commitments cashSweepCommitments, currency string, reserve, rate float64, p rpc.AddParams) (*risk.StockAddCash, error) {
	borrow := bucket.buyStockOnBorrowedCurrency()
	cash, err := stockAddCashFunding(bucket, ledger, commitments, currency, reserve, rate, borrow)
	if err != nil {
		return nil, err
	}
	if borrow && p.Quantity > 0 && float64(p.Quantity)*p.LimitPrice > max(0, cash.Available-cash.Committed) {
		cash.Spendable, cash.Currency, cash.BorrowAllowed = cash.BorrowSpendable, currency, true
	}
	return cash, nil
}

func (s *Server) stockAddEvidence(ctx context.Context, p rpc.AddParams) (stockAddEvidence, error) {
	admission, _ := ctx.Value(ownerQueueAdmissionKey{}).(*ownerQueueAdmission)
	if admission != nil && (admission.ConID != p.Contract.ConID || admission.Quantity != p.Quantity || p.LimitPrice > admission.Cap) {
		return stockAddEvidence{}, fmt.Errorf("queued buy differs from its signed admission")
	}
	if s.testSeams.stockAddEvidenceForTest != nil {
		ev, err := s.testSeams.stockAddEvidenceForTest(ctx, p)
		ev.queueAdmission = admission
		return ev, err
	}
	ev := stockAddEvidence{queueAdmission: admission}
	mgr := s.policies.riskPolicies.snapshot()
	if mgr.policy == nil {
		return ev, &stockAddProblem{kind: "policy", message: "the existing risk policy is unavailable"}
	}
	if mgr.status != rpc.RiskPolicyStatusActive || mgr.review == rpc.PolicyReviewUnreviewed {
		return ev, &stockAddProblem{kind: "policy", message: "the risk policy must be current and owner-reviewed"}
	}
	pol, polStatus := s.activeRulebookPolicy()
	if polStatus.Review == rpc.PolicyReviewUnreviewed || polStatus.Status != "active" {
		return ev, &stockAddProblem{kind: "policy", message: "the Rulebook policy must be current and owner-reviewed"}
	}
	cashPolicy, cashStatus := s.policies.protectionPolicies.Active()
	if cashStatus.Status != "active" || cashStatus.Review == rpc.PolicyReviewUnreviewed {
		return ev, &stockAddProblem{kind: "policy", message: "the cash reserve policy must be current and owner-reviewed"}
	}
	broker, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return ev, err
	}
	if broker == nil {
		return ev, fmt.Errorf("current broker session unavailable")
	}
	ev.broker = broker
	contract, lot, err := s.resolvePreviewOrderContractLot(ctx, broker, p.Contract, previewMinTickTimeout)
	if err != nil {
		return ev, err
	}
	ev.lot = lot
	if contract.SecType != "STK" || contract.ConID <= 0 || contract.Symbol != p.Contract.Symbol || contract.Currency != p.Contract.Currency || (p.Contract.ConID > 0 && contract.ConID != p.Contract.ConID) {
		return ev, fmt.Errorf("resolved stock identity differs from the selected instrument")
	}
	ev.contract = contract
	account, ok := stockAddAccountMarkFrom(broker.connector.AccountSummaryRaw())
	if !ok {
		return ev, fmt.Errorf("current account cash and margin evidence unavailable")
	}
	ev.account = account
	acct, aa, err := s.buildAccountSummaryWithAuthority(ctx, false)
	if err != nil {
		return ev, err
	}
	var health ibkrlib.PortfolioStreamHealth
	scope := s.currentBrokerStateScope()
	pos, err := s.handlePositionsListCapturedForScope(ctx, &rpc.Request{}, &health, scope)
	if err != nil {
		return ev, err
	}
	now := s.orderNow()
	if acct == nil || pos == nil || !currentPortfolioAuthority(acct.Authority) || !currentPortfolioAuthority(pos.Authority) || !pos.Authority.PortfolioComplete || acct.Authority.Scope != pos.Authority.Scope || acct.Authority.BrokerReadSession != pos.Authority.BrokerReadSession || proposalPositionsUnprimed(pos, acct, health) {
		return ev, fmt.Errorf("a complete same-session account and position read is required")
	}
	base, ledger, why := cashSweepLedgerAt(acct, now)
	if why != "" {
		return ev, fmt.Errorf("%s", why)
	}
	bucket := cashPolicy.Cash.Sweep
	borrow := bucket.buyStockOnBorrowedCurrency()
	absent, err := stockAddNativeCash(borrow, base, ledger, contract.Currency)
	if err != nil {
		return ev, err
	}
	if bucket == nil || bucket.ReserveFloorBase == nil || bucket.ReservePctNLV == nil || bucket.NoBuyWhileBorrowed == nil {
		return ev, &stockAddProblem{kind: "policy", message: "account cash reserve is unapproved"}
	}
	if !aa.NetLiquidationAvailable || !aa.BaseCurrencyAvailable || !aa.ExcessLiquidityAvailable || acct.NetLiquidation <= 0 {
		return ev, fmt.Errorf("net liquidation, base currency and margin headroom must be measured")
	}
	borrowing := cashSweepBorrowingFor(bucket, cashSweepInput{Ledger: ledger}, slices.Sorted(maps.Keys(ledger)))
	// With borrowing allowed, a debit no longer holds the add by itself: the
	// funding below counts it against the other currencies' cash. Unknown cash
	// still holds.
	if stockAddBorrowingHolds(borrow, borrowing) {
		return ev, fmt.Errorf("the approved cash policy holds new purchases while any currency is borrowed or unknown")
	}
	n, err := s.captureOrderNotionalAuthority(ctx, broker, p.LimitPrice, contract.Currency, base, orderPreviewDefaultWait)
	if err != nil {
		return ev, err
	}
	if absent {
		if !positiveFinite(n.BasePerContract) {
			return ev, fmt.Errorf("native settled cash is unavailable for %s", contract.Currency)
		}
		ledger = maps.Clone(ledger)
		ledger[contract.Currency] = cashSweepLedgerRow{Observed: true, Settled: new(0.), ExchangeRate: n.BasePerContract}
	}
	reserve := max(*bucket.ReserveFloorBase, acct.NetLiquidation*(*bucket.ReservePctNLV)/100)
	inventory, orderScope, err := s.brokerOpenOrderInventory(ctx, true)
	if err != nil {
		return ev, err
	}
	if !sameBrokerScope(scope, orderScope) {
		return ev, fmt.Errorf("orders belong to another account session")
	}
	events, err := s.orders.orderJournal.LoadEvents(0)
	if err != nil {
		return ev, err
	}
	queued := s.stockAddQueueRecords(scope, admission)
	for _, q := range queued {
		if q.liveIntent() && sameBrokerScope(q.scope(), scope) {
			return ev, fmt.Errorf("an armed queued instruction must resolve before an equity Add can be sized")
		}
	}
	// A staged buy a person transmitted works at the broker with no journal
	// send attempt to carry its commission bound; its staging record does.
	// Those buys are counted here from the record's bound, and the rest as
	// before; a transmitted record without a bound stays with the rest and
	// holds the Add, as a working buy of unknown fee does.
	judged, _ := ctx.Value(stockAddJudgedRefKey{}).(string)
	commitments, staged, err := s.commitmentsWithStaged(inventory.Orders, queued, scope, events, now, s.currentTradingStatus().Endpoint, judged)
	if err != nil {
		return ev, fmt.Errorf("%v, so pending purchases are unknown", err)
	}
	if !commitments.Known || len(commitments.Unknown) > 0 {
		return ev, fmt.Errorf("all purchase commitments and their fee bounds must be known across currencies")
	}
	committedBase := 0.
	for ccy, amount := range commitments.ByCurrency {
		rate := ledger[ccy].ExchangeRate
		if !positiveFinite(rate) {
			return ev, fmt.Errorf("a committed currency has no measured conversion")
		}
		committedBase += amount * rate
	}
	cash, err := stockAddFunding(bucket, ledger, commitments, contract.Currency, reserve, n.BasePerContract, p)
	if err != nil {
		return ev, err
	}
	input := risk.StockAddInput{Policy: mgr.policy.PositionAdd, Manual: p.Quantity > 0, Symbol: contract.Symbol, ConID: contract.ConID, Price: p.LimitPrice, FX: n.BasePerContract, Requested: p.Quantity, FreeCash: cash.Spendable, Cash: cash, PendingCostBase: committedBase, Rulebook: pol,
		Rules: risk.RuleInputs{AsOf: now, BaseCurrency: base, Positions: risk.SourceState{Healthy: true}, Account: risk.SourceState{Healthy: true}, NLVBase: new(acct.NetLiquidation), RiskCapital: s.rulebookRiskCapital(acct, nil, base, now), Names: mapRuleNames(pos, pol, base)}}
	input.Rules.NonBaseNLVBase, input.Rules.NonBaseCurrencies = nonBaseExposure(acct, pos)
	input.Rules.ExcessLiquidityBase, input.Rules.LookAheadExcessLiquidityBase, input.Rules.InitialMarginBase, input.Rules.MaintenanceMarginBase = rulebookMarginInputs(acct, aa)
	if input.Rules.ExcessLiquidityBase != nil {
		input.Rules.ExcessLiquidityBase = new(*input.Rules.ExcessLiquidityBase - committedBase)
	}
	if input.Rules.LookAheadExcessLiquidityBase != nil {
		input.Rules.LookAheadExcessLiquidityBase = new(*input.Rules.LookAheadExcessLiquidityBase - committedBase)
	}
	if st, carried := s.rulebookRegimeStage(pol, now); st.Bucket != "" && !carried {
		input.Rules.RegimeStage = st.Bucket
		input.Rules.RegimeStageAsOf = st.AsOf
		input.Rules.RegimeStageCarried = carried
	} else {
		return ev, fmt.Errorf("current regime evidence is unavailable")
	}
	capital := s.policies.riskCapital.Report(mgr.policy, &risk.CapitalObservation{EquityBase: acct.NetLiquidation, AsOf: acct.AsOf}, scope)
	if (!input.Manual && capital.Tier != risk.CapitalTierOK) || capital.EquityStale || capital.ReconcileStale {
		return ev, fmt.Errorf("capital policy is not ready for new risk: %s", capital.Tier)
	}
	limits := s.orderLimitsInForceForPreview(ctx, base)
	if !limits.Complete {
		return ev, fmt.Errorf("per-order limits are incomplete")
	}
	input.OrderCapBase = limits.CapBase
	if err := stockAddHeldStocks(&input, pos, contract, base); err != nil {
		return ev, err
	}
	if err := stockAddPending(&input, append(slices.Clone(inventory.Orders), stagedOrderEvents(staged)...), ledger, contract, scope); err != nil {
		return ev, err
	}
	// Use the same earnings-aware option economics and liquidity evidence as
	// the Rulebook. No provider refresh or model recommendation is triggered.
	if !slices.ContainsFunc(input.Rules.Names, func(n risk.NameInput) bool { return n.Symbol == contract.Symbol }) {
		input.Rules.Names = append(input.Rules.Names, risk.NameInput{Symbol: contract.Symbol, StockConID: contract.ConID, StockSecType: "STK", UnderlyingSecType: "STK", ExposureBaseComplete: true})
	}
	s.attachRulebookLiquidity(ctx, input.Rules.Names, pos, now, false)
	input.Rules.Earnings, _ = s.assembleEarnings(ctx, input.Rules.Names, pol, marketcal.New(), now, false)
	if e := input.Rules.Earnings[contract.Symbol]; e.TerminalNonReporting {
		return ev, fmt.Errorf("this instrument is terminal and cannot receive new investment")
	}
	input.Rules.Names = rulebookEconomicNames(input.Rules.Names, input.Rules.Earnings)
	ev.input = input
	ev.ordersGeneration = inventory.Generation
	ev.ordersMark = stockAddOrderMark(inventory.Orders, contract.ConID, scope)
	ev.portfolioGeneration = health.ProjectionGeneration
	ev.review = rpc.AddReview{RegimeStage: input.Rules.RegimeStage, RegimeAsOf: input.Rules.RegimeStageAsOf, PolicyFingerprint: mgr.policy.FingerprintKey(), RulebookFingerprint: pol.FingerprintKey(), CashPolicyFingerprint: fingerprintProtectionPolicy(cashPolicy).Key, AsOf: now}
	if !s.stockAddEvidenceCurrent(ctx, &ev) {
		return ev, errStockAddEvidenceMoved
	}
	return ev, nil
}

// errStockAddEvidenceMoved is an Add's evidence that changed while it was
// collected: the cash or margin it sized from, a buy or an order on its
// contract, a structural position change, the session or a policy.
var errStockAddEvidenceMoved = errors.New("account, orders or policy changed while collecting Add evidence")

// commitmentsWithStaged is cashSweepCommitmentsFrom with what the staging
// record knows: a staged buy a person transmitted works at the broker with no
// journal send attempt to carry its commission bound, so it is valued from
// its record (transmittedStagedBuys); one without a bound stays with the
// rest and leaves its currency unknown. Staged orders that wait in TWS are
// pending like working ones (stagedCommitments): a person can transmit them
// at any moment, and neither the broker's open orders nor the journal list
// them (order-staging.md). judged is the reference of an order under review,
// never its own commitment. It returns the waiting staged orders for the
// caller's own reading; an unreadable record is an error. Stock-entry
// admission and the cash sweep's plan read commitments through it.
func (s *Server) commitmentsWithStaged(orders []ibkrlib.OrderLifecycleEvent, queued []queuedAuthRecord, scope stateio.BrokerScope, events []orderJournalEvent, now time.Time, endpoint, judged string) (cashSweepCommitments, []rpc.StagedOrder, error) {
	others, fromRecord, otherEvents := s.transmittedStagedBuys(orders, events, scope, now)
	commitments := cashSweepCommitmentsFrom(others, queued, scope, cashSweepFeeEvidence{Events: otherEvents, Now: now, Endpoint: endpoint})
	transmittedStagedCommitments(&commitments, fromRecord)
	staged, err := s.waitingStagedOrders(scope, judged, stagedOrderListedRefs(orders, buildOrderViews(events)))
	if err != nil {
		return cashSweepCommitments{}, nil, err
	}
	stagedCommitments(&commitments, staged)
	return commitments, staged, nil
}

// stockAddJudgedRefKey carries the reference of the order an Add review
// judges, so its own staged record never counts as its pending purchase.
type stockAddJudgedRefKey struct{}

// stagedCommitments adds the cash each waiting staged buy commits, as a
// working buy commits it: quantity x limit x multiplier and the broker's
// commission bound from its review. A buy without a recorded bound (staged
// by an older build) leaves its currency's commitments
// unknown, as a working buy without one does.
func stagedCommitments(c *cashSweepCommitments, staged []rpc.StagedOrder) {
	for _, o := range staged {
		if !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		ccy := normCcy(o.Currency)
		mult := 1.0
		if o.IsOption() {
			mult = float64(o.Multiplier)
		}
		amount := float64(o.Quantity) * o.LimitPrice * mult
		switch {
		case ccy == "":
			c.Unknown[""] = "a staged buy waiting in TWS carries no currency, so committed cash is unknown"
		case o.FeeUpper == nil || !positiveFinite(amount) || !finiteProtectionOptionPolicyValue(*o.FeeUpper) || *o.FeeUpper < 0:
			c.Unknown[ccy] = fmt.Sprintf("a staged buy waiting in TWS in %s has no commission bound, so committed cash is unknown", ccy)
		default:
			c.ByCurrency[ccy] += amount + *o.FeeUpper
		}
	}
}

// stagedWorkingBuy is a working broker buy the staging record identifies as
// a transmitted staged order, with the record's commission bound.
type stagedWorkingBuy struct {
	order ibkrlib.OrderLifecycleEvent
	fee   float64
}

// transmittedStagedBuys splits the working orders into those the staging
// record identifies as a transmitted staged buy with a commission bound whose
// broker terms still match the reviewed staged order (identity, contract,
// quantity, limit, order type, TIF, session, no algorithm/trail, and same-day
// review, matching cashSweepWorkingAttempt) and the rest, and drops the journal
// events of the former so their open rows are not read as unreconciled. Any
// line edited in TWS or transmitted on a later day stays with others, where its
// fee commitment reads unknown.
func (s *Server) transmittedStagedBuys(orders []ibkrlib.OrderLifecycleEvent, events []orderJournalEvent, scope stateio.BrokerScope, now time.Time) ([]ibkrlib.OrderLifecycleEvent, []stagedWorkingBuy, []orderJournalEvent) {
	if s == nil || s.orders.orderStaging == nil || s.orders.orderStaging.unreadableRefusal() != nil {
		return orders, nil, events
	}
	records := s.orders.orderStaging.snapshot().Orders
	var others []ibkrlib.OrderLifecycleEvent
	var matched []stagedWorkingBuy
	refs := map[string]bool{}
	for _, o := range orders {
		ref := strings.TrimSpace(o.OrderRef)
		i := slices.IndexFunc(records, func(r rpc.StagedOrder) bool {
			return stagedWorkingOrderMatchesRecord(r, o, ref, scope, now)
		})
		if i < 0 || !brokerOrderWorking(o) {
			others = append(others, o)
			continue
		}
		matched = append(matched, stagedWorkingBuy{order: o, fee: *records[i].FeeUpper})
		refs[ref] = true
	}
	if len(matched) == 0 {
		return orders, nil, events
	}
	kept := make([]orderJournalEvent, 0, len(events))
	for _, ev := range events {
		if !refs[strings.TrimSpace(ev.OrderRef)] {
			kept = append(kept, ev)
		}
	}
	return others, matched, kept
}

// stagedWorkingOrderMatchesRecord reports whether a working broker buy still
// carries the exact contract and order terms whose WhatIf bounded r.FeeUpper.
// A staged line sits editable in TWS before and after Transmit; any edit to
// quantity, price, order type, TIF, session, algorithm or contract invalidates
// the recorded commission bound.
func stagedWorkingOrderMatchesRecord(r rpc.StagedOrder, o ibkrlib.OrderLifecycleEvent, ref string, scope stateio.BrokerScope, now time.Time) bool {
	if r.State != rpc.StagedOrderTransmitted || r.FeeUpper == nil || ref == "" || r.OrderRef != ref || r.OrderID != o.OrderID ||
		!o.ClientIDPresent || r.ClientID != o.ClientID || !strings.EqualFold(r.Account, o.Account) || !strings.EqualFold(r.Account, scope.Account) {
		return false
	}
	if r.StagedAt.IsZero() || r.StagedAt.After(now) || !cashSweepDay(r.StagedAt).Equal(cashSweepDay(now)) {
		return false
	}
	wantSec := "STK"
	if r.IsOption() {
		wantSec = "OPT"
		if r.Multiplier <= 0 || o.Multiplier != r.Multiplier {
			return false
		}
	} else if o.Multiplier != 0 && o.Multiplier != 1 {
		return false
	}
	return r.ConID > 0 && o.ConID == r.ConID &&
		strings.EqualFold(strings.TrimSpace(o.SecType), wantSec) &&
		strings.EqualFold(o.Action, rpc.OrderActionBuy) &&
		normCcy(r.Currency) == normCcy(o.Currency) &&
		o.TotalQuantity == float64(r.Quantity) &&
		o.LimitPrice == r.LimitPrice &&
		strings.EqualFold(strings.TrimSpace(o.OrderType), rpc.OrderTypeLMT) &&
		strings.EqualFold(strings.TrimSpace(o.TIF), rpc.OrderTIFDay) &&
		!o.OutsideRth &&
		orderAlgorithmMatches("", o.AdaptivePriority, o.AlgoStrategy, o.AlgoKnown) &&
		o.TriggerMethod == 0 && o.TrailingPercent == 0 && o.TrailStopPrice == 0
}

// transmittedStagedCommitments counts each matched working buy as a working
// buy is counted (cashSweepCommitmentsFrom): its remainder at its limit,
// with the whole commission bound kept after a partial fill.
func transmittedStagedCommitments(c *cashSweepCommitments, buys []stagedWorkingBuy) {
	for _, b := range buys {
		o := b.order
		ccy := normCcy(o.Currency)
		mult, ok := cashSweepMultiplier(strings.ToUpper(strings.TrimSpace(o.SecType)), o.Multiplier, ccy)
		amount := brokerOrderRemaining(o) * o.LimitPrice * mult
		if ccy == "" || !ok || o.OrderType != rpc.OrderTypeLMT || !positiveFinite(amount) || !finiteProtectionOptionPolicyValue(b.fee) || b.fee < 0 {
			c.Unknown[ccy] = fmt.Sprintf("a transmitted staged buy in %s has no bounded cash commitment", ccy)
			continue
		}
		c.ByCurrency[ccy] += amount + b.fee
	}
}

// stagedOrderEvents presents waiting staged orders to stockAddPending as the
// working orders they become on a person's Transmit, so a staged buy counts
// in the book as a working buy and a staged sale or option holds the Add as
// a working one does.
func stagedOrderEvents(staged []rpc.StagedOrder) []ibkrlib.OrderLifecycleEvent {
	out := make([]ibkrlib.OrderLifecycleEvent, 0, len(staged))
	for _, o := range staged {
		sec := "STK"
		if o.IsOption() {
			sec = "OPT"
		}
		q := float64(o.Quantity)
		out = append(out, ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: o.OrderID, ClientID: o.ClientID, ClientIDPresent: true,
			Account: o.Account, OrderRef: o.OrderRef, Symbol: o.Symbol, SecType: sec, ConID: o.ConID, Currency: o.Currency, Multiplier: o.Multiplier,
			Action: strings.ToUpper(strings.TrimSpace(o.Action)), OrderType: rpc.OrderTypeLMT, LimitPrice: o.LimitPrice, TIF: o.TIF,
			TotalQuantity: q, Remaining: q, Status: "PreSubmitted"})
	}
	return out
}

func stockAddPending(in *risk.StockAddInput, orders []ibkrlib.OrderLifecycleEvent, ledger map[string]cashSweepLedgerRow, contract rpc.ContractParams, scope stateio.BrokerScope) error {
	// Stops must be covered by filled shares, never by another pending buy.
	held := map[int]float64{}
	reservedSells := map[int]float64{}
	for _, n := range in.Rules.Names {
		if n.StockConID > 0 {
			held[n.StockConID] += n.StockQuantity
		}
	}
	for _, o := range orders {
		if !brokerOrderWorking(o) {
			continue
		}
		if o.Account == "" || !strings.EqualFold(o.Account, scope.Account) {
			return fmt.Errorf("order inventory includes another account")
		}
		if o.SecType != "STK" {
			return &stockAddProblem{kind: "unsupported", message: "pending non-stock risk cannot yet be included in equity Add"}
		}
		if o.Action == "SELL" {
			protective := slices.Contains([]string{"STP", "STP LMT", "TRAIL", "TRAIL LIMIT"}, o.OrderType)
			reservedSells[o.ConID] += brokerOrderRemaining(o)
			covered := brokerOrderRemaining(o) > 0 && positiveFinite(reservedSells[o.ConID]) && held[o.ConID] >= reservedSells[o.ConID]
			if !protective || !covered {
				return fmt.Errorf("a pending sale must resolve before adding stock")
			}
			if o.ConID == contract.ConID {
				in.StopQuantity += brokerOrderRemaining(o)
			}
			continue
		}
		if o.Action != "BUY" || o.SecType != "STK" || o.ConID <= 0 {
			return &stockAddProblem{kind: "unsupported", message: "pending non-stock risk cannot yet be included in equity Add"}
		}
		remaining := o.Remaining
		if remaining <= 0 {
			remaining = o.TotalQuantity - o.Filled
		}
		rate := ledger[o.Currency].ExchangeRate
		if !positiveFinite(remaining) || !positiveFinite(o.LimitPrice) || !positiveFinite(rate) || o.OrderType != "LMT" {
			return fmt.Errorf("pending purchase has no bounded stock exposure")
		}
		value := remaining * o.LimitPrice * rate
		in.StockValueBase += value
		if o.Symbol == contract.Symbol {
			if o.ConID != contract.ConID {
				return fmt.Errorf("pending purchase has a conflicting stock identity")
			}
			in.UnderlyingStockBase += value
			in.PendingQuantity += remaining
		}
		found := false
		for i := range in.Rules.Names {
			n := &in.Rules.Names[i]
			if n.Symbol != o.Symbol {
				continue
			}
			if n.HasStockLeg && n.StockConID != o.ConID {
				return fmt.Errorf("pending purchase has a conflicting held identity")
			}
			n.StockQuantity += remaining
			n.StockMark = max(n.StockMark, o.LimitPrice)
			n.StockFXToBase = new(rate)
			n.HasStockLeg = true
			n.StockConID = o.ConID
			n.StockSecType = "STK"
			n.UnderlyingSecType = "STK"
			n.ExposureBase += value
			n.MarketValueBase += value
			found = true
			break
		}
		if !found {
			in.Rules.Names = append(in.Rules.Names, risk.NameInput{Symbol: o.Symbol, StockConID: o.ConID, StockSecType: "STK", UnderlyingSecType: "STK", HasStockLeg: true, StockQuantity: remaining, StockMark: o.LimitPrice, StockFXToBase: new(rate), ExposureBase: value, ExposureBaseComplete: true, MarketValueBase: value})
		}
	}
	return nil
}

func (s *Server) stockAddEvidenceCurrent(ctx context.Context, ev *stockAddEvidence) bool {
	if s.testSeams.stockAddEvidenceForTest != nil {
		return true
	}
	if s.stockAddQueuedInstruction(s.currentBrokerStateScope(), ev.queueAdmission) {
		return false
	}
	if !s.orderPreviewBrokerAuthorityCurrent(ev.broker) || ev.broker.connector.PortfolioProjectionGeneration() != ev.portfolioGeneration {
		return false
	}
	now, ok := stockAddAccountMarkFrom(ev.broker.connector.AccountSummaryRaw())
	if !ok || !stockAddAccountMarkHolds(ev.account, now) {
		return false
	}
	return s.stockAddPolicyCurrent(ev.review) && s.stockAddOrdersHold(ctx, ev)
}

func (s *Server) stockAddPolicyCurrent(review rpc.AddReview) bool {
	mgr := s.policies.riskPolicies.snapshot()
	pol, status := s.activeRulebookPolicy()
	cash, cs := s.policies.protectionPolicies.Active()
	if review.RegimeStage != "" {
		// The stage's value decides, not when it was last republished.
		stage, carried := s.rulebookRegimeStage(pol, s.orderNow())
		if carried || stage.Bucket != review.RegimeStage {
			return false
		}
	}
	return mgr.policy != nil && mgr.status == rpc.RiskPolicyStatusActive && mgr.review != rpc.PolicyReviewUnreviewed && status.Status == "active" && status.Review != rpc.PolicyReviewUnreviewed && cs.Status == "active" && cs.Review != rpc.PolicyReviewUnreviewed && mgr.policy.FingerprintKey() == review.PolicyFingerprint && pol.FingerprintKey() == review.RulebookFingerprint && fingerprintProtectionPolicy(cash).Key == review.CashPolicyFingerprint
}

func (s *Server) stockAddRequired(draft rpc.OrderDraft, position rpc.OrderPositionImpact) bool {
	mgr := s.policies.riskPolicies.snapshot()
	return draft.Add != nil || (mgr.policy != nil && mgr.policy.PositionAdd != nil && mgr.policy.PositionAdd.AdmissionContract == risk.StockAddAdmissionV1 && draft.Contract.SecType == "STK" && draft.Action == rpc.OrderActionBuy && position.After > max(0, position.Before))
}

func (s *Server) validateStockAddDraft(ctx context.Context, draft rpc.OrderDraft, w rpc.OrderWhatIfResult) (stockAddEvidence, error) {
	ev := stockAddEvidence{}
	if draft.Contract.SecType != "STK" || draft.Action != rpc.OrderActionBuy || draft.OrderType != "LMT" || draft.TIF != "DAY" || draft.OutsideRTH || draft.StrategyGroup != nil || draft.Trail != nil {
		return ev, fmt.Errorf("equity Add supports single-stock regular-session DAY limit buys only")
	}
	var err error
	// The draft's own staged record, if it has one, is never its own pending
	// purchase (waitingStagedOrders).
	ctx = context.WithValue(ctx, stockAddJudgedRefKey{}, draft.OrderRef)
	ev, err = s.stockAddEvidence(ctx, rpc.AddParams{Contract: draft.Contract, LimitPrice: draft.LimitPrice, Quantity: draft.Quantity})
	if err != nil {
		return ev, err
	}
	fee, ok := cashSweepFeeUpper(&rpc.OrderPreviewResult{WhatIf: w}, draft.Contract.Currency)
	if !ok {
		return ev, fmt.Errorf("equity Add requires the exact draft's broker maximum commission")
	}
	ev.input.Fee = fee
	ev.input.Requested = draft.Quantity
	ev.input.BrokerMargin, err = stockAddWhatIfMargin(ev.input, w, draft.Quantity)
	if err != nil {
		return ev, err
	}
	plan := risk.CheckStockAdd(ev.input)
	if draft.Add != nil {
		// The owner confirmed these exact warning facts. Changed warnings need
		// another preview; a previous acknowledgement cannot cover new risk.
		if !slices.Equal(draft.Add.Plan.Warnings, plan.Warnings) {
			return ev, fmt.Errorf("add warnings changed; review and confirm again")
		}
	}
	if len(plan.Blockers) > 0 || plan.Quantity != draft.Quantity {
		return ev, fmt.Errorf("%s", addBlockerText(plan))
	}
	ev.review.Plan = plan
	if draft.Add != nil && (draft.Add.PolicyFingerprint != ev.review.PolicyFingerprint || draft.Add.RulebookFingerprint != ev.review.RulebookFingerprint || draft.Add.CashPolicyFingerprint != ev.review.CashPolicyFingerprint || draft.Add.Plan.Before != plan.Before) {
		return ev, fmt.Errorf("position or policy changed since the Add review; preview again")
	}
	if !s.stockAddEvidenceCurrent(ctx, &ev) {
		return ev, fmt.Errorf("stock addition evidence changed during review")
	}
	return ev, nil
}

// A value fingerprint also catches cash/margin-only updates that do not change
// structural positions. The raw account data never leaves the daemon.
func stockAddAccountFingerprint(broker *orderPreviewBrokerAuthority) string {
	if broker == nil || broker.connector == nil {
		return ""
	}
	raw := broker.connector.AccountSummaryRaw()
	if len(raw) == 0 {
		return ""
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (s *Server) stockAddQueuedInstruction(scope stateio.BrokerScope, admissions ...*ownerQueueAdmission) bool {
	if s.engines.tradeProposals == nil {
		return false
	}
	var admission *ownerQueueAdmission
	if len(admissions) > 0 {
		admission = admissions[0]
	}
	for _, q := range s.stockAddQueueRecords(scope, admission) {
		if q.liveIntent() && sameBrokerScope(q.scope(), scope) {
			return true
		}
	}
	return false
}

// stockAddHeldStocks consumes canonical position rows; broker request codes are a separate contract.
func stockAddHeldStocks(input *risk.StockAddInput, pos *rpc.PositionsResult, contract rpc.ContractParams, base string) error {
	for _, stock := range pos.Stocks {
		if stock.Quantity == 0 {
			continue
		}
		if !rpc.PositionQuotesAsStock(stock) {
			// Government debt has a separately evidenced issuer; corporate debt or
			// an unresolved instrument cannot silently disappear from issuer risk.
			government := stock.SecType == "BOND" && slices.ContainsFunc(pos.Bonds, func(b rpc.PositionBond) bool {
				return b.ConID == stock.ConID && b.Quantity == stock.Quantity && b.IssuerClass == rpc.BondIssuerGovernment && b.EvidenceIssuer != "" && b.EvidenceSource != ""
			})
			if government {
				continue
			}
			return &stockAddProblem{kind: "unsupported", message: fmt.Sprintf("cross-asset issuer concentration for held %s is not yet supported by equity Add", stock.SecType)}
		}
		// A holding the broker reports as terminal and values at zero carries
		// no exposure (defunctHolding, the shared verdict): it neither blocks
		// an Add nor counts.
		if defunctHolding(stock) {
			continue
		}
		rate, ok := positionBaseRate(stock, base)
		if !ok || stock.Stale || !positiveFinite(stock.Mark) {
			return fmt.Errorf("held %s has no current price or currency conversion, so the book's stock exposure cannot be measured; refresh, or reconcile that holding", nonEmptyString(stock.Symbol, "stock"))
		}
		value := math.Abs(stock.Quantity) * stock.Mark * rate
		input.StockValueBase += value
		if stock.Symbol == contract.Symbol {
			input.UnderlyingStockBase += value
			if stock.ConID != contract.ConID {
				return fmt.Errorf("another stock identity shares this symbol; exact underlying aggregation is required")
			}
			input.CurrentQuantity += stock.Quantity
		}
	}
	return nil
}
