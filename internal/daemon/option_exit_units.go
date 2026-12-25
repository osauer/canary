// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A multi-leg unit is one virtual position: every current strategy, whatever
// its source, and every ambiguous underlying. Its exit rules read the unit's
// net premium paid against its net close value at fresh leg quotes, never one
// leg alone, so no leg of a spread is ever sold on its own and no leg needs an
// owner declaration. A unit closes through the strategy workflow or at the
// broker; a single-leg proposal order cannot carry it.

const (
	optionExitUnitExitManagement = "unit"
	optionExitUnitProfitTake     = risk.OptionExitActionProfitTake
	optionExitUnitMethod         = "unit_net_close_value_vs_net_debit"
)

type optionExitUnitLeg struct {
	row   rpc.PositionView
	ratio int
}

type optionExitUnit struct {
	id         string
	revision   int64
	underlying string
	kind       string
	name       string
	source     string
	units      int
	comboRoute bool
	legs       []optionExitUnitLeg
}

// optionExitUnitsFromBook lists the units the exit engine evaluates. A current
// strategy whose legs are all resolved as independent exits is left to the
// per-leg rules; a strategy whose legs drifted from the book is skipped rather
// than evaluated on stale ratios. Legs of an ambiguous underlying not already
// in a strategy form one unit of their own.
func optionExitUnitsFromBook(pos *rpc.PositionsResult, grouped map[int]bool, ambiguous map[string]bool) []optionExitUnit {
	if pos == nil {
		return nil
	}
	rows := map[int]rpc.PositionView{}
	for _, row := range pos.Options {
		if row.ConID > 0 && row.Quantity != 0 && !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
			rows[row.ConID] = row
		}
	}
	var out []optionExitUnit
	covered := map[int]bool{}
	for _, strategy := range pos.Strategies {
		if strategy.Status != rpc.PositionStrategyStatusCurrent || len(strategy.Legs) < 2 {
			continue
		}
		unit := optionExitUnit{id: strategy.ID, revision: strategy.Revision, underlying: normSym(strategy.Underlying), kind: strategy.Kind, name: strategy.Name, source: strategy.Source, units: strategy.Units, comboRoute: true}
		ok, inScope := true, false
		for _, leg := range strategy.Legs {
			row, found := rows[leg.Contract.ConID]
			if !found || covered[row.ConID] || leg.Ratio == 0 || (leg.Ratio > 0) != (row.Quantity > 0) ||
				unit.units <= 0 || math.Abs(row.Quantity-float64(leg.Ratio*unit.units)) > 1e-9 {
				ok = false
				break
			}
			inScope = inScope || grouped[row.ConID]
			unit.legs = append(unit.legs, optionExitUnitLeg{row: row, ratio: leg.Ratio})
		}
		if !ok || !inScope {
			continue
		}
		for _, leg := range unit.legs {
			covered[leg.row.ConID] = true
		}
		out = append(out, unit)
	}
	for underlying := range ambiguous {
		var legs []optionExitUnitLeg
		quantities := []int{}
		for _, row := range pos.Options {
			if normSym(row.Symbol) != normSym(underlying) || covered[row.ConID] {
				continue
			}
			row, found := rows[row.ConID]
			if !found || math.Abs(row.Quantity-math.Round(row.Quantity)) > 1e-9 {
				legs = nil
				break
			}
			legs = append(legs, optionExitUnitLeg{row: row})
			quantities = append(quantities, int(math.Round(row.Quantity)))
		}
		if len(legs) < 2 {
			continue
		}
		units := 0
		for _, quantity := range quantities {
			units = unitGCD(units, absUnit(quantity))
		}
		if units <= 0 {
			continue
		}
		slices.SortStableFunc(legs, func(a, b optionExitUnitLeg) int { return a.row.ConID - b.row.ConID })
		var identity strings.Builder
		identity.WriteString(normSym(underlying))
		for i := range legs {
			legs[i].ratio = int(math.Round(legs[i].row.Quantity)) / units
			fmt.Fprintf(&identity, "|%d", legs[i].row.ConID)
			covered[legs[i].row.ConID] = true
		}
		digest := sha256.Sum256([]byte(identity.String()))
		out = append(out, optionExitUnit{id: "unit-" + hex.EncodeToString(digest[:6]), underlying: normSym(underlying), kind: "multi_leg", source: "underlying", units: units, legs: legs})
	}
	slices.SortStableFunc(out, func(a, b optionExitUnit) int {
		if c := strings.Compare(a.underlying, b.underlying); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	return out
}

// optionExitUnitCovered names the legs a unit evaluates, so the per-leg rules
// skip them instead of raising a grouping question about each one.
func optionExitUnitCovered(units []optionExitUnit) map[int]bool {
	covered := map[int]bool{}
	for _, unit := range units {
		for _, leg := range unit.legs {
			covered[leg.row.ConID] = true
		}
	}
	return covered
}

// optionExitCallHedge reports a long call with something to cover: a short
// stock position in its own underlying, or, for an index call, a short stock
// anywhere in the book. A short elsewhere is unrelated exposure.
func optionExitCallHedge(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy) bool {
	if pos == nil || !strings.EqualFold(strings.TrimSpace(row.Right), "C") {
		return false
	}
	for _, holding := range pos.Stocks {
		if holding.Quantity < 0 && (normSym(holding.Symbol) == normSym(row.Symbol) || pol.IsHedgeSymbol(row.Symbol)) {
			return true
		}
	}
	return false
}

// optionExitPutHedge reports whether a long put covers a long stock it can
// protect: a long stock of its own underlying, or, for a hedge-listed put, a
// long stock anywhere in the book. A long holding elsewhere is unrelated.
func optionExitPutHedge(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy) bool {
	if pos == nil || !strings.EqualFold(strings.TrimSpace(row.Right), "P") {
		return false
	}
	for _, holding := range pos.Stocks {
		if holding.Quantity > 0 && (normSym(holding.Symbol) == normSym(row.Symbol) || pol.IsHedgeSymbol(row.Symbol)) {
			return true
		}
	}
	return false
}

// optionExitUnitHedge reports whether the unit is portfolio protection: a
// long hedge-listed put leg whose measured whole-book role is not directional,
// or a long call leg covering a short. Protection is never sold on a loss.
func (e *proposalEngine) optionExitUnitHedge(unit optionExitUnit, pos *rpc.PositionsResult, pol risk.RulebookPolicy, evidence optionExitBookEvidence) (bool, string) {
	role := risk.IndexPutRoleDirectional
	for _, leg := range unit.legs {
		if leg.ratio <= 0 {
			continue
		}
		row := leg.row
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") && pol.IsHedgeSymbol(row.Symbol) {
			allowed, measured := optionExitEconomicRole(row, pol, optionExitEvidenceAt(evidence, e.clock()))
			if evidence.Closed && e.optionExitPreviouslyProtection(row.ConID) {
				allowed, measured = false, risk.IndexPutRoleProtection
			}
			if !allowed || measured != risk.IndexPutRoleDirectional {
				return true, measured
			}
		}
		if optionExitCallHedge(row, pos, pol) {
			return true, risk.IndexPutRoleProtection
		}
	}
	return false, role
}

