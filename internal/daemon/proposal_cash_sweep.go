// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The cash sweep (internal-docs/design/cash-sweep.md).
//
// The plan is worked out in cashplan: what is free in each currency, and the
// bill to buy or to sell. This file reads its inputs and makes proposals of it.
//
// Held bills are classified in bond_directory.go and orders built in
// cash_sweep_orders.go: an active row is an ordinary proposal whose
// BOND LMT DAY order is previewed under every existing gate and submitted on
// the owner's approval, or by the daemon after the full veto window when the
// owner lists cash_sweep under [cash] pre_authorised. Settled cash comes
// from the broker's per-currency $LEDGER SettledCash field. The order journal
// carries an unverified estimate only; without the broker observation the
// sweep holds. The tax review is advisory: an unreviewed sweep adds a detail
// line and blocks nothing.

// cashSweepProposals is the bucket's generation: the typed status and its
// rows. Nil, nil while the bucket is not enabled.
func (e *proposalEngine) cashSweepProposals(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalCashSweepStatus) {
	if !policy.Cash.Sweep.On() || e.underOpenD() {
		return nil, nil
	}
	plan := cashplan.PlanFor(policy, e.cashSweepInput(ctx, policy, acct, pos, scope, now), now)
	// An invest row exists only for a bill confirmed by contract details and
	// a quote and sized on its grid; a redemption reads its held bill's grid.
	plan.FeeRates = e.sweepFees.Snapshot()
	cashplan.ResolveBills(ctx, e.cashSweepBillSourceFor(), policy.Cash.Sweep, &plan, now)
	var out []rpc.TradeProposal
	for _, cp := range plan.Currencies {
		if cp.Side == "" || (cp.Side == rpc.CashSweepSideInvest && cp.Bill == nil) {
			continue
		}
		p := cashSweepRow(policy, status, sources, now, plan, cp)
		if e.isIgnored(scope, p.Key) {
			continue
		}
		e.applyBillUnitLatch(&p)
		out = append(out, p)
	}
	st := plan.Status
	st.Rows = len(out)
	if err := e.persistCashSweepTrace(ctx, policy, sources, scope, now, &st); err != nil {
		st.TraceState = "unavailable"
		if policy.Cash.Sweep.ReserveDesign() {
			out, st.Rows = nil, 0
			st.Reason = "decision_trace_unavailable: sweep held until SQLite audit is available"
			for i := range st.Currencies {
				st.Currencies[i].State, st.Currencies[i].Reason = rpc.CashSweepStateHold, st.Reason
			}
		}
	}
	return out, &st
}

