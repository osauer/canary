// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/daemon/closeseries"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/strategymonth"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The stages of evaluateStrategyTarget, in the order it runs them. A stage
// that lacks what it needs names a hold and the next one still runs, so the
// verdict carries every hold at once, in stage order; only strategyTargetAct
// reads whether there were any.

// strategyTargetRun is one entry's evaluation while it is being decided:
// what it was asked, the result it fills in, and what each stage measured
// for the ones after it.
type strategyTargetRun struct {
	now    time.Time
	policy *risk.Constitution
	r      register.Resolved
	isCore bool
	name   string
	inst   register.Instrument
	res    *rpc.StrategyTargetResult

	// The traded line: its contract (nil while unresolved), how the holds
	// name it and its exchange, its latest decision day and its closes (nil
	// while they cannot be used).
	contract *strategymonth.Line
	sym      string
	venue    string
	latest   string
	series   *closeseries.Series

	// The month's signal, and the same signal with the close the target is
	// sized on.
	sig     core.Signal
	sizeSig core.Signal

	// The kept mandate verdict, nil unless it was measured for the policy in
	// force, and the book of the last measurement, whichever policy it ran on.
	input   *mandate.Input
	verdict *mandate.Verdict

	held  int
	price float64

	// killUnreadable says the kill rule could not be measured and has named
	// its hold.
	killUnreadable bool
}

// strategyTargetLine is the line a month is measured on: the traded line,
// or the entry's signal series (signal) while it stands in for it.
type strategyTargetLine struct {
	contract *strategymonth.Line
	dates    []string
	closes   []float64
	market   marketcal.Market
	latest   string
	sym      string
	venue    string
	label    string
	signal   bool
}

func (t *strategyTargetRun) hold(reason string) { t.res.Reasons = append(t.res.Reasons, reason) }

// strategyTargetPolicyHolds names what the policy itself leaves open: the
// core's own keys, or the reasons the register gives for any other entry,
// then an instrument that does not trade in the account's base currency.
func strategyTargetPolicyHolds(t *strategyTargetRun) {
	if t.isCore {
		strategyTargetCoreHolds(t)
	} else {
		for _, reason := range t.r.Reasons {
			t.hold(reason)
		}
	}
	if base := normCcy(t.policy.Capital.BaseCurrency); t.isCore && base != core.Currency {
		t.hold(fmt.Sprintf("the account base currency %s is not %s: the core is funded and measured in %s only", nonEmptyString(base, "(unwritten)"), core.Currency, core.Currency))
	} else if !t.isCore && t.inst.Currency != "" && base != t.inst.Currency {
		t.hold(fmt.Sprintf("the account base currency %s is not %s: %s trades in %s, and the rule sizes and funds in the base currency only", nonEmptyString(base, "(unwritten)"), t.inst.Currency, t.name, t.inst.Currency))
	}
}

// strategyTargetCoreHolds names the core's holds in its own words; the
// register resolves the same facts for every other entry.
func strategyTargetCoreHolds(t *strategyTargetRun) {
	p := t.policy.Mandate.Core
	if keys := t.policy.Mandate.CoreUnapprovedKeys(); len(keys) > 0 {
		t.hold("core keys are unwritten: " + strings.Join(keys, ", "))
	}
	if p.Rule != "" && p.Rule != core.RuleID {
		t.hold(fmt.Sprintf("the policy names rule %q; this daemon carries %s", p.Rule, core.RuleID))
	}
	if p.SpecHash != "" && p.SpecHash != core.SpecHash {
		t.hold(fmt.Sprintf("the policy cites spec_hash %s; %s implements %s", p.SpecHash, core.RuleID, core.SpecHash))
	}
	if p.Stage == risk.StageLive && p.SpecHash == "" {
		t.hold("mandate.core.spec_hash is unwritten: the core goes live only with the lab spec it implements cited")
	}
	if p.ISIN != "" && p.ISIN != core.ISIN {
		t.hold(fmt.Sprintf("the policy pins ISIN %s; %s is compiled for %s (%s)", p.ISIN, core.RuleID, core.ISIN, core.Symbol))
	}
	if p.Currency != "" && p.Currency != core.Currency {
		t.hold(fmt.Sprintf("the policy names currency %s; %s is %s", p.Currency, core.Symbol, core.Currency))
	}
}

