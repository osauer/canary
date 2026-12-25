// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// BillSearch is a completed bill contract search for one currency
// (Phase B). Only a completed search with no line lets the fallback act.
type BillSearch struct {
	Completed bool
	Lines     int
}

// Input is everything the pure planner reads. The engine gathers
// it; tests build it directly.
type Input struct {
	OrderingPriority *string

	OperationalFunding                   *risk.CashSweepOperationalObservation
	CalibrationStudies                   []risk.CashSweepCalibrationStudy
	AccountReceiptAt, PositionsReceiptAt time.Time
	PlanningSessionEpoch                 uint64
	PlanningDaemonStartedAt              time.Time
	FundingEvidence                      *risk.CashSweepFundingEvidence
	EffectiveReserves                    map[string]float64
	BufferAllocations                    map[string]float64
	BaseCurrency                         string
	// Ledger holds every currency the account ledger reports; LedgerReason
	// is set when the ledger itself is unavailable.
	Ledger       map[string]LedgerRow
	LedgerReason string
	Settlement   Settlement
	// Flex projections remain diagnostic until complete activity evidence exists.
	FlexProjections map[string]*rpc.CashSweepSettlementProjection
	Commitments     Commitments
	// Holdings are the classified cash equivalents per currency;
	// Unclassified names why a currency's equivalents cannot be measured
	// (key "" applies to every currency).
	Holdings     map[string][]Holding
	Unclassified map[string]string
	BillSearch   map[string]BillSearch
	// NLVBase is the account's current net liquidation value in base
	// currency; nil when it cannot be read.
	NLVBase *float64
	// PlannedNeeds is cash Canary knows planned exercises or withdrawals
	// need (term c of the reserve).
	PlannedNeeds PlannedNeeds
}

// PlannedNeeds is the reserve's third term: base-currency cash that
// recorded, owner-approved plans will draw. Known false contributes 0 and
// Reason says why, plainly.
type PlannedNeeds struct {
	Known  bool
	Base   float64
	Reason string
}

// PlannedNeedsUnavailable is why the live engine's term c is 0:
// Canary holds no record of a planned draw it could count. Committed buys are
// not added here because they are already deducted from each currency's cash.
const PlannedNeedsUnavailable = "no planned exercises or withdrawals are recorded: an approved exercise goes to the broker at once, and a withdrawal is recorded only after it happens; working and armed buys are already deducted as committed"

// CurrencyPlan is one currency's verdict and, for invest or
// redeem, the order it asks for.
type CurrencyPlan struct {
	Status rpc.TradeProposalCashSweepCurrency
	Side   string
	// Band figures, valid once the state is past the unknown posture.
	Cash, Committed, Free, Pending, Rate float64
	// keep is the settlement float in force, BandKeep what the band keeps
	// (the base currency's reserve included), carry the reserve shortfall
	// this currency keeps before it invests, and tranche the retired native
	// minimum (0 unless written).
	Keep, BandKeep, Carry, Tranche float64
	keepKnown                      bool
	// sizing is the generation's reserve and order bounds, shared by every
	// currency; nil while a number is missing or NLV is unreadable.
	Sizing *rpc.CashSweepSizing
	// Invest.
	Instrument  string
	Rung        int
	TargetDays  int
	OrderAmount float64
	Quantity    int
	HeldToCap   bool
	// bill is the resolved bill (ResolveBills); nil until resolution
	// names one, and on a row built straight from the plan.
	Bill *rpc.TradeProposalCashSweepBill
	// interest is the broker's rates on the currency, from the ledger row.
	Interest *rpc.CashInterestRates
	// Redeem.
	Holding *Holding
	Gap     float64
	// CapUnits is the most units of the held equivalent one sale may sell
	// under max_order_notional.
	CapUnits int
	// Order sizing once resolution ran: units in the bill's order unit on
	// the line's grid (rules), the session its order fills in, and what
	// blocks a redemption the grid cannot size.
	Units    int
	Rules    *ibkrlib.BondOrderRules
	Session  *rpc.BondSession
	Blockers []rpc.TradingBlocker
}

// Plan is the pure result of one generation.
type Plan struct {
	Status     rpc.TradeProposalCashSweepStatus
	Currencies []CurrencyPlan
	// FeeRates is the broker fee per unit of face from the last accepted
	// WhatIf of each currency's instrument (FeeMemory), so
	// bill selection can weigh the fee before a preview.
	FeeRates map[string]float64
}

const MoneyEpsilon = 1e-6