// unitHighWater carries the profit trail's high-water mark across refreshes
// from the last published row of the same unit, with the net premium paid per
// share and the unit count it was recorded against, so a change in either
// resets it. A daemon restart starts it again from the current value.
func (e *proposalEngine) unitHighWater(key string) risk.OptionExitHighWater {
	if e == nil {
		return risk.OptionExitHighWater{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.snapshot.Proposals {
		if p.Key == key && p.Unit != nil && p.Unit.HighWaterPerShare != nil {
			return risk.OptionExitHighWater{PerShare: *p.Unit.HighWaterPerShare, CostPremium: p.Unit.CostPerShare, Quantity: float64(p.Unit.Units)}
		}
	}
	return risk.OptionExitHighWater{}
}

func optionExitUnitRoute(unit optionExitUnit) string {
	if unit.comboRoute {
		return fmt.Sprintf("Close the unit as one guaranteed combo: canary strategies close %s %d [--limit PRICE] [--submit]. A single-leg proposal order cannot carry a unit.", unit.id, unit.revision)
	}
	return "Canary has no combo route for this set of legs (no strategy record): close them at the broker as one combo order, never leaving a short leg uncovered. A single-leg proposal order cannot carry a unit."
}

// unitExitProposals evaluates every unit with the approved long-premium exit
// rules: the Rulebook loss line on net premium paid, and a profit trail Canary
// manages itself from the unit's high-water close value, since a broker trail
// cannot follow a combo. A unit held as a hedge raises nothing, and neither
// does one no rule applies to yet.
func (e *proposalEngine) unitExitProposals(ctx context.Context, in proposalrow.Inputs, book optionExitBook) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	for _, unit := range book.units {
		if hedge, _ := e.optionExitUnitHedge(unit, in.Pos, book.rulebook, book.evidence); hedge {
			continue
		}
		p, ok := optionUnitExitRow(in, unit, book.rulebook.ExitActLossPct, book.evidence.Closed,
			func(row rpc.PositionView) (rpc.PositionView, string) { return e.optionExitExactQuote(ctx, row) }, e.unitHighWater)
		if !ok {
			continue
		}
		proposalrow.SetOptionExitReadiness(&p, book.evidence.Closed)
		proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
		if !e.isIgnored(in.Scope, p.Key) {
			out = append(out, p)
		}
	}
	return out
}

// optionUnitExitRow judges one unit and writes its row; ok is false when no
// rule applies and nothing is missing. quote reads a leg's exact quote, or
// names why it could not; it is not asked while the market is closed or once
// something blocks the unit. highWater is the unit's carried high-water mark.
func optionUnitExitRow(in proposalrow.Inputs, unit optionExitUnit, lossExitPct float64, closed bool, quote func(rpc.PositionView) (rpc.PositionView, string), highWater func(key string) risk.OptionExitHighWater) (rpc.TradeProposal, bool) {
	x := &optionUnitExit{unit: unit, cfg: in.Policy.Buckets.TrailingStop.Options, lossExitPct: lossExitPct}
	x.costBasis()
	x.quotes(in.Now, closed, quote)
	x.quoteBlockers()
	x.contract = rpc.ContractParams{Symbol: unit.underlying, SecType: "BAG", Exchange: "SMART", Currency: nonEmptyString(x.currency, "USD"), LocalSymbol: unit.id}
	key := proposalrow.Key(rpc.TradeProposalBucketStrategyExit, x.contract, rpc.OrderActionSell)
	if len(x.blockers) == 0 {
		x.decide(highWater(key))
	}
	return x.proposal(in, key)
}

// optionUnitExit is one unit while its exit is judged: what it cost, what
// closing it is worth at the legs' own quotes, and which rule applies.
type optionUnitExit struct {
	unit        optionExitUnit
	cfg         policyfiles.TrailOption
	lossExitPct float64
	// blockers are what keeps the unit from being judged or closed, in the
	// order found. Once a stage found one, the later stages look for no more.
	blockers []rpc.TradingBlocker

	netDebit     float64
	currency     string
	costPerShare float64

	legs          []rpc.TradeProposalUnitLeg
	positionValue float64
	closeValue    float64
	openValue     float64
	spread        float64
	live          bool
	fresh         bool
	twoSided      bool
	sessionOpen   bool
	minDTE        int
	quoteFailure  string
	contract      rpc.ContractParams

	// action is the exit that applies, "" for none. held says the profit
	// trail would apply but is below its days floor; armedDetail describes a
	// trail that is armed and not yet reached.
	action      string
	returnPct   float64
	highWater   *float64
	trailStop   *float64
	armedDetail string
	held        bool
}

func (x *optionUnitExit) block(code, message string) {
	x.blockers = append(x.blockers, rpc.TradingBlocker{Code: code, Message: message})
}

// blockRule adds a blocker in the exit policy's own words.
func (x *optionUnitExit) blockRule(code string) { x.block(code, optionExitBlockerMessage(code, x.cfg)) }

// costBasis adds up the net premium paid for one unit. The exit rules cover
// standard contracts in one currency that paid net premium; anything else
// blocks.
func (x *optionUnitExit) costBasis() {
	for _, leg := range x.unit.legs {
		row := leg.row
		if row.Multiplier != 100 {
			x.block("unit_standard_multiplier_required", "unit exits cover standard 100-multiplier legs only; an adjusted contract needs review")
		}
		if row.AvgCost <= 0 || math.IsNaN(row.AvgCost) || math.IsInf(row.AvgCost, 0) {
			x.blockRule("option_cost_basis_unavailable")
		}
		x.netDebit += float64(leg.ratio) * row.AvgCost
		legCurrency := strings.ToUpper(strings.TrimSpace(nonEmptyString(row.Currency, "USD")))
		if x.currency == "" {
			x.currency = legCurrency
		} else if x.currency != legCurrency {
			x.block("unit_single_currency_required", "unit legs do not share one currency")
		}
	}
	if len(x.blockers) == 0 && x.netDebit <= 0 {
		x.block("unit_long_premium_required", "the approved exit rules cover units that paid net premium; a net-credit or zero-cost unit needs its own review")
	}
	x.costPerShare = x.netDebit / 100
}

// quotes values the unit at each leg's exact quote: a long leg closes at its
// bid, a short leg at its ask. A closed market or a unit already blocked asks
// for no quote.
func (x *optionUnitExit) quotes(now time.Time, closed bool, quote func(rpc.PositionView) (rpc.PositionView, string)) {
	x.live, x.fresh, x.twoSided = true, true, true
	x.sessionOpen = marketcal.USOptionsOpen(now)
	x.minDTE = math.MaxInt
	x.legs = make([]rpc.TradeProposalUnitLeg, 0, len(x.unit.legs))
	for _, leg := range x.unit.legs {
		row := optionExitWithoutQuote(leg.row)
		if !closed && len(x.blockers) == 0 {
			var failure string
			row, failure = quote(leg.row)
			x.quoteFailure = cmp.Or(x.quoteFailure, failure)
		}
		if row.SessionContext != nil {
			x.sessionOpen = row.SessionContext.IsOpen
		}
		x.live = x.live && rpc.IsLiveDataType(row.DataType)
		x.fresh = x.fresh && !row.Stale && !row.PriceAt.IsZero()
		dte := optionExitDTE(row, now)
		x.minDTE = min(x.minDTE, dte)
		x.positionValue += leg.row.MarketValue
		unitLeg := rpc.TradeProposalUnitLeg{Contract: orderbook.HeldContract(leg.row, "OPT"), Quantity: leg.row.Quantity, Ratio: leg.ratio, AvgCost: leg.row.AvgCost, DTE: dte}
		if row.OptionBid == nil || row.OptionAsk == nil || *row.OptionBid <= 0 || *row.OptionAsk <= 0 || *row.OptionAsk < *row.OptionBid {
			x.twoSided = false
		} else {
			unitLeg.Bid, unitLeg.Ask = cloneFloat64Ptr(row.OptionBid), cloneFloat64Ptr(row.OptionAsk)
			ratio := math.Abs(float64(leg.ratio))
			if leg.ratio > 0 {
				x.closeValue += ratio * *row.OptionBid
				x.openValue += ratio * *row.OptionAsk
			} else {
				x.closeValue -= ratio * *row.OptionAsk
				x.openValue -= ratio * *row.OptionBid
			}
		}
		x.legs = append(x.legs, unitLeg)
	}
	x.spread = x.openValue - x.closeValue
}

// quoteBlockers names what the quotes leave unproven, only on a unit whose
// cost is known: live, fresh, in session, two-sided, not past expiry, and
// inside the spread limit.
func (x *optionUnitExit) quoteBlockers() {
	if len(x.blockers) == 0 {
		if x.quoteFailure != "" {
			x.blockRule(x.quoteFailure)
		}
		if !x.live {
			x.blockRule("live_option_quote_required")
		}
		if !x.fresh {
			x.blockRule("fresh_option_quote_required")
		}
		if !x.sessionOpen {
			x.blockRule("option_rth_closed")
		}
		if !x.twoSided {
			x.blockRule("two_sided_option_quote_required")
		}
		// The loss exit applies up to and including expiry day; the profit
		// trail's floor is checked where it would otherwise apply. An
		// unknown or passed expiry supports no exit.
		if x.minDTE < 0 {
			x.blockRule("option_exit_min_dte")
		}
	}
	if len(x.blockers) == 0 && x.twoSided {
		if mid := (x.openValue + x.closeValue) / 2; mid > 0 && x.spread/mid*100 > x.cfg.MaxSpreadPctOfMid {
			x.blockRule("option_spread_too_wide")
		}
	}
}

// decide applies the exit rules to a unit nothing blocks: the loss exit
// first, then the profit trail from the unit's high water, which previous
// carries over from its last published row.
func (x *optionUnitExit) decide(previous risk.OptionExitHighWater) {
	x.returnPct = (x.closeValue/x.costPerShare - 1) * 100
	// An armed trail stays armed: the high water carried from the last
	// published row keeps it live after the value retraces below the arming
	// line, exactly as a broker-held trail would. A changed net premium or
	// unit count resets it.
	carried := previous.Current(x.costPerShare, float64(x.unit.units))
	switch {
	case x.returnPct <= -x.lossExitPct:
		x.action = risk.OptionExitActionLoss
	case x.returnPct < x.cfg.ProfitArmGainPct && carried <= 0:
		// Eligible, no threshold reached.
	case x.minDTE < x.cfg.MinDTE:
		// The profit trail keeps its floor; the loss exit still applies.
		x.held = true
		x.blockRule("option_exit_min_dte")
	default:
		hwm := math.Max(x.closeValue, carried)
		trail := math.Max(hwm*x.cfg.DefaultPct/100, math.Max(x.cfg.MinTrailAbs, x.cfg.SpreadMultiple*x.spread))
		stop := hwm - trail
		x.highWater, x.trailStop = cloneFloat64Ptr(&hwm), cloneFloat64Ptr(&stop)
		lockPct := (stop/x.costPerShare - 1) * 100
		if x.closeValue <= stop+1e-9 && lockPct+1e-9 >= x.cfg.LockedGainPct {
			x.action = optionExitUnitProfitTake
		} else {
			x.armedDetail = fmt.Sprintf("profit trail armed: unit gained %.1f%% versus net premium paid; Canary proposes the close when its net close value falls to %.2f %s per share (high water %.2f, trail %.2f) while keeping at least %.1f%% over cost", x.returnPct, stop, x.contract.Currency, hwm, trail, x.cfg.LockedGainPct)
		}
	}
}

// reason is the row's one-line reason.
func (x *optionUnitExit) reason() string {
	switch {
	case x.action == risk.OptionExitActionLoss:
		return fmt.Sprintf("net close value at fresh leg quotes is %.1f%% below net premium paid; Rulebook exits the whole unit at %.1f%% loss", math.Abs(x.returnPct), x.lossExitPct)
	case x.action == optionExitUnitProfitTake:
		return fmt.Sprintf("unit gained %.1f%% versus net premium paid and retraced from its high-water close value; profit trail closes the whole unit", x.returnPct)
	case x.held:
		return fmt.Sprintf("unit is %+.1f%% versus net premium paid; its profit trail needs at least %d DTE (%d left) while the loss exit still applies until expiry", x.returnPct, x.cfg.MinDTE, x.minDTE)
	case x.armedDetail != "":
		return "unit profit trail armed; no exit threshold reached"
	}
	return "unit exit needs review; fresh leg quotes or cost evidence are incomplete"
}

// proposal writes the unit's row: an exit, or the review work a blocked or
// armed unit leaves. No row when every measurement is complete and no
// threshold is reached.
func (x *optionUnitExit) proposal(in proposalrow.Inputs, key string) (rpc.TradeProposal, bool) {
	unit := x.unit
	p := rpc.TradeProposal{Key: key, State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketStrategyExit, Symbol: unit.underlying, SecType: "BAG", Action: rpc.OrderActionSell, Quantity: unit.units, MaxQuantity: unit.units, PositionQuantity: float64(unit.units), PositionEffect: rpc.OrderPositionEffectClose, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Contract: x.contract, Reason: x.reason(), PolicyID: in.Policy.PolicyID, PolicyVersion: in.Policy.PolicyVersion, PolicyFingerprint: in.Status.Fingerprint, SourceFingerprints: in.Sources, CreatedAt: in.Now,
		Score:                     math.Abs(x.positionValue),
		PositionMarketValue:       x.positionValue,
		PositionDayChangeCurrency: x.contract.Currency}
	if x.twoSided {
		p.Notional = math.Abs(x.closeValue) * float64(unit.units) * 100
	}
	x.describe(&p)
	x.details(&p)
	for _, b := range x.blockers {
		optionExitBlock(&p, b.Code, b.Message)
	}
	if x.action == "" {
		switch {
		case x.armedDetail != "":
			optionExitBlock(&p, "unit_profit_trail_armed", x.armedDetail)
		case x.held:
			// Measured and held back by the trail's floor, which the row
			// names; the evidence is complete.
		case len(x.blockers) == 0:
			// Eligible, no threshold reached: no row, like a standalone leg.
			return rpc.TradeProposal{}, false
		default:
			optionExitBlock(&p, "option_exit_measurement_unavailable", "unit exit evidence is incomplete; no threshold or order may be inferred")
		}
	}
	return p, true
}

// describe attaches the exit's rule values and the unit's own measurements.
func (x *optionUnitExit) describe(p *rpc.TradeProposal) {
	unit, cfg := x.unit, x.cfg
	p.OptionExit = &rpc.TradeProposalOptionExit{
		Kind: nonEmptyString(x.action, "review"), Intent: "directional", EconomicRole: risk.IndexPutRoleDirectional, ExitManagement: optionExitUnitExitManagement,
		DTE: x.minDTE, MinDTE: cfg.MinDTE, LossExitPct: x.lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		LockedGainPct: cfg.LockedGainPct, ProfitTrailPct: cfg.DefaultPct, MinTrailPct: cfg.MinPct, MaxTrailPct: cfg.MaxPct,
		MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid, MinTrailAbs: cfg.MinTrailAbs, SpreadMultiple: cfg.SpreadMultiple, Method: optionExitUnitMethod,
	}
	if x.minDTE == math.MaxInt {
		p.OptionExit.DTE = -1
	}
	if x.costPerShare > 0 {
		p.OptionExit.CostBasisPremium = cloneFloat64Ptr(&x.costPerShare)
	}
	p.Unit = &rpc.TradeProposalUnit{StrategyID: unit.id, StrategyRevision: unit.revision, Underlying: unit.underlying, Kind: unit.kind, Name: unit.name, Source: unit.source, Units: unit.units, Legs: x.legs, NetDebitPerUnit: x.netDebit, CostPerShare: x.costPerShare, HighWaterPerShare: x.highWater, ProfitTrailStop: x.trailStop, ComboRoute: unit.comboRoute, Route: optionExitUnitRoute(unit)}
	if !unit.comboRoute {
		p.Unit.StrategyID, p.Unit.StrategyRevision = "", 0
	}
	if x.twoSided {
		p.OptionExit.ReferencePrice = cloneFloat64Ptr(&x.closeValue)
		p.Unit.CloseValuePerShare = cloneFloat64Ptr(&x.closeValue)
		if x.action != "" || x.held {
			p.OptionExit.ReturnPct = cloneFloat64Ptr(&x.returnPct)
		}
	}
}

// details writes the row's evidence lines, the route to close it last.
func (x *optionUnitExit) details(p *rpc.TradeProposal) {
	p.Details = append(p.Details, optionExitUnitLegsDetail(x.unit, x.contract.Currency),
		fmt.Sprintf("net premium paid per unit %.2f %s (%.2f per share); the unit is evaluated as one position, no leg alone", x.netDebit, x.contract.Currency, x.costPerShare))
	if x.twoSided {
		p.Details = append(p.Details, fmt.Sprintf("net close value at fresh leg quotes %.2f %s per share (long legs at bid, short legs at ask); spread %.2f", x.closeValue, x.contract.Currency, x.spread))
	}
	if x.armedDetail != "" {
		p.Details = append(p.Details, x.armedDetail)
	}
	if x.action == risk.OptionExitActionLoss {
		p.Details = append(p.Details, fmt.Sprintf("rulebook_loss_exit=%.1f%% from net premium paid on fresh leg quotes", x.lossExitPct), "order=one DAY combo close at the net close value; may remain unfilled; no resting loss stop and no overnight loss guarantee")
	}
	if x.action == optionExitUnitProfitTake {
		p.Details = append(p.Details, fmt.Sprintf("profit_arm=+%.1f%% trail=%.1f%% of high water, locked_gain>=+%.1f%%; Canary manages this trail itself because a broker trail cannot follow a combo", x.cfg.ProfitArmGainPct, x.cfg.DefaultPct, x.cfg.LockedGainPct))
	}
	p.Details = append(p.Details, p.Unit.Route)
}

func optionExitUnitLegsDetail(unit optionExitUnit, currency string) string {
	parts := make([]string, 0, len(unit.legs))
	for _, leg := range unit.legs {
		side := "long"
		if leg.ratio < 0 {
			side = "short"
		}
		parts = append(parts, fmt.Sprintf("%s %d × %s %s %g %s (cost %.2f %s)", side, absUnit(leg.ratio), normSym(leg.row.Symbol), strings.TrimSpace(leg.row.Expiry), leg.row.Strike, strings.ToUpper(strings.TrimSpace(leg.row.Right)), leg.row.AvgCost/100, currency))
	}
	return fmt.Sprintf("unit of %d × [%s]", unit.units, strings.Join(parts, "; "))
}

// unitProposalOrderBlockers refuses to route a unit through the single-leg
// proposal order path; the unit's own route is on the record.
func unitProposalOrderBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	if p.Unit == nil && !strings.EqualFold(p.SecType, "BAG") {
		return nil
	}
	route := "close the unit through the strategy workflow"
	if p.Unit != nil && p.Unit.Route != "" {
		route = p.Unit.Route
	}
	return []rpc.TradingBlocker{{Code: "strategy_workflow_required", Message: "a multi-leg unit cannot be previewed or submitted as a single-leg proposal order", Action: route}}
}

func unitGCD(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func absUnit(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