// strategyTargetContract reads the contract IBKR lists under the entry's
// ISIN (core_resolve.go) and the decision days of its exchange. Without a
// contract it holds, saying whether the answer is refused, failed or still
// to come. It asks the broker nothing.
func (s *Server) strategyTargetContract(t *strategyTargetRun) {
	inst, res, name := t.inst, t.res, t.name
	if inst.ISIN != "" {
		contract, pinHold, lookupErr, asked := s.instrumentPinState(inst)
		t.contract = contract
		switch {
		case contract != nil:
			res.Instrument = &rpc.CoreInstrument{Symbol: contract.Symbol, ISIN: contract.ISIN, ConID: contract.ConID, Exchange: contract.PrimaryExch, Currency: contract.Currency, Resolved: true,
				LocalSymbol: contract.LocalSymbol, TradingClass: contract.TradingClass, Calendar: string(contract.Market), CalendarLabel: marketcal.Label(contract.Market), ResolvedAt: contract.At}
		case pinHold != "":
			t.hold(pinHold)
		case lookupErr != "":
			t.hold(fmt.Sprintf("%s's contract is not resolved: IBKR gave no answer for %s in %s (%s); the desk asks again on the background lane", name, inst.ISIN, inst.Currency, lookupErr))
		case !asked:
			t.hold(fmt.Sprintf("%s's contract is not resolved yet: the desk asks IBKR for %s in %s on the background lane", name, inst.ISIN, inst.Currency))
		}
	}
	t.sym = res.Instrument.Symbol
	if contract := t.contract; contract != nil {
		t.venue = nonEmptyString(marketcal.Label(contract.Market), contract.PrimaryExch)
		var next, why string
		t.latest, next, why = strategymonth.DecisionDays(t.now, contract.Market)
		res.NextDecision = next
		if why != "" {
			t.hold(why)
		}
	}
}

// strategyTargetSeries reads the traded line's own kept closes and records
// what was found as evidence. Closes that are missing, stale or another
// contract's hold; ones read for another calendar or another identity are
// dropped as well, so no later stage measures on them.
func (s *Server) strategyTargetSeries(ctx context.Context, t *strategyTargetRun) {
	contract, sym, venue := t.contract, t.sym, t.venue
	if contract == nil {
		return
	}
	need := instrumentSeriesNeed(seriesKeyFor(t.r, contract.ConID), contract)
	series := s.mandateHistoryForNeed(ctx, need)
	candidate := series
	if candidate == nil {
		candidate = s.mandateHistorySeries(ctx, need.Key)
	}
	ev := &rpc.CoreEvidence{SeriesKey: need.Key, Missing: series == nil, Calendar: string(contract.Market)}
	if candidate != nil {
		ev.Closes, ev.LastClose, ev.FetchedAt, ev.Source, ev.Stale = len(candidate.Closes), candidate.Dates[len(candidate.Dates)-1], candidate.FetchedAt, candidate.Source, closeseries.Stale(candidate, t.now)
	}
	refused := ""
	if ev.ReadError, ev.ReadErrorAt = s.engines.mandateHistory.Failure(s.closeAccess(), closeseries.BindNeed(need).Key); ev.ReadError != "" {
		refused = fmt.Sprintf("the last read of %s failed at %s UTC: %s", contract.Label(), ev.ReadErrorAt.UTC().Format(time.DateTime), ev.ReadError)
		if _, ok := s.engines.mandateHistory.Refusal(ctx, s.closeAccess(), closeseries.BindNeed(need).Key); ok {
			refused += "; IBKR serves neither live nor delayed bars for it without the exchange's market data subscription; add it at IBKR, and Canary reads it at the next trading session"
		}
	}
	t.res.Evidence = ev
	switch {
	case candidate == nil && refused != "":
		t.hold(fmt.Sprintf("no %s daily history: %s", sym, refused))
	case candidate == nil:
		t.hold(fmt.Sprintf("no %s daily history yet; the desk reads it on %s on the background lane", sym, contract.PrimaryExch))
	case candidate.Market != contract.Market:
		t.hold(fmt.Sprintf("the kept %s history was read for the %s calendar, not %s; the desk reads it again on %s", sym, nonEmptyString(string(candidate.Market), "Xetra"), venue, contract.PrimaryExch))
		series = nil
	case candidate.Contract.ConID > 0 && candidate.Contract.ConID != contract.ConID:
		t.hold(fmt.Sprintf("the series' contract %d is not %s's contract %d", candidate.Contract.ConID, t.name, contract.ConID))
	case !closeseries.ContractMatches(candidate.Contract, need.Contract):
		t.hold(fmt.Sprintf("the kept %s history does not match its resolved contract identity; the desk reads it again", sym))
		series = nil
	case ev.Stale && refused != "":
		t.hold(fmt.Sprintf("the %s daily history is stale: last close %s on the %s calendar; %s", sym, ev.LastClose, venue, refused))
	case ev.Stale:
		t.hold(fmt.Sprintf("the %s daily history is stale: last close %s on the %s calendar", sym, ev.LastClose, venue))
	}
	t.series = series
}