// cashSweepRow builds one sweep proposal. Every row waits the full veto
// window. An invest row buys its resolved bill in the bill's order unit; a
// redemption sells the held equivalent in the position's unit. A row built
// without resolution (no bill) is blocked: there is nothing to order.
func cashSweepRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, plan cashplan.Plan, cp cashplan.CurrencyPlan) rpc.TradeProposal {
	bucket := policy.Cash.Sweep
	cfg := bucket.ForCurrency(cp.Status.Currency)
	sizing := cp.Sizing
	if sizing == nil {
		sizing = &rpc.CashSweepSizing{}
	}
	ccy := cp.Status.Currency
	route := cashplan.RouteFor(ccy, cfg, now)
	block := &rpc.TradeProposalCashSweep{
		PriorityRank: cp.Status.PriorityRank,
		Mode:         plan.Status.Mode, Side: cp.Side, Currency: ccy, Instrument: cp.Instrument, OrderAmount: cp.OrderAmount,
		Cash: cp.Cash, Committed: cp.Committed, KeepCash: cp.Keep, Free: cp.Free, MinTranche: cp.Tranche,
		MinOrderNotionalBase: sizing.MinOrderBase, MinNetGainBase: bucket.MinNetGain,
		ReserveHeld: cp.BandKeep - cp.Keep + cp.Carry, Sizing: rpc.CloneCashSweepSizing(cp.Sizing),
		CashInterest:   cashinterest.CreditSide(cp.Interest, ccy),
		SettlementDays: route.Days, SettlementExchange: route.Exchange, SettlementValidThrough: route.ValidThrough, SettlementSource: route.Source,
		Session: rpc.CloneBondSession(cp.Session),
	}
	var p rpc.TradeProposal
	details := []string{fmt.Sprintf("cash %s (the lower of trade-date %s and settled %s) · committed %s · keep_cash %s · reserve held here %s · free %s",
		proposalrow.FormatMoney(cp.Cash, ccy), proposalrow.FormatMoney(derefFloat(cp.Status.TradeDateCash), ccy), proposalrow.FormatMoney(derefFloat(cp.Status.SettledCash), ccy),
		proposalrow.FormatMoney(cp.Committed, ccy), proposalrow.FormatMoney(cp.Keep, ccy), proposalrow.FormatMoney(cp.BandKeep-cp.Keep+cp.Carry, ccy), proposalrow.FormatMoney(cp.Free, ccy))}
	if cp.Sizing != nil {
		details = append(details, cashplan.SizingDetail(*cp.Sizing))
	}
	var blockers []rpc.TradingBlocker
	switch cp.Side {
	case rpc.CashSweepSideInvest:
		details = append(details, cashinterest.CreditWords(block.CashInterest, ccy))
		block.Rung, block.TargetDays = cp.Rung, cp.TargetDays
		block.MinMaturityDays, block.MaxMaturityDays = cfg.MinMaturityDays, cfg.MaxMaturityDays
		block.MaxOrderNotionalBase, block.ExchangeRate, block.HeldToCap = sizing.MaxOrderBase, cp.Rate, cp.HeldToCap
		b := cp.Bill
		if b == nil {
			p = cashSweepProposal(policy, status, sources, now, cashSweepInvestContract(cfg, ccy, cp.Instrument), cashSweepKey(ccy, rpc.CashSweepSideInvest, cp.Instrument, 0),
				rpc.OrderActionBuy, cp.Quantity, cp.Quantity, 0, rpc.OrderPositionEffectOpen, cp.Status.Reason)
			blockers = append(blockers, rpc.TradingBlocker{Code: rpc.CashSweepStateInstrumentUnresolved,
				Message: "no bill was confirmed by contract details and a quote this cycle, so there is nothing to order",
				Action:  "Refresh proposals; the sweep names a bill once one resolves and quotes."})
			blockers = append(blockers, cp.Blockers...)
			break
		}
		blockers = append(blockers, cp.Blockers...)
		conv := bondline.ConventionOf(b.Instrument)
		block.Bill = rpc.CloneCashSweepBill(b)
		block.Instrument = b.Instrument
		block.QuantityUnit = conv.QuantityUnit
		block.FaceValue = float64(cp.Units) * conv.FacePerUnit
		if b.Price != nil {
			block.EstimatedCost = block.FaceValue * *b.Price / 100
		}
		if block.Session == nil {
			block.Session = rpc.CloneBondSession(b.Session)
		}
		contract := rpc.ContractParams{ConID: b.ConID, Symbol: nonEmptyString(b.Symbol, nonEmptyString(b.CUSIP, b.ISIN)), SecType: ibkrlib.BillOrBondSecType(b.SecType), Exchange: "SMART", Currency: ccy}
		// The key binds the bill: a preview or submit of this key buys the
		// bill the owner saw, never another the next cycle names.
		p = cashSweepProposal(policy, status, sources, now, contract, cashSweepKey(ccy, rpc.CashSweepSideInvest, cp.Instrument, b.ConID),
			rpc.OrderActionBuy, cp.Units, cp.Units, 0, rpc.OrderPositionEffectOpen, cp.Status.Reason)
		p.Notional = block.EstimatedCost
		details = append(details, fmt.Sprintf("rung %d of %d targets %d days; the bill must mature in %d–%d days", cp.Rung, cfg.LadderRungs, cp.TargetDays, cfg.MinMaturityDays, cfg.MaxMaturityDays))
		if cp.HeldToCap {
			details = append(details, fmt.Sprintf("order held to %s by the order cap %s (%s) at %.4f; the next cycle sweeps the rest",
				proposalrow.FormatMoney(cp.OrderAmount, ccy), proposalrow.FormatMoney(sizing.MaxOrderBase, nonEmptyString(plan.Status.BaseCurrency, "base")), sizing.MaxOrderBound, cp.Rate))
		}
		quote := "live"
		if !b.QuoteFresh {
			reason := ""
			if b.Quote != nil {
				reason = b.Quote.StaleReason
			}
			quote = "stale: " + nonEmptyString(reason, "not a live bid or ask")
		}
		details = append(details, fmt.Sprintf("bill %s (%s) matures %s (%d days); quoted %s per 100 of face (%s, %s)",
			cashplan.BillName(*b), b.Instrument, b.Maturity, b.DaysToMaturity, cashplan.FormatBillPrice(b.Price), nonEmptyString(b.PriceSource, "no price"), quote))
		details = append(details, cashplan.BillMaturityDetail(*b))
		details = append(details, fmt.Sprintf("buy %d × %s = %s of face, about %s at that price; the preview prices a limit on the bill's %s tick from a live bid and ask",
			cp.Units, conv.QuantityUnit, proposalrow.FormatMoney(block.FaceValue, ccy), proposalrow.FormatMoney(block.EstimatedCost, ccy), formatBillTick(b.MinTick)))
	case rpc.CashSweepSideRedeem:
		h := cp.Holding
		held := int(math.Floor(h.Row.Quantity + 1e-9))
		qty := cp.Quantity
		if cp.Units > 0 {
			qty = cp.Units
		}
		effect := rpc.OrderPositionEffectReduce
		if qty >= held {
			effect = rpc.OrderPositionEffectClose
		}
		block.QuantityUnit = rpc.CashSweepQuantityPosition
		block.RedemptionTarget = cp.Gap
		block.MaxOrderNotionalBase, block.ExchangeRate, block.HeldToCap = sizing.MaxOrderBase, cp.Rate, cp.HeldToCap
		if !h.Maturity.IsZero() {
			block.MaturityDate = h.Maturity.Format(time.DateOnly)
			block.MaturitySource, block.MaturitySourceAsOf = h.Bond.MaturitySource, h.Bond.MaturitySourceAsOf
			block.CUSIP, block.ISIN = h.Bond.CUSIP, h.Bond.ISIN
			block.ResolutionSource = h.Bond.ResolutionSource
		}
		contract := cashSweepHoldingContract(h.Row)
		p = cashSweepProposal(policy, status, sources, now, contract, cashSweepKey(ccy, rpc.CashSweepSideRedeem, h.Instrument, h.Row.ConID),
			rpc.OrderActionSell, qty, cashplan.SaleLimit(held, cp.CapUnits, cp.Rules), h.Row.Quantity, effect, cp.Status.Reason)
		if mark := h.MarketValue / h.Row.Quantity; mark > 0 {
			p.Notional = mark * float64(qty)
		}
		if cp.Rules != nil && qty != cp.Quantity {
			details = append(details, fmt.Sprintf("the sale of %d is rounded to %d on the bill's size grid (minimum %d, step %d)", cp.Quantity, qty, cp.Rules.Minimum(), cp.Rules.Step()))
		}
		details = append(details, fmt.Sprintf("pending redemptions %s count toward the cash kept until they settle", proposalrow.FormatMoney(cp.Pending, ccy)))
		blockers = append(blockers, cp.Blockers...)
	}
	if s := block.Session; s != nil && len(s.Windows) > 0 {
		details = append(details, fmt.Sprintf("the order fills in the %s session (%s)", s.Label, cashSweepSessionSource(s.Source)))
	}
	if bucket.TaxReviewedAt == "" {
		details = append(details, rpc.CashSweepTaxUnreviewedDetail)
	}
	details = append(details, "waits the full veto window: a sweep is never a stop")
	p.CashSweep = block
	blockers = append(blockers, cashSweepCalendarBlockers(block, p.Contract.Exchange, now)...)
	p.Details = details
	p.Shadow = plan.Status.Shadow
	p.NeverSkipVeto = true
	if cp.Side == rpc.CashSweepSideRedeem && cp.Holding.Row.Stale {
		cashSweepBlock(&p, rpc.TradingBlocker{Code: rpc.CashSweepBlockerFreshQuote, Message: "the held position's mark is stale, so the sale cannot be sized or priced",
			Action: "Refresh during the instrument's session so the mark is current."})
	}
	if cp.Side == rpc.CashSweepSideInvest && cp.Bill != nil && !cp.Bill.QuoteFresh {
		cashSweepBlock(&p, rpc.TradingBlocker{Code: rpc.CashSweepBlockerFreshQuote, Message: "the bill's quote is not a live bid or ask, so the buy cannot be priced",
			Action: "Refresh during the bill's trading session so the quote is live."})
	}
	for _, b := range blockers {
		cashSweepBlock(&p, b)
	}
	if p.Shadow {
		// In front of every other blocker: the mode is the first thing a
		// reader must know about the row.
		p.Blockers = append([]rpc.TradingBlocker{cashSweepShadowBlocker()}, p.Blockers...)
	}
	return p
}