// PlanFor measures every listed currency against the band. It
// generates no proposals.
func PlanFor(policy policyfiles.Protection, in Input, now time.Time) Plan {
	bucket := policy.Cash.Sweep
	mode := bucket.EffectiveMode()
	plan := Plan{Status: rpc.TradeProposalCashSweepStatus{
		OperationalFunding: risk.CloneCashSweepOperationalObservation(in.OperationalFunding),
		CalibrationStudies: risk.CloneCashSweepCalibrationStudies(in.CalibrationStudies),
		AccountReceiptAt:   in.AccountReceiptAt, PositionsReceiptAt: in.PositionsReceiptAt,
		PlanningSessionEpoch: in.PlanningSessionEpoch, PlanningDaemonStartedAt: in.PlanningDaemonStartedAt,
		Mode: mode, Shadow: mode == rpc.CashSweepModeShadow, Reason: in.LedgerReason,
		BaseCurrency: wording.Code(in.BaseCurrency), TaxReviewedAt: string(bucket.TaxReviewedAt), TaxReviewed: bucket != nil && bucket.TaxReviewedAt != "",
		NeedsYourNumber: bucket.MissingNumbers(), Currencies: []rpc.TradeProposalCashSweepCurrency{},
	}}
	sizing, sizingReason := sizingFor(bucket, in)
	if bucket != nil && bucket.MaxOrderNotional > 0 {
		plan.Status.MaxOrderNotionalBase = new(bucket.MaxOrderNotional)
		plan.Status.MinNetGainBase = bucket.MinNetGain
	}
	if bucket != nil && bucket.MinOrderNotional != nil {
		plan.Status.MinOrderNotionalBase = *bucket.MinOrderNotional
	}
	if sizing != nil {
		plan.Status.MaxOrderNotionalBase = new(sizing.MaxOrderBase)
	}
	applyReservePolicy(bucket, &in, &plan.Status, now)
	ccys := Currencies(bucket, in)
	byCcy := map[string]CurrencyPlan{}
	for _, ccy := range ccys {
		byCcy[ccy] = planCurrency(bucket, in, ccy, now, sizing, sizingReason, 0)
	}
	carryReserve(bucket, in, now, sizing, sizingReason, byCcy)
	plan.Status.Sizing = rpc.CloneCashSweepSizing(sizing)
	for _, ccy := range ccys {
		cp := byCcy[ccy]
		if bucket.ReserveDesign() && plan.Status.ReserveState != "ready" {
			cp.Side = ""
			if cp.Status.State == rpc.CashSweepStateInvest || cp.Status.State == rpc.CashSweepStateRedeem || cp.Status.State == rpc.CashSweepStateHold {
				cp.Status.State, cp.Status.Reason = rpc.CashSweepStateHold, plan.Status.ReserveReason
			}
			cp.Status.Free = nil
		}
		plan.Currencies = append(plan.Currencies, cp)
	}
	enforceFundedReserves(bucket, &plan)
	plan.Status.Borrowing = BorrowingFor(bucket, in, ccys)
	holdBorrowedBuys(&plan)
	priority, source := EffectivePriority(in.OrderingPriority, bucket)
	plan.Status.CurrencyPriority, plan.Status.CurrencyPrioritySource = priority, source
	orderByPriority(priority, &plan)
	for _, cp := range plan.Currencies {
		plan.Status.Currencies = append(plan.Status.Currencies, cp.Status)
	}
	return plan
}

// Currencies lists the currencies the status reports: every ledger
// currency and every currency holding an equivalent. While the ledger is
// unavailable the owner's declared tables are listed too, so the status says
// cash_unavailable instead of going quiet. An opted-in reserve policy always
// includes every declared currency: missing cash must not erase its reserve.
func Currencies(bucket *policyfiles.CashSweep, in Input) []string {
	set := map[string]bool{}
	for ccy := range in.Ledger {
		set[wording.Code(ccy)] = true
	}
	for ccy := range in.Holdings {
		set[wording.Code(ccy)] = true
	}
	for ccy := range in.Unclassified {
		set[wording.Code(ccy)] = true
	}
	if bucket != nil && (in.LedgerReason != "" || bucket.ReserveDesign()) {
		for ccy := range bucket.Currency {
			set[ccy] = true
		}
	}
	delete(set, "")
	return slices.Sorted(maps.Keys(set))
}