// strategyTargetMeasuredLine is what the month is measured on: the traded
// line's own closes, or, while they do not fill the window, the entry's
// signal series, another share class of the fund (strategy_signal.go).
// Nothing falls back: a signal series that cannot be read holds the entry,
// named, and leaves nothing to measure.
func (s *Server) strategyTargetMeasuredLine(ctx context.Context, t *strategyTargetRun) strategyTargetLine {
	r, contract, latest, now := t.r, t.contract, t.latest, t.now
	line := strategyTargetLine{latest: latest, sym: t.sym, venue: t.venue, label: digestLabel(r)}
	if t.series != nil && contract != nil {
		line.dates, line.closes, line.market, line.contract = t.series.Dates, t.series.Closes, contract.Market, contract
	}
	if t.isCore || r.Signal.ISIN == "" || contract == nil || latest == "" {
		return line
	}
	own := strategyOwnSessions(t.series, latest, now, contract.Market)
	ev := &rpc.CoreSignalEvidence{ISIN: r.Signal.ISIN, Currency: r.Signal.Currency, MeasuredIn: r.SignalIn, OwnSessions: own}
	// A month frozen on the signal series keeps it: the line's own closes
	// take over at the next decision, never inside a month whose two
	// calendars end on different days.
	stay := false
	if f := s.coreFrozen(ctx, frozenScopeFor(r, s.currentBrokerStateScope(), contract.ConID)); f != nil && f.Measure == "signal" && len(f.Decision) >= 7 && len(latest) >= 7 && f.Decision[:7] == latest[:7] {
		stay = true
	}
	if own < core.WindowCloses || stay {
		m, holds := s.strategySignalMeasure(ctx, r, t.name, now)
		for _, h := range holds {
			t.hold(h)
		}
		line.dates, line.closes = nil, nil
		if m != nil {
			ev = m.Evidence
			ev.OwnSessions = own
			sLatest, sNext, why := strategymonth.DecisionDays(now, m.Market)
			if why != "" {
				t.hold(why)
			}
			line.signal = true
			line.dates, line.closes, line.market, line.contract, line.latest = m.Dates, m.Closes, m.Market, m.Contract, sLatest
			line.sym, line.venue, line.label = m.Contract.Symbol, nonEmptyString(marketcal.Label(m.Market), m.Contract.PrimaryExch), line.label+m.Label
			t.res.NextDecision = sNext
		}
	}
	if t.res.Evidence != nil {
		t.res.Evidence.Signal = ev
	}
	return line
}