// cashSweepSessionSource words where a bill session's hours came from.
func cashSweepSessionSource(source string) string {
	switch source {
	case rpc.BondSessionSourceLiquidHours:
		return "the contract's liquid hours"
	case rpc.BondSessionSourceTradingHours:
		return "the contract's trading hours"
	}
	return "assumed hours: the contract details carried none"
}

func formatBillTick(v *float64) string {
	if v == nil {
		return "minimum"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

// cashSweepProposal is the contract-based counterpart of proposalrow.New: an
// invest row names an instrument Canary has not resolved to a held position.
func cashSweepProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, contract rpc.ContractParams, key, action string, qty, maxQty int, positionQty float64, effect, reason string) rpc.TradeProposal {
	return rpc.TradeProposal{
		Key: key, State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketCashSweep,
		Symbol: contract.Symbol, SecType: contract.SecType, Action: action, Quantity: qty, MaxQuantity: maxQty,
		PositionQuantity: positionQty, PositionEffect: effect, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay,
		Contract: contract, Reason: reason, PolicyID: policy.PolicyID, PolicyVersion: policy.PolicyVersion,
		PolicyFingerprint: status.Fingerprint, SourceFingerprints: sources, CreatedAt: now,
	}
}

// cashSweepInvestContract names what an invest row would buy before a bill
// resolves (a row built straight from the plan, blocked): the vocabulary
// instrument, or the owner's ETF declaration.
func cashSweepInvestContract(cfg policyfiles.SweepCurrency, ccy, instrument string) rpc.ContractParams {
	if instrument == policyfiles.SweepETF {
		return rpc.ContractParams{Symbol: cfg.ETFSymbol, SecType: "STK", Exchange: "SMART", PrimaryExch: cfg.ETFExchange, Currency: ccy}
	}
	return rpc.ContractParams{Symbol: strings.ToUpper(instrument), SecType: bondline.InstrumentSecTypes(instrument)[0], Exchange: "SMART", Currency: ccy}
}

// cashSweepHoldingContract is the held equivalent a redemption sells, by
// contract id. A bill keeps its own BILL or BOND type.
func cashSweepHoldingContract(row rpc.PositionView) rpc.ContractParams {
	if ibkrlib.IsBillOrBond(row.SecType) {
		c := orderbook.HeldContract(row, ibkrlib.BillOrBondSecType(row.SecType))
		c.Exchange = nonEmptyString(row.Exchange, "SMART")
		return c
	}
	return orderbook.HeldContract(row, orderbook.WireSecType(row.SecType))
}

// cashSweepKey is a sweep row's stable key: currency, side, the planned
// instrument and the contract it trades (the resolved bill of an invest row,
// the held line of a redemption). An invest row keeps its key while the rung
// it targets moves and changes it when the bill does.
func cashSweepKey(ccy, side, instrument string, conID int) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{rpc.TradeProposalBucketCashSweep, ccy, side, instrument, strconv.Itoa(conID)}, "|")))
	return rpc.TradeProposalBucketCashSweep + ":" + hex.EncodeToString(sum[:8])
}