// planCurrency measures one currency against its band. sizing is
// the generation's reserve and order bounds (nil while a number is missing
// or net liquidation value is unreadable, with sizingReason); carry is the
// base reserve's shortfall, in this currency, kept before it invests.
func planCurrency(bucket *policyfiles.CashSweep, in Input, ccy string, now time.Time, sizing *rpc.CashSweepSizing, sizingReason string, carry float64) CurrencyPlan {
	cfg := bucket.ForCurrency(ccy)
	keep, keepKnown := bucket.KeepCashFor(ccy)
	fileKeep := keep
	if reserve, ok := in.EffectiveReserves[ccy]; ok {
		keep = reserve
	}
	tranche := 0.0
	if cfg.MinTranche != nil {
		tranche = *cfg.MinTranche
	}
	targets := rungTargets(cfg.MinMaturityDays, cfg.MaxMaturityDays, cfg.LadderRungs)
	cp := CurrencyPlan{Keep: keep, BandKeep: keep, Carry: carry, Tranche: tranche, keepKnown: keepKnown, Sizing: sizing, Status: rpc.TradeProposalCashSweepCurrency{
		Currency: ccy, Instruments: slices.Clone(cfg.Instruments), Fallback: cfg.Fallback,
		NeedsYourNumber: cfg.MissingNumbers(), KeepCash: keep, MinTranche: tranche,
		MinMaturityDays: cfg.MinMaturityDays, MaxMaturityDays: cfg.MaxMaturityDays, LadderRungs: cfg.LadderRungs,
	}}
	st := &cp.Status
	st.WebCashOriginalAsOf, st.SettledSourceKind = in.Ledger[ccy].WebCashOriginalAsOf, in.Ledger[ccy].SettledSourceKind
	st.KeepCash = fileKeep
	if !keepKnown {
		st.NeedsYourNumber = append(st.NeedsYourNumber, "keep_cash")
	}
	if reserve, ok := in.EffectiveReserves[ccy]; ok {
		st.EffectiveReserve, st.BufferAllocation = new(reserve), new(in.BufferAllocations[ccy])
		st.FundingNeed = new(in.FundingEvidence.FundingNative[ccy])
	}
	st.SettlementProjection = rpc.CloneCashSweepSettlementProjection(in.FlexProjections[ccy])
	st.Evidence = append(st.Evidence, flexCashProjectionEvidence(st.SettlementProjection)...)
	today := marketcal.UTCDay(now)

	// Figures first, so every state shows what was observed.
	row, inLedger := in.Ledger[ccy]
	cp.Interest = rpc.CloneCashInterestRates(row.Interest)
	cashKnown := in.LedgerReason == "" && inLedger && row.Observed && finite(row.TradeDate) &&
		row.ExchangeRate > 0 && finite(row.ExchangeRate)
	settlementReason := unknownReason(in.Settlement.Known, in.Settlement.Reason, in.Settlement.Unknown, ccy)
	commitReason := unknownReason(in.Commitments.Known, in.Commitments.Reason, in.Commitments.Unknown, ccy)
	brokerSettled := row.Settled != nil && finite(*row.Settled)
	if cashKnown {
		cp.Rate = row.ExchangeRate
		st.ExchangeRate, st.TradeDateCash = new(row.ExchangeRate), new(row.TradeDate)
		switch {
		case brokerSettled:
			// The broker's settled cash wins. Pending redemptions still come
			// from the journal; without it every unsettled net sale proceed
			// counts, which can only hold a redemption back.
			settled := *row.Settled
			cp.Pending = max(0, row.TradeDate-settled)
			if settlementReason == "" {
				cp.Pending = in.Settlement.EquivalentSales[ccy]
			}
			cp.Cash = min(row.TradeDate, settled)
			st.SettledCash, st.Cash, st.PendingRedemptions = new(settled), new(cp.Cash), new(cp.Pending)
			st.SettledCashSource = rpc.CashSweepSettledSourceBroker
		case settlementReason == "":
			settled := row.TradeDate - in.Settlement.SaleProceeds[ccy] + in.Settlement.PurchaseCosts[ccy]
			cp.Cash, cp.Pending = min(row.TradeDate, settled), in.Settlement.EquivalentSales[ccy]
			st.SettledCash, st.Cash, st.PendingRedemptions = new(settled), new(cp.Cash), new(cp.Pending)
			st.SettledCashSource = rpc.CashSweepSettledSourceJournal
		}
	}
	if commitReason == "" {
		cp.Committed = in.Commitments.ByCurrency[ccy]
		st.Committed = new(cp.Committed)
	}
	if sizing != nil && cp.Rate > 0 {
		// The reserve is held in the base currency first (rate 1 there); the
		// part keep_cash already holds is not kept twice.
		if ccy == wording.Code(sizing.BaseCurrency) {
			cp.BandKeep = max(keep, sizing.ReserveBase/cp.Rate)
			st.ReserveHeld = new(cp.BandKeep - keep)
		} else if carry > 0 {
			st.ReserveHeld = new(carry)
		}
	}
	if st.Cash != nil && st.Committed != nil {
		cp.Free = cp.Cash - cp.Committed - cp.BandKeep - carry
		st.Free = new(cp.Free)
	}
	unclassified := nonEmptyString(in.Unclassified[ccy], in.Unclassified[""])
	holdings := in.Holdings[ccy]
	faces := make([]float64, len(targets))
	if unclassified == "" {
		equivalents := 0.0
		for _, h := range holdings {
			if h.Instrument != policyfiles.SweepETF {
				days := marketcal.DaysUntil(today, h.Maturity)
				if days > policyfiles.SweepMaturityCeilingDays {
					continue
				}
				faces[nearestRung(targets, days)] += h.FaceValue
			}
			equivalents += h.MarketValue
		}
		st.CashEquivalents = new(equivalents)
	}
	if st.Cash != nil && st.CashEquivalents != nil {
		st.CashLike = new(*st.Cash + *st.CashEquivalents)
	}
	for k, target := range targets {
		st.Rungs = append(st.Rungs, rpc.TradeProposalCashSweepRung{Rung: k + 1, TargetDays: target, FaceValue: faces[k]})
	}

	plannable := policyfiles.SweepPlannable(cfg)
	switch {
	case slices.Equal(cfg.Instruments, []string{policyfiles.SweepNone}):
		st.State, st.Reason = rpc.CashSweepStateNoInstrument, fmt.Sprintf("no instrument is declared for %s; its cash stays cash", ccy)
		st.Rungs = nil
		return cp
	case !cashKnown:
		st.State, st.Reason = rpc.CashSweepStateCashUnavailable, cashReason(in, ccy, inLedger, row)
		return cp
	case settlementReason != "" && !brokerSettled:
		st.State, st.Reason = rpc.CashSweepStateSettlementUnknown, nonEmptyString(row.SettledReason, "the ledger carries no SettledCash for "+ccy+" and "+settlementReason)
		if st.SettlementProjection != nil {
			st.Reason = st.SettlementProjection.Reason
		}
		return cp
	case commitReason != "":
		st.State, st.Reason = rpc.CashSweepStateSettlementUnknown, commitReason
		return cp
	case unclassified != "":
		st.State, st.Reason = rpc.CashSweepStateEquivalentsUnclassified, unclassified
		return cp
	case len(bucket.MissingNumbers()) > 0:
		st.State, st.Reason = rpc.CashSweepStateNeedsYourNumber, "needs your number: "+strings.Join(bucket.MissingNumbers(), ", ")+" in [cash.sweep]; the sweep holds until you write it"
		return cp
	case len(plannable) == 0:
		st.State, st.Reason = rpc.CashSweepStateNeedsYourNumber, fmt.Sprintf("needs your number: %s in [cash.sweep.currency.%s]; the ETF is the only instrument declared", strings.Join(cfg.MissingNumbers(), ", "), ccy)
		return cp
	case !keepKnown:
		st.State, st.Reason = rpc.CashSweepStateNeedsYourNumber, fmt.Sprintf("needs your number: keep_cash in [cash.sweep.currency.%s] or [cash.sweep]; %s holds until you write it", ccy, ccy)
		return cp
	case sizing == nil:
		st.State, st.Reason = rpc.CashSweepStateHold, sizingReason
		return cp
	}

	available := cp.Cash - cp.Committed
	minimum := policyfiles.SweepMinimum(tranche, sizing.MinOrderBase, cp.Rate)
	switch {
	case in.Settlement.Known && cp.Pending > MoneyEpsilon:
		st.State, st.Reason = rpc.CashSweepStateHold, "pending bill-sale proceeds are restoring liquidity; do not reinvest before settlement"
	case available+cp.Pending < cp.BandKeep-MoneyEpsilon:
		planRedeem(&cp, sizing, cfg, holdings, now)
	// The live estimate never certifies Known, so the hold above never fires
	// in production. A bill sale the journal shows inside the settlement
	// window (the last business day), while the broker still reports
	// unsettled cash, holds a new purchase here, below the redeem case, so it
	// can stop a purchase and never a redemption. Unverified evidence may
	// hold a purchase; it never releases one.
	case cp.Pending > MoneyEpsilon && in.Settlement.EquivalentSales[ccy] > MoneyEpsilon:
		st.State, st.Reason = rpc.CashSweepStateHold, "pending bill-sale proceeds are restoring liquidity; do not reinvest before settlement"
	case cp.Free > minimum+MoneyEpsilon:
		planInvest(&cp, sizing, cfg, in, targets, faces, plannable)
	default:
		st.State = rpc.CashSweepStateHold
		st.Reason = fmt.Sprintf("within the band: free cash %s is not above the smallest order %s (min_order_notional %s), and cash less commitments %s is not below the %s it keeps; the cash stays cash",
			money(cp.Free, ccy), money(minimum, ccy), money(sizing.MinOrderBase, sizing.BaseCurrency), money(available+cp.Pending, ccy), money(cp.BandKeep, ccy))
	}
	return cp
}