// strategyTargetDecision measures the month under the entry's filter: the
// core's compiled one whatever its holds, so a held month is still measured
// and recorded as a hold; an entry's from its key. It holds on a bar from a
// closed day, a decision close still to come, a signal that cannot be
// measured and a jump the data guard cannot corroborate.
func (s *Server) strategyTargetDecision(ctx context.Context, t *strategyTargetRun, line strategyTargetLine) {
	trendID := t.r.Entry.Signal
	if t.isCore {
		trendID = core.TrendSMA10.ID
	}
	trend, trendOK := core.FindTrend(trendID)
	if len(line.dates) == 0 || line.latest == "" || !trendOK {
		return
	}
	sessions, off := strategymonth.Sessions(line.dates, line.latest, t.now, line.market)
	for _, d := range off {
		t.hold(fmt.Sprintf("the %s history carries a bar on %s, when %s was closed", line.sym, d, line.venue))
	}
	if line.dates[len(line.dates)-1] < line.latest {
		t.hold(fmt.Sprintf("the decision waits for %s's close of %s", line.sym, line.latest))
		return
	}
	sig, window := core.MeasureWith(trend, line.label, sessions, line.dates, line.closes, line.latest)
	t.sig = sig
	if sig.Status != core.StatusOK {
		t.hold(fmt.Sprintf("no decision for %s: %s", line.latest, sig.Reason))
	} else {
		s.strategyTargetGuard(ctx, t, line.contract, window)
	}
	t.res.Decision = &rpc.CoreDecision{Signal: sig}
	if line.signal {
		// Sized, limit-checked and marked on the traded line's own close on
		// or before the decision day.
		t.res.Decision.SignalFrom = fmt.Sprintf("%s (%s) in %s", line.sym, t.r.Signal.ISIN, nonEmptyString(t.r.SignalIn, t.r.Signal.Currency))
		// The traded line's close of its own last session on or before the
		// decision day, never an older one.
		want := strategymonth.LastSession(sig.Decision, t.contract.Market, t.now)
		if c, d, ok := strategyLineCloseOn(t.series, sig.Decision); ok && d == want {
			t.res.Decision.TradedClose = c
		} else {
			t.hold(fmt.Sprintf("the decision waits for %s's close of %s to size the target on", t.sym, nonEmptyString(want, sig.Decision)))
		}
	}
}

// strategyTargetGuard corroborates a jump on the instrument's returns proxy
// where the mandate has one; without one a jump holds for review.
func (s *Server) strategyTargetGuard(ctx context.Context, t *strategyTargetRun, measured *strategymonth.Line, window core.Window) {
	proxy := mandate.ReturnsSeriesFor(measured.Symbol, measured.Currency, measured.ISIN)
	if proxy == measured.Symbol {
		proxy = ""
	}
	index := core.Series{}
	if proxy != "" {
		if spy := s.mandateHistoryForNeed(ctx, closeseries.IndexNeed()); spy != nil && proxy == mandate.IndexSymbol {
			index = core.Series{Dates: spy.Dates, Closes: spy.Closes}
		}
	}
	for _, g := range core.GuardWith(t.sig, window, index, proxy) {
		t.hold(g)
	}
}

// strategyTargetMandate reads the kept mandate verdict: capital for the
// size, the book for the holding and the headroom. A verdict that was
// measured for another policy, is unknown or is too old holds.
func (s *Server) strategyTargetMandate(t *strategyTargetRun) {
	result, input, at, fp := s.currentMandateVerdict()
	t.input = input
	if result == nil || result.Verdict == nil || input == nil || fp != t.policy.FingerprintKey() {
		t.hold("no mandate verdict has been measured for the policy in force")
		return
	}
	verdict := result.Verdict
	t.verdict = verdict
	t.res.Mandate = &rpc.CoreMandateView{BaseCurrency: verdict.BaseCurrency, Status: verdict.Status, EvaluatedAt: at, BudgetAnnualSD: verdict.Capital.BudgetAnnualSD}
	if verdict.Risk != nil {
		t.res.Mandate.RiskAnnualSD = verdict.Risk.SDAnnualBase
	}
	if !verdict.Capital.Known {
		t.hold("the mandate's capital is unknown: " + strings.Join(verdict.Capital.Reasons, "; "))
	}
	if verdict.Status == mandate.StatusUnknown {
		// mandate.Evaluate copies an unknown capital's reasons into the
		// verdict's, so a reason the capital hold already names is not
		// said twice.
		why := "no reason given"
		for _, reason := range verdict.Reasons {
			if verdict.Capital.Known || !slices.Contains(verdict.Capital.Reasons, reason) {
				why = reason
				break
			}
		}
		if verdict.Capital.Known || why != "no reason given" {
			t.hold("the mandate verdict is unknown, so the holding cannot be confirmed: " + why)
		}
	}
	if age := t.now.Sub(at); age > mandateVerdictMaxAge {
		t.hold(fmt.Sprintf("the mandate verdict is %s old", quotes.FormatAge(age)))
	}
}