func cashSweepBlock(p *rpc.TradeProposal, blocker rpc.TradingBlocker) {
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = appendTradingBlockerOnce(p.Blockers, blocker)
}

func cashSweepShadowBlocker() rpc.TradingBlocker {
	return rpc.TradingBlocker{
		Code:    "shadow_mode",
		Message: "the cash sweep runs in shadow mode; this row is listed for observation and cannot be previewed or submitted",
		Action:  "Set mode = \"active\" under [cash.sweep] and bump policy_version to make these rows ordinary proposals.",
	}
}

func derefFloat(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// cashSweepCounts counts the sweep's rows and the shadow subset.
func cashSweepCounts(proposals []rpc.TradeProposal) (rows, shadow int) {
	for _, p := range proposals {
		if p.Bucket != rpc.TradeProposalBucketCashSweep {
			continue
		}
		rows++
		if p.Shadow {
			shadow++
		}
	}
	return rows, shadow
}

// cashSweepInput gathers the planner's inputs for the connected scope.
func (e *proposalEngine) cashSweepInput(ctx context.Context, policy policyfiles.Protection, acct *rpc.AccountResult, pos *rpc.PositionsResult, scope stateio.BrokerScope, now time.Time) cashplan.Input {
	in := cashplan.Input{}
	if e.server != nil {
		in.OrderingPriority = e.server.policies.platformSettings.currentCashSweepPriority()
	}
	if acct != nil && acct.Authority != nil {
		in.AccountReceiptAt = acct.Authority.AsOf
	}
	if pos != nil && pos.Authority != nil {
		in.PositionsReceiptAt = pos.Authority.AsOf
	}
	in.PlanningDaemonStartedAt = e.startedAt
	if e.server != nil {
		e.server.mu.Lock()
		in.PlanningSessionEpoch = e.server.connectorEpoch
		e.server.mu.Unlock()
	}
	in.Settlement = e.cashSweepSettlement(scope, now)
	in.Commitments = e.cashSweepCommitments(ctx, scope)
	// Broker reads can finish after the refresh's planning timestamp. Check
	// cash at consumption time, retaining now for the planning day/calendar.
	cashNow := now
	if e.server != nil {
		cashNow = e.server.nowUTC()
	}
	cashplan.ReadCash(&in, policy.Cash.Sweep, acct, pos, cashNow)
	in.NLVBase = cashplan.NetLiquidation(acct)
	in.PlannedNeeds = cashplan.PlannedNeeds{Reason: cashplan.PlannedNeedsUnavailable}
	cashplan.DropPreFillCash(acct, accountDataScope(scope), &in, cashNow, func() (time.Time, error) { return e.server.cashLedgerFillCutoff(scope) })
	e.attachFlexCashProjections(ctx, policy.Cash.Sweep, acct, scope, &in)
	if policy.Cash.Sweep.ReserveDesign() {
		in.OperationalFunding, in.CalibrationStudies = e.observeCashSweepFunding(acct, pos, scope, in, cashNow)
	}
	return in
}

// cashSweepSettlement retains the journal's settlement estimate, but it
// cannot certify settled cash: the journal lacks actual settlement dates,
// settlement-calendar authority and complete account-wide fill coverage.
// Only a broker SettledCash observation can currently admit a sweep.
func (e *proposalEngine) cashSweepSettlement(scope stateio.BrokerScope, now time.Time) cashplan.Settlement {
	since := cashplan.SettlementWindowStart(now)
	if e == nil || e.server == nil {
		return cashplan.Settlement{Since: since, Reason: "no order journal is attached; settled cash is unknown"}
	}
	if started := e.server.startedAt; started.IsZero() || started.After(since) {
		reason := fmt.Sprintf("Canary's order journal covers fills only since the daemon started (%s), inside the settlement estimate window from %s; it cannot prove settled cash, which requires a broker SettledCash observation",
			started.UTC().Format(time.RFC3339), since.Format(time.DateOnly))
		// Even after a restart inside the window, still read the persistent
		// order journal so settling bill sales recorded there continue to hold
		// new purchases (unverified evidence may hold, never release).
		if views, eventsByKey, err := e.server.loadOrderViews(); err == nil {
			estimate := cashplan.SettlementFrom(views, eventsByKey, scope, since)
			estimate.Known = false
			estimate.Reason = reason
			return estimate
		}
		return cashplan.Settlement{Since: since, Reason: reason}
	}
	views, eventsByKey, err := e.server.loadOrderViews()
	if err != nil {
		reason := "the order journal is unreadable, so fills in the settlement window are unknown"
		if errors.Is(err, errOrderJournalAbsent) {
			reason = "this build keeps no order journal, so fills in the settlement window are unknown"
		}
		return cashplan.Settlement{Since: since, Reason: reason}
	}
	estimate := cashplan.SettlementFrom(views, eventsByKey, scope, since)
	estimate.Known = false
	estimate.Reason = "the order journal has no verified settlement dates or complete account-wide fill coverage; settled cash requires a broker SettledCash observation"
	return estimate
}

// cashSweepCommitments sums what working buy orders (every client, from the
// broker's complete open-order inventory) and armed queued buys hold per
// currency.
func (e *proposalEngine) cashSweepCommitments(ctx context.Context, scope stateio.BrokerScope) cashplan.Commitments {
	if e == nil || e.server == nil || ctx == nil {
		return cashplan.Commitments{Reason: "no broker open-order inventory is attached; commitments are unknown"}
	}
	snapshot, snapScope, err := e.server.brokerOpenOrderInventory(ctx, false)
	if err != nil || !sameBrokerScope(snapScope, scope) {
		return cashplan.Commitments{Reason: "complete, current open-order inventory from every client is unavailable, so committed cash is unknown"}
	}
	journal, err := e.server.readOrderJournal()
	if err != nil {
		return cashplan.Commitments{Reason: "durable commission evidence is unavailable, so fee-inclusive commitments are unknown"}
	}
	e.server.mu.Lock()
	ep := e.server.endpoint
	e.server.mu.Unlock()
	endpoint := e.server.tradingStatus(ep).Endpoint
	// Staged buys commit cash as working ones do (commitmentsWithStaged).
	commitments, _, err := e.server.commitmentsWithStaged(snapshot.Orders, e.queued.list(), scope, journal, e.clock(), endpoint, "")
	if err != nil {
		return cashplan.Commitments{Reason: "the record of orders Canary staged in TWS cannot be read, so committed cash is unknown"}
	}
	return commitments
}

// queuedBuys lists the queue's buys for scope that are armed, held or sending.
func queuedBuys(queued []queuedAuthRecord, scope stateio.BrokerScope) []cashplan.QueuedBuy {
	var out []cashplan.QueuedBuy
	for _, rec := range queued {
		if !rec.liveIntent() || !sameBrokerScope(rec.scope(), scope) || !strings.EqualFold(rec.Terms.Action, rpc.OrderActionBuy) {
			continue
		}
		out = append(out, cashplan.QueuedBuy{Currency: normCcy(nonEmptyString(rec.Terms.Currency, rec.Terms.Contract.Currency)), SecType: rec.Terms.Contract.SecType,
			Multiplier: rec.Terms.Contract.Multiplier, MaxQuantity: rec.Terms.MaxQuantity, WorstPrice: rec.Terms.WorstPrice})
	}
	return out
}