// sizingFor computes the reserve and the order bounds in base
// currency from the file's numbers.
// Nil with no reason while a number is missing (the needs_your_number state
// says which); nil with a reason when a figure they need cannot be read, so
// the sweep holds rather than guess.
func sizingFor(bucket *policyfiles.CashSweep, in Input) (*rpc.CashSweepSizing, string) {
	if !bucket.On() || len(bucket.MissingNumbers()) > 0 {
		return nil, ""
	}
	base := wording.Code(in.BaseCurrency)
	if base == "" {
		return nil, "the account's base currency is unknown, so the reserve and order bounds cannot be computed; nothing is bought or sold"
	}
	sz := &rpc.CashSweepSizing{BaseCurrency: base, ReserveFloorBase: *bucket.ReserveFloorBase, ReservePctNLV: *bucket.ReservePctNLV,
		MinOrderBase: *bucket.MinOrderNotional, MaxOrderNotionalBase: bucket.MaxOrderNotional, MaxOrderPctNLV: *bucket.MaxOrderPctNLV,
		OrderStepBase: *bucket.OrderStepBase, TradingMaxNotionalExempt: bucket.BillsExempt()}
	nlv := 0.0
	if in.NLVBase != nil && positiveFinite(*in.NLVBase) {
		nlv = *in.NLVBase
		sz.NetLiquidationBase = new(nlv)
	} else if sz.ReservePctNLV > 0 || sz.MaxOrderPctNLV > 0 {
		return nil, "net liquidation value is unavailable, so reserve_pct_nlv and max_order_pct_nlv cannot be applied; the sweep holds: nothing is bought or sold"
	}
	sz.ReservePctNLVBase = sz.ReservePctNLV / 100 * nlv
	sz.ReserveBase, sz.ReserveBound = sz.ReserveFloorBase, rpc.CashSweepReserveBoundFloor
	if sz.ReservePctNLVBase > sz.ReserveBase+MoneyEpsilon {
		sz.ReserveBase, sz.ReserveBound = sz.ReservePctNLVBase, rpc.CashSweepReserveBoundPctNLV
	}
	planned := in.PlannedNeeds
	switch {
	case planned.Known && finite(planned.Base) && planned.Base >= 0:
		sz.PlannedNeedsKnown, sz.PlannedNeedsBase = true, planned.Base
		if planned.Base > sz.ReserveBase+MoneyEpsilon {
			sz.ReserveBase, sz.ReserveBound = planned.Base, rpc.CashSweepReserveBoundPlannedNeeds
		}
	case planned.Known:
		sz.PlannedNeedsReason = "the recorded planned needs are not a finite amount; they add nothing"
	default:
		sz.PlannedNeedsReason = nonEmptyString(planned.Reason, PlannedNeedsUnavailable)
	}
	sz.MaxOrderBase, sz.MaxOrderBound = sz.MaxOrderNotionalBase, rpc.CashSweepMaxOrderBoundNotional
	if pct := sz.MaxOrderPctNLV / 100 * nlv; pct > sz.MaxOrderBase+MoneyEpsilon {
		sz.MaxOrderBase, sz.MaxOrderBound = pct, rpc.CashSweepMaxOrderBoundPctNLV
	}
	return sz, ""
}