// strategyTargetHolding is what the entry holds and at what price: every
// unit of the core's contract is the core's, and any other line of the fund
// holds the core; a later entry's holding is what the placement puts in its
// sleeve: the units its own fills left (strategy_placement.go). While the
// owner holds units of the line too, the entry holds, naming them: it trades
// only a line it holds alone.
func (s *Server) strategyTargetHolding(ctx context.Context, t *strategyTargetRun) {
	e, isCore, input, contract, sym, name := t.r.Entry, t.isCore, t.input, t.contract, t.sym, t.name
	held, price, priceSource := 0, 0.0, ""
	if input != nil && contract != nil && !isCore && strategyReserves(e) {
		if s.strategyOwnFills(ctx, e.ID, contract.ConID).Unread {
			t.hold("the order journal could not be read, so " + name + "'s own units of its line are not known; it holds until the journal reads")
		} else if why := strategyForeignHold(name, sym, strategyOwnerUnitsInBook(input, contract.ConID)); why != "" {
			t.hold(why)
		}
	}
	if input != nil && contract != nil {
		id := mandatebook.ContractLegID(contract.ConID)
		qty := 0.0
		for _, l := range input.Legs {
			if l.ID == id && l.Spot > 0 {
				price, priceSource = l.Spot, "mark"
			}
			switch {
			case isCore && l.ID == id:
				qty += l.Quantity
			case isCore && (input.LineISINs[l.ID] == contract.ISIN || (l.Underlying == core.Symbol || l.Underlying == contract.Symbol) && normCcy(l.Currency) == contract.Currency):
				t.hold(fmt.Sprintf("a second line of the fund (%s) is held under %s; the core counts only %s", l.Symbol, l.ID, contract.Label()))
			}
		}
		if !isCore {
			qty = strategyUnitsInBook(input, e.Sleeve, contract.ConID)
		}
		if qty < 0 {
			t.hold(fmt.Sprintf("the book is short %s; %s never shorts", sym, name))
		}
		held = int(math.Max(0, math.Floor(qty)))
	}
	if series := t.series; price <= 0 && series != nil {
		price, priceSource = series.Closes[len(series.Closes)-1], "close"
	}
	t.held, t.price = held, price
	t.res.Holding = &rpc.CoreHolding{Shares: held, Price: price, ValueBase: float64(held) * price, PriceSource: priceSource}
}

// strategyTargetSize sizes the target, frozen at the decision and lowered to
// today's capital. The kill rule is tested on this reading first, so past
// the bound the strategy holds before the month can be frozen; a month is
// frozen only on a clean reading, and one whose closes read differently
// since holds for review.
func (s *Server) strategyTargetSize(ctx context.Context, t *strategyTargetRun) {
	e, res, verdict, contract, sig, sizeSig := t.r.Entry, t.res, t.verdict, t.contract, t.sig, t.sizeSig
	sizable := e.ScalePct != nil && e.AllocationPct != nil && e.MaxValuePct != nil
	if t.isCore {
		sizable = len(t.policy.Mandate.CoreUnapprovedKeys()) == 0
	}
	if sig.Status != core.StatusOK || verdict == nil || !verdict.Capital.Known || !sizable || contract == nil {
		return
	}
	on := core.Sizing{AllocationPct: *e.AllocationPct, ScalePct: *e.ScalePct, MaxValuePct: *e.MaxValuePct, BudgetBase: verdict.Capital.BudgetBase, Room: verdict.Capital.Room}
	current := core.SizeTarget(sizeSig, on)
	s.strategyTargetKill(ctx, t, killMark{session: sig.Decision, close: sizeSig.Close, sleeveBudget: current.SleeveBudget, scalePct: on.ScalePct, units: float64(t.held)})
	scope := frozenScopeFor(t.r, s.currentBrokerStateScope(), contract.ConID)
	frozen := s.coreFrozen(ctx, scope)
	switch {
	case frozen != nil && frozen.Decision == sig.Decision && frozen.Digest != sig.Digest:
		t.hold(fmt.Sprintf("core_target_drift: the closes behind %s's decision read differently than when it was frozen at %s; the month holds for review", sig.Decision, frozen.FrozenAt.UTC().Format(time.DateTime)))
		res.Decision = &rpc.CoreDecision{Signal: frozen.Signal, FrozenAt: frozen.FrozenAt, Drift: true}
	case frozen != nil && frozen.Decision == sig.Decision:
		res.Decision.FrozenAt = frozen.FrozenAt
	case len(res.Reasons) == 0:
		frozen = &coreFrozenTarget{Version: coreTargetDocVer, Scope: scope, Decision: sig.Decision, Digest: sig.Digest, FrozenAt: t.now, Signal: sig, On: on, Size: current}
		if res.Decision.SignalFrom != "" {
			frozen.Measure = "signal"
		}
		if err := s.freezeCore(ctx, frozen); err != nil && s.logger != nil {
			s.logger.Warnf("%s target %s: frozen in memory, the database save failed: %v", e.ID, sig.Decision, err)
		}
		res.Decision.FrozenAt = t.now
	default:
		frozen = nil // a month is frozen only on a clean reading
	}
	if frozen != nil && frozen.Decision == sig.Decision {
		target := min(frozen.Size.TargetShares, current.TargetShares)
		res.Sizing = &rpc.CoreSizingView{Frozen: frozen.Size, FrozenOn: frozen.On, Current: current, CurrentOn: on, Target: target, TargetBase: float64(target) * t.price}
	}
}

// strategyTargetAct is what the rule would do now: a hold while any reason
// stands or nothing is sized, else the month's action with a buy cut to the
// mandate's headroom.
func (s *Server) strategyTargetAct(t *strategyTargetRun) {
	e, r, res, verdict, contract, sig, held, price, name := t.r.Entry, t.r, t.res, t.verdict, t.contract, t.sig, t.held, t.price, t.name
	if len(res.Reasons) > 0 {
		res.Action = &core.Decision{Kind: core.ActionHold, Why: name + " holds: buys stop, and a sale the rule wants goes to you for review"}
		return
	}
	if res.Sizing == nil {
		res.Action = &core.Decision{Kind: core.ActionHold, Why: "no target is sized"}
		return
	}
	in := core.DecideInput{Target: res.Sizing.Target, TrendOn: sig.TrendOn, Held: held, Price: price, BandPct: r.Terms.BandPct, MinOrderBase: r.Terms.MinOrderBase, Holdable: held}
	if !t.isCore {
		in.Symbol, in.Name = t.sym, name
	}
	// The buy is judged by the entry's own sleeve as the order gate judges
	// an order (mandateVerdictHolds): a book over budget holds it only while
	// its sleeve is over its allocation or at the maximum loss; an unknown
	// verdict holds it; within the budget it passes.
	why, overBudget := mandateVerdictHolds(verdict, e.Sleeve, verdict.BaseCurrency)
	switch {
	case why != "":
		in.BuyBlocked = why
	case r.State != register.StateLive:
		// The allocation is reserved only while the strategy is live
		// (strategy-register.md, section 2); in shadow it sends nothing.
		in.BuyBlocked = name + " runs in " + string(r.State) + " and sends no orders, so it reserves no allocation"
	default:
		if want := res.Sizing.Target - held; want > 0 && price > 0 {
			book := t.input
			if !t.isCore {
				// The entry's fund measured on its own closes while the book
				// keeps none, as the shadow record's hypothetical book is.
				book = s.withStrategySeries(t.input, r, contract)
			}
			add := core.Headroom(want, func(q int) bool {
				return strategymonth.HeadroomFits(book, contract, e.Sleeve, q, price, verdict, overBudget)
			})
			in.Holdable = held + add
			res.Sizing.Holdable = &in.Holdable
		}
	}
	d := core.Decide(in)
	res.Action = &d
	res.Status = rpc.CoreStatusReady
}