// carryReserve keeps the part of the reserve the base currency
// cannot hold in the other currencies before they invest: largest free cash
// (in base) first, each keeping what it can. Unknown base cash holds every
// other currency's buy, because the reserve cannot then be shown funded. A
// carried shortfall never makes another currency sell: the base currency
// redeems its own bills to restore the reserve.
func carryReserve(bucket *policyfiles.CashSweep, in Input, now time.Time, sizing *rpc.CashSweepSizing, sizingReason string, plans map[string]CurrencyPlan) {
	if sizing == nil || sizing.ReserveBase <= 0 {
		return
	}
	base := wording.Code(sizing.BaseCurrency)
	bp, ok := plans[base]
	known := ok && bp.Status.Cash != nil && bp.Status.Committed != nil && bp.Rate > 0
	shortfall := 0.0
	if known {
		shortfall = max(0, sizing.ReserveBase-(bp.Cash-bp.Committed+bp.Pending)*bp.Rate)
		sizing.ReserveShortfallBase = shortfall
	}
	var others []string
	for ccy, cp := range plans {
		if ccy != base && cp.Side == rpc.CashSweepSideInvest {
			others = append(others, ccy)
		}
	}
	slices.SortFunc(others, func(a, b string) int {
		if c := cmpFloatDesc(plans[a].Free*plans[a].Rate, plans[b].Free*plans[b].Rate); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	for _, ccy := range others {
		cp := plans[ccy]
		if !known {
			cp.Side = ""
			cp.Status.State = rpc.CashSweepStateHold
			cp.Status.Reason = fmt.Sprintf("the reserve is held in %s, whose cash is not known, so it cannot be shown funded; %s does not invest until it is", base, ccy)
			plans[ccy] = cp
			continue
		}
		if shortfall <= MoneyEpsilon {
			break
		}
		held := min(shortfall, max(0, cp.Free*cp.Rate))
		shortfall -= held
		plans[ccy] = planCurrency(bucket, in, ccy, now, sizing, sizingReason, held/cp.Rate)
	}
}

func cmpFloatDesc(a, b float64) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return 0
}

// planInvest sizes one buy: the free cash, held to max_order_notional
// at the ledger rate, into the rung that holds least face value. A held order
// below min_tranche is no order.
func planInvest(cp *CurrencyPlan, sizing *rpc.CashSweepSizing, cfg policyfiles.SweepCurrency, in Input, targets []int, faces []float64, plannable []string) {
	st := &cp.Status
	ccy := st.Currency
	instrument := plannable[0]
	if search := in.BillSearch[ccy]; search.Completed && search.Lines == 0 && policyfiles.SweepIsBill(instrument) {
		// Only a completed search with no line reaches past the bills: first
		// to a declared primary ETF, else to the fallback.
		instrument = ""
		for _, candidate := range plannable {
			if !policyfiles.SweepIsBill(candidate) {
				instrument = candidate
				break
			}
		}
		if instrument == "" && cfg.Fallback == policyfiles.SweepETF && len(cfg.MissingNumbers()) == 0 {
			instrument = policyfiles.SweepETF
		}
		if instrument == "" {
			st.State, st.Reason = rpc.CashSweepStateHold, fmt.Sprintf("the contract search found no %s bill line and no usable fallback is declared; the cash stays cash", ccy)
			return
		}
	}
	capCcy := sizing.MaxOrderBase / cp.Rate
	order := onStep(min(cp.Free, capCcy), sizing.OrderStepBase/cp.Rate, false)
	cp.HeldToCap = capCcy < cp.Free-MoneyEpsilon
	minimum := policyfiles.SweepMinimum(cp.Tranche, sizing.MinOrderBase, cp.Rate)
	if order < minimum-MoneyEpsilon {
		st.State = rpc.CashSweepStateHold
		if !cp.HeldToCap {
			st.Reason = fmt.Sprintf("free cash %s rounds down to %s on the order grid of %s, below the smallest order %s; nothing is swept",
				money(cp.Free, ccy), money(order, ccy), money(sizing.OrderStepBase, sizing.BaseCurrency), money(minimum, ccy))
			return
		}
		st.Reason = fmt.Sprintf("the order cap %s (%s) holds one order to %s, below the smallest order %s; nothing is swept",
			money(sizing.MaxOrderBase, sizing.BaseCurrency), sizing.MaxOrderBound, money(order, ccy), money(minimum, ccy))
		return
	}
	cp.Side, cp.Instrument, cp.OrderAmount = rpc.CashSweepSideInvest, instrument, order
	cp.Quantity = int(math.Floor(order + 1e-9))
	rung := 0
	for k := range faces {
		if faces[k] < faces[rung]-MoneyEpsilon {
			rung = k
		}
	}
	cp.Rung, cp.TargetDays = rung+1, targets[rung]
	st.State = rpc.CashSweepStateInvest
	measure := "face"
	if instrument == policyfiles.SweepETF {
		measure = "worth"
	}
	st.Reason = fmt.Sprintf("free cash %s is above the smallest order %s: buy %s %s of %s, rung %d (%d days)",
		money(cp.Free, ccy), money(minimum, ccy), money(float64(cp.Quantity), ccy), measure, instrument, cp.Rung, cp.TargetDays)
	if cp.HeldToCap {
		st.Reason += fmt.Sprintf("; the order cap %s holds this order, and the next cycle sweeps the rest", money(sizing.MaxOrderBase, sizing.BaseCurrency))
	}
}

// planRedeem sells the nearest maturity, or the ETF when no bill is
// held, to cover the gap below keep_cash, held to max_order_notional at the
// ledger rate like a buy (the next cycle sells the rest). A held bill that
// pays out before a sale today would settle makes the sale pointless.
//
// A redemption restores the reserve or keep_cash, so it is never held to the
// smallest order: it sells what the gap needs, on the bill's size grid.
func planRedeem(cp *CurrencyPlan, sizing *rpc.CashSweepSizing, cfg policyfiles.SweepCurrency, holdings []Holding, now time.Time) {
	today := marketcal.UTCDay(now)
	st := &cp.Status
	ccy := st.Currency
	keepWord := "keep_cash"
	if cp.BandKeep > cp.Keep+MoneyEpsilon {
		keepWord = "the reserve"
	}
	cp.Gap = cp.BandKeep - (cp.Cash - cp.Committed + cp.Pending)
	candidates := slices.Clone(holdings)
	slices.SortStableFunc(candidates, func(a, b Holding) int {
		// Bills first, nearest maturity first; the ETF (zero maturity) last.
		if a.Maturity.IsZero() != b.Maturity.IsZero() {
			if a.Maturity.IsZero() {
				return 1
			}
			return -1
		}
		if c := a.Maturity.Compare(b.Maturity); c != 0 {
			return c
		}
		return a.Row.ConID - b.Row.ConID
	})
	var pick *Holding
	for i := range candidates {
		if !candidates[i].Maturity.IsZero() && marketcal.DaysUntil(today, candidates[i].Maturity) > policyfiles.SweepMaturityCeilingDays {
			continue // not a cash equivalent
		}
		if candidates[i].Row.Quantity >= 1 && candidates[i].MarketValue > 0 {
			pick = &candidates[i]
			break
		}
	}
	if pick == nil {
		st.State = rpc.CashSweepStateHold
		st.Reason = fmt.Sprintf("cash less commitments is below %s %s by %s, and no cash equivalent in %s is held to redeem",
			keepWord, money(cp.BandKeep, ccy), money(cp.Gap, ccy), ccy)
		return
	}
	if !pick.Maturity.IsZero() {
		route := RouteFor(ccy, cfg, now)
		settles, reason := SettlementDate(ccy, route.Exchange, route.Days, route.ValidThrough, now)
		if reason != "" {
			st.State, st.Reason = rpc.CashSweepStateHold, "sale held: "+reason
			return
		}
		if !pick.Maturity.After(settles) {
			st.State = rpc.CashSweepStateHold
			st.Reason = fmt.Sprintf("cash less commitments is below %s %s by %s, but a held bill pays out on %s, before a sale today would settle",
				keepWord, money(cp.BandKeep, ccy), money(cp.Gap, ccy), pick.Maturity.Format(time.DateOnly))
			return
		}
	}
	held := int(math.Floor(pick.Row.Quantity + 1e-9))
	unit := pick.MarketValue / pick.Row.Quantity
	target := onStep(cp.Gap, sizing.OrderStepBase/cp.Rate, true)
	needed := min(int(math.Ceil(target/unit-1e-9)), held)
	cp.CapUnits = int(math.Floor(sizing.MaxOrderBase/cp.Rate/unit + 1e-9))
	if cp.CapUnits < 1 {
		st.State = rpc.CashSweepStateHold
		st.Reason = fmt.Sprintf("cash less commitments is below %s %s by %s, but the order cap %s holds one sale below one unit worth %s; nothing is sold",
			keepWord, money(cp.BandKeep, ccy), money(cp.Gap, ccy), money(sizing.MaxOrderBase, sizing.BaseCurrency), money(unit, ccy))
		return
	}
	cp.HeldToCap = cp.CapUnits < needed
	cp.Quantity = max(1, min(needed, cp.CapUnits))
	cp.Side, cp.Instrument, cp.Holding, cp.OrderAmount = rpc.CashSweepSideRedeem, pick.Instrument, pick, min(target, sizing.MaxOrderBase/cp.Rate)
	st.State = rpc.CashSweepStateRedeem
	what := "the declared ETF"
	if !pick.Maturity.IsZero() {
		what = "the bill maturing " + pick.Maturity.Format(time.DateOnly)
	}
	st.Reason = fmt.Sprintf("cash less commitments is below %s %s by %s: sell %d of %d of %s (a sale that restores cash is never held to the smallest order)",
		keepWord, money(cp.BandKeep, ccy), money(cp.Gap, ccy), cp.Quantity, held, what)
	if cp.HeldToCap {
		st.Reason += "; the order cap holds this sale, and the next cycle sells the rest"
	}
}

// onStep puts a sweep amount on the order grid (order_step_base,
// converted to the currency): down for a buy, up for a redemption, so the
// quantity holds while net liquidation value moves the reserve and the cap.
// A step <= 0, or an amount or step
// that is not finite, leaves the amount unchanged.
func onStep(amount, step float64, up bool) float64 {
	if !positiveFinite(step) || !finite(amount) {
		return amount
	}
	if up {
		return math.Ceil(amount/step-1e-9) * step
	}
	return math.Floor(amount/step+1e-9) * step
}

// unknownReason names why an input cannot vouch for ccy, or "".
func unknownReason(known bool, reason string, unknown map[string]string, ccy string) string {
	if !known {
		return nonEmptyString(reason, "unavailable")
	}
	return nonEmptyString(unknown[ccy], unknown[""])
}

func cashReason(in Input, ccy string, inLedger bool, row LedgerRow) string {
	switch {
	case in.LedgerReason != "":
		return in.LedgerReason
	case !inLedger:
		return fmt.Sprintf("the account ledger has no %s row; its cash is unavailable, not zero", ccy)
	case !row.Observed:
		return fmt.Sprintf("the account ledger's %s row carries no cash balance", ccy)
	default:
		return fmt.Sprintf("the account ledger has no exchange rate for %s, so max_order_notional cannot be compared", ccy)
	}
}

// rungTargets spreads the ladder's target maturities evenly from
// min to max days (O2). A single rung targets max.
func rungTargets(minDays, maxDays, rungs int) []int {
	if rungs <= 1 {
		return []int{maxDays}
	}
	out := make([]int, rungs)
	for k := range rungs {
		out[k] = minDays + int(math.Round(float64(k*(maxDays-minDays))/float64(rungs-1)))
	}
	return out
}

// nearestRung is the rung whose target is nearest days; a tie goes
// to the shorter rung.
func nearestRung(targets []int, days int) int {
	best := 0
	for k, target := range targets {
		if absInt(target-days) < absInt(targets[best]-days) {
			best = k
		}
	}
	return best
}

func absInt(v int) int {
	return max(v, -v)
}

// SizingDetail is the row's one-line account of the reserve and the
// order bounds, for example "kept as cash: 20,000 EUR (10% of NLV)".
func SizingDetail(sz rpc.CashSweepSizing) string {
	var why string
	switch sz.ReserveBound {
	case rpc.CashSweepReserveBoundPctNLV:
		why = fmt.Sprintf("%s%% of NLV %s", strconv.FormatFloat(sz.ReservePctNLV, 'f', -1, 64), money(derefFloat(sz.NetLiquidationBase), sz.BaseCurrency))
	case rpc.CashSweepReserveBoundPlannedNeeds:
		why = "planned exercises and withdrawals"
	default:
		why = "the reserve floor"
	}
	maxWhy := "max_order_notional"
	if sz.MaxOrderBound == rpc.CashSweepMaxOrderBoundPctNLV {
		maxWhy = strconv.FormatFloat(sz.MaxOrderPctNLV, 'f', -1, 64) + "% of NLV"
	}
	out := fmt.Sprintf("kept as cash: %s (%s), held in %s; orders from %s to %s (%s)",
		money(sz.ReserveBase, sz.BaseCurrency), why, sz.BaseCurrency, money(sz.MinOrderBase, sz.BaseCurrency), money(sz.MaxOrderBase, sz.BaseCurrency), maxWhy)
	if !sz.PlannedNeedsKnown {
		out += "; planned needs add nothing: " + sz.PlannedNeedsReason
	}
	return out
}
