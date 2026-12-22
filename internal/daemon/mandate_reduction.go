// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/briefview"
	"github.com/osauer/canary/v4/internal/daemon/riskcapital"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/mandate"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

// The mandate's forced reduction (internal-docs/design/mandate-risk-budget.md,
// "Forced reduction"): on a budget breach, one reduce-only batch sized back
// to budget, pre-authorised with the 30-minute veto. The brake releases when
// risk is back in budget, not when P&L recovers.
//
// While the risk constitution carries [mandate], two consecutive scheduled
// verdicts at least five minutes apart reading reduce start a breach
// episode: every generation then sizes one batch of mandate_reduction rows
// afresh, with the daemon's own evaluator on the book the verdict measured.
// Cut by cut, the book re-evaluated after each: a gap loser of a name over
// its gap cap, then the premium at risk left, each time the cheapest relief
// first, the most of the loss removed per unit of value given up, each by the
// smallest whole step (contracts, or share lots) that takes the loss
// measure to 0.95 × the loss room with every gap cap met, or else by the
// step that takes the most off it. Short options are never
// bought back, and the shares that cover them are never sold: a covered
// position needs the owner's hand. Shares are never cut below what the long
// puts on them would deliver at exercise, and protection is never sold. An
// in-the-money long option close to expiry is cut first only where its
// exercise alone would push the planned book over budget. Every row is
// reduce-only, NeverSkipVeto, bounded by the order caps in force, and carries
// the verdict it was sized on and its episode, inside which a re-sized row
// keeps its veto clock. A verdict reading within ends the episode and
// withdraws the rows (orders at the broker are never cancelled); an unknown
// verdict, or one measured on another book than the one held, holds them,
// unsent, with the reason. Nothing here places an order: the rows go through
// the ordinary proposal path, and the daemon sends them only when the owner
// lists mandate_reduction under [authority].pre_authorised.

const (
	// mandateReductionTargetFactor sizes the batch to this share of the
	// loss room, so the next verdict reads within rather than over by a hair.
	mandateReductionTargetFactor = 0.95
	// mandateReductionExpirySessions is how close to expiry an in-the-money
	// long option is judged by its exercise.
	mandateReductionExpirySessions = 3
	// mandateReductionOverReadings is how many consecutive scheduled over or
	// reduce verdicts, gap-cap breaches included, start the batch.
	mandateReductionOverReadings = 2
	// mandateReductionMaxCuts bounds the sizing loop.
	mandateReductionMaxCuts = 64
	mandateReductionEpsilon = 1e-6
)

// mandateSizingHeldCode is the preview and submit refusal of a held row.
const mandateSizingHeldCode = "mandate_sizing_held"

// automaticHoldMandateVerdict is the hold the scheduler records on a due
// mandate record whose row is held: the verdict cannot confirm the sizing.
const automaticHoldMandateVerdict = "held: the mandate verdict this reduction was sized on cannot be confirmed right now; it is placed once a fresh verdict confirms the sizing, or withdrawn once the risk is back within budget, without a new veto window"

// mandateReductionInput is what the forced reduction reads: the kept verdict
// and the evaluator input it rests on, the order caps, the working orders,
// and the standing rows and episode of the last generation. The engine
// gathers it; tests build it directly.
type mandateReductionInput struct {
	// Active is true while the constitution carries [mandate].
	Active bool
	// Result and Input are the kept verdict and the evaluator input it was
	// measured on; EvaluatedAt when; OverStreak the consecutive scheduled
	// over or reduce readings (mandateVerdictCache).
	Result      *rpc.MandateRiskResult
	Input       *mandate.Input
	EvaluatedAt time.Time
	OverStreak  int
	// MaxOrderNotional is [buckets.risk_reduction].max_order_notional, the
	// reduction cap the issuer trim uses; OrderCapBase the [order_limits] cap
	// in force in base currency (0 when unknown). Both bound one order.
	// MaxOptionContracts is [order_limits].max_option_contracts (0 when
	// unknown); it bounds one option order.
	MaxOrderNotional   float64
	OrderCapBase       float64
	MaxOptionContracts int
	// Exits is the order gate's delta test for the planner: an option cut
	// the gate admits as a delta-reducing exit is sized by the money caps
	// alone. Nil admits nothing, and the contract cap holds every option cut.
	Exits *deltaExitPlan
	// Ignored reports a row key the owner ignored; its leg leaves the batch.
	Ignored func(key string) bool
	// WorkingOrder reports a same-side order working at the broker for a
	// held line, and whether it is conditional (a stop or a trail): netting
	// holds a reduction row behind any of them, and a conditional one may
	// stand for good, so its line leaves the plan. Nil reads none.
	WorkingOrder func(row rpc.PositionView, action string) (found, conditional bool)
	// Locked reports a line on the owner's keep list; its leg leaves the
	// batch. An unreadable keep list holds the batch through LocksUnknown.
	Locked func(conID int) bool
	// LocksUnknown is the reason the owner's keep list cannot be confirmed.
	LocksUnknown string
	// Previous holds the mandate_reduction rows of the last generation in
	// this scope, and Episode its breach episode.
	Previous []rpc.TradeProposal
	Episode  string
}

// resolveMandateInput honours the test seam, else reads the daemon's own
// verdict cache, order caps and working orders; the standing rows, the
// episode and the ignore check come from the engine unless the seam set them.
func (e *proposalEngine) resolveMandateInput(ctx context.Context, policy protectionPolicy, pos *rpc.PositionsResult, scope stateio.BrokerScope, now time.Time) mandateReductionInput {
	var in mandateReductionInput
	if e != nil && e.mandateInput != nil {
		in = e.mandateInput(now)
	} else {
		in = e.mandateReductionInput(ctx, policy, pos, scope)
	}
	if e != nil {
		if in.Previous == nil && in.Episode == "" {
			in.Previous, in.Episode = e.standingMandateRows(scope)
		}
		if in.Ignored == nil {
			in.Ignored = func(key string) bool { return e.isIgnored(scope, key) }
		}
	}
	return in
}

// mandateReductionInput reads the kept verdict for the policy in force, the
// order caps and the broker's working orders. A daemon without the
// risk-policy manager reads inactive.
func (e *proposalEngine) mandateReductionInput(ctx context.Context, policy protectionPolicy, pos *rpc.PositionsResult, scope stateio.BrokerScope) mandateReductionInput {
	in := mandateReductionInput{MaxOrderNotional: policy.Buckets.RiskReduction.MaxOrderNotional}
	if e == nil || e.server == nil || e.server.policies.riskPolicies == nil {
		return in
	}
	s := e.server
	c := s.policies.riskPolicies.snapshot().policy
	if !c.MandateActive() {
		return in
	}
	in.Active = true
	if kept := s.keptMandateVerdict(); kept.result != nil && kept.fingerprint == c.FingerprintKey() {
		in.Result, in.Input, in.EvaluatedAt, in.OverStreak = kept.result, kept.input, kept.evaluatedAt, kept.overStreak
	}
	if limits := s.orderLimitsInForce(protectionCoverageBaseCurrency(pos)); limits.Complete {
		in.OrderCapBase, in.MaxOptionContracts = limits.CapBase, limits.MaxOptionContracts
		in.Exits = &deltaExitPlan{pos: pos, pol: s.rulebookPolicy()}
	}
	in.LocksUnknown = "the locked holdings cannot be read without a request context"
	if ctx != nil {
		if locks, err := s.holdingLocks(ctx); err == nil {
			in.LocksUnknown = ""
			in.Locked = locks.Resolve(pos).Locked
		} else {
			in.LocksUnknown = "the locked holdings cannot be read; automatic reductions wait until the keep list is available"
			if s.logger != nil {
				s.logger.Warnf("mandate reduction held: locked holdings unreadable: %v", err)
			}
		}
		if snapshot, inventoryScope, err := s.brokerOpenOrderInventory(ctx, false); err == nil && sameBrokerScope(inventoryScope, scope) {
			in.WorkingOrder = func(row rpc.PositionView, action string) (bool, bool) {
				secType := positionWireSecType(row.SecType)
				probe := rpc.TradeProposal{Action: action, SecType: secType, Contract: proposalContractFromPosition(row, secType)}
				order, found, _ := sameContractWorkingOrder(snapshot, inventoryScope, probe)
				return found, found && mandateConditionalOrder(order.OrderType)
			}
		}
	}
	return in
}

// mandateConditionalOrder reports a stop or a trail: an order that may work
// at the broker for good without filling.
func mandateConditionalOrder(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT, "STP", "STP LMT", "STOP", "STOP LIMIT":
		return true
	}
	return false
}

// standingMandateRows returns the last generation's mandate rows and breach
// episode for scope.
func (e *proposalEngine) standingMandateRows(scope stateio.BrokerScope) ([]rpc.TradeProposal, string) {
	e.mu.Lock()
	snap := e.snapshot
	e.mu.Unlock()
	if snap.Kind == "" || !sameBrokerScope(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		return nil, ""
	}
	episode := ""
	if snap.MandateReduction != nil {
		episode = snap.MandateReduction.Episode
	}
	var out []rpc.TradeProposal
	for _, p := range snap.Proposals {
		if p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
			continue
		}
		row := p
		row.Mandate = rpc.CloneProposalMandate(p.Mandate)
		row.Details = slices.Clone(p.Details)
		out = append(out, row)
	}
	return out, episode
}

// mandateCut is one leg of the batch: the evaluator leg, the position row
// the order reduces, and the cut in whole units (contracts or shares).
type mandateCut struct {
	id   string
	leg  mandate.Leg
	row  rpc.PositionView
	full int // the whole units held, the most the cut may reach
	step int // the lot the cut moves in: 1 contract, or 1, 10 or 100 shares
	// units is the cut; rank its place in the batch (1 = first); phase why;
	// sleeve the allocation the leg is placed in.
	units  int
	rank   int
	phase  string
	sleeve string
	// loss is the leg's part of the loss measure on the verdict and lossCut
	// what the cut takes off it in its place in the batch; contribution the
	// leg's Euler share of the variance and riskCut the volatility the cut
	// removes; gapLoss and gapCap a gap row's figures; sessions an expiry
	// row's sessions to expiry.
	loss   float64
	value  float64
	relief float64
	// paid is a bought option's premium at risk as the Rulebook counts the
	// line, the higher of the price paid and its value: the cut order's
	// measure of what the line has cost against what it is worth. Zero for
	// shares, and for an option whose figure cannot be read, which then ranks
	// on its loss.
	paid         float64
	lossCut      float64
	contribution float64
	gapLoss      *float64
	gapCap       *float64
	sessions     *int
	riskCut      float64
	// prevUnits and prevQty are the last generation's cut and order on this
	// line, when its position has not moved since.
	prevUnits int
	prevQty   int
}

// mandateBatch is the sized batch: the loss measure before and after it,
// the loss room (budget) and the target it sizes to, and the volatility
// before and after it, reported beside.
type mandateBatch struct {
	cuts       []*mandateCut
	lossBefore float64
	lossAfter  float64
	riskBefore float64
	riskAfter  float64
	budget     float64
	target     float64
	reached    bool
	leftOut    []string
}

// mandateReductionProposals sizes the batch afresh from the kept verdict,
// holds the standing rows while no verdict can be trusted for the book as
// held, and withdraws them once the risk is back within budget. It returns
// no status while the constitution carries no [mandate]: nothing changes
// anywhere.
func (e *proposalEngine) mandateReductionProposals(policy protectionPolicy, status rpc.ProtectionPolicyStatus, in mandateReductionInput, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalMandateStatus) {
	if !in.Active || pos == nil {
		return nil, nil
	}
	r := &mandateReductionPass{engine: e, policy: policy, status: status, in: in, acct: acct, pos: pos, sources: sources, marketEvents: marketEvents, now: now,
		st: &rpc.TradeProposalMandateStatus{BaseCurrency: protectionCoverageBaseCurrency(pos), Episode: in.Episode}, standing: mandateStandingRows(in.Previous)}
	st := r.st
	if in.LocksUnknown != "" {
		return r.hold(rpc.MandateReductionUnknown, in.LocksUnknown)
	}
	res := in.Result
	if res == nil || res.Verdict == nil || in.Input == nil {
		return r.hold(rpc.MandateReductionNoVerdict, "no mandate verdict has been measured for the policy in force yet")
	}
	r.readVerdict(res)
	v := r.v
	if why := r.untrusted(); why != "" {
		return r.hold(rpc.MandateReductionUnknown, why)
	}
	if v.Status == mandate.StatusWithin && !r.stopOver {
		r.release()
		return nil, st
	}
	// A verdict sizes only the book it measured: after a fill or a hand trade
	// it would cut what is already gone.
	if drift := mandateBookDrift(*in.Input, pos, now); drift != "" {
		return r.hold(rpc.MandateReductionBookChanged, fmt.Sprintf("the positions changed since the verdict of %s (%s); the batch waits for a verdict on the book as it is", mandateClock(v.AsOf), drift))
	}
	if in.Episode == "" && in.OverStreak < mandateReductionOverReadings {
		st.State = rpc.MandateReductionWatching
		st.Reason = fmt.Sprintf("%s; a confirming scheduled verdict at least %s later starts the batch", mandateBreachSentence(v, st.LossRoomBase, r.ccy), mandateStreakSpacing)
		return nil, st
	}
	if st.Episode == "" {
		st.Episode = "mandate-" + v.AsOf.UTC().Format("20060102T150405Z") + "-" + st.VerdictFingerprint
	}
	r.size()
	if len(r.batch.cuts) == 0 && len(r.closes) == 0 {
		r.nothingReducible()
		return nil, st
	}
	st.ProjectedLossBase, st.ProjectedRiskAnnualBase = new(r.batch.lossAfter), new(r.batch.riskAfter)
	out, partialOrders := r.cutRows()
	out = append(out, r.hedgeCloseRows()...)
	st.Rows = len(out)
	r.reducing(len(out), partialOrders)
	return out, st
}

// mandateReductionPass is one pass of the batch: what the generator handed it,
// the status it fills in, the verdict it acts on and the batch it sized.
type mandateReductionPass struct {
	engine       *proposalEngine
	policy       protectionPolicy
	status       rpc.ProtectionPolicyStatus
	in           mandateReductionInput
	acct         *rpc.AccountResult
	pos          *rpc.PositionsResult
	sources      rpc.TradeProposalSourceFingerprints
	marketEvents *rpc.MarketEventsResult
	now          time.Time

	st       *rpc.TradeProposalMandateStatus
	standing []rpc.TradeProposal

	// v is the verdict acted on, ccy its currency, and stopOver the owner
	// sleeve's drawdown stop engaged with risk to cut.
	v        *mandate.Verdict
	ccy      string
	stopOver bool

	// batch and closes are the sized cuts and the hedge contracts bought
	// back; covered the positions only a hand can reduce; futureLoss and
	// excessLoss the parts of the measure no call sale takes off: the short
	// index hedge's loss in a rise, and index puts past the hedge band.
	batch      mandateBatch
	closes     []mandateHedgeClose
	covered    []string
	futureLoss float64
	excessLoss float64
}

// hold keeps the standing rows under the state and reason given.
func (r *mandateReductionPass) hold(state, why string) ([]rpc.TradeProposal, *rpc.TradeProposalMandateStatus) {
	r.st.State, r.st.Reason = state, why
	return r.engine.mandateHeldRows(r.policy, r.status, r.standing, r.acct, r.pos, r.sources, r.marketEvents, r.now, r.st, why)
}

// readVerdict takes the measured verdict and copies its figures to the
// status; a figure the verdict lacks stays unset.
func (r *mandateReductionPass) readVerdict(res *rpc.MandateRiskResult) {
	v, st := res.Verdict, r.st
	r.v = v
	r.ccy = nonEmptyString(v.BaseCurrency, st.BaseCurrency)
	st.VerdictStatus, st.VerdictAt, st.VerdictFingerprint, st.ConsecutiveOver = v.Status, v.AsOf, mandateVerdictFingerprint(res), r.in.OverStreak
	// The owner sleeve's drawdown stop acts through this same batch: engaged
	// with risk to cut, it is a breach reading whatever the book reads
	// (mandate_sleeve_stop.go).
	r.stopOver = riskcapital.MandateStopOver(*v)
	if v.Capital.Known {
		st.BudgetAnnualSD = v.Capital.BudgetAnnualSD
	}
	if v.Risk != nil {
		st.RiskAnnualBase = v.Risk.SDAnnualBase
	}
	if v.Loss != nil {
		st.LossBase, st.LossRoomBase, st.LossTargetBase = v.Loss.TotalBase, v.Loss.RoomBase, mandateReductionTargetFactor*v.Loss.RoomBase
	}
}

// untrusted is why the verdict cannot be acted on, empty when it can: it
// could not be measured, or it is too old.
func (r *mandateReductionPass) untrusted() string {
	age := r.now.Sub(r.in.EvaluatedAt)
	switch {
	case r.v.Status == mandate.StatusUnknown:
		why := "the mandate verdict cannot be measured"
		if len(r.v.Reasons) > 0 {
			why += ": " + r.v.Reasons[0]
		}
		return why
	case r.in.EvaluatedAt.IsZero() || age > mandateVerdictMaxAge:
		return fmt.Sprintf("the verdict is %s old; the batch trusts one up to %s", formatQuoteAge(age), mandateVerdictMaxAge)
	}
	return ""
}

// release ends the reduction once the loss measure is back in its room: every
// standing row leaves the set, so a waiting automatic record is superseded.
// Nothing is cancelled at the broker. An owner sleeve stop still engaged keeps
// the episode open: the sleeve is at its stop target, reduce-only until its
// drawdown is back under the stop, and a rise in its risk is sized again
// inside the episode.
func (r *mandateReductionPass) release() {
	st, ccy := r.st, r.ccy
	st.State, st.Withdrawn = rpc.MandateReductionWithin, len(r.standing)
	st.Reason = fmt.Sprintf("the loss measure %s is within the mandate's loss room %s", riskcapital.FormatMoney(st.LossBase, ccy), riskcapital.FormatMoney(st.LossRoomBase, ccy))
	if stop := r.v.OwnerStop; stop != nil && stop.Engaged {
		st.Reason += fmt.Sprintf("; %s, and the sleeve's risk %s a year is at or under its stop target %s: the sleeve stays reduce-only %s",
			riskcapital.MandateOwnerStopSentence(stop, ccy), riskcapital.FormatMoney(stop.UseBase, ccy), riskcapital.FormatMoney(stop.TargetUseBase, ccy), riskcapital.MandateOwnerStopReleaseClause(stop))
	} else {
		st.Episode = ""
	}
	if st.Withdrawn > 0 {
		st.Reason += fmt.Sprintf("; %d standing %s withdrawn, orders already at the broker are untouched", st.Withdrawn, briefview.PluralNoun(st.Withdrawn, "row"))
	}
}

// size sizes the batch and the hedge buy-back on the verdict's book and
// records what they come to on the status.
func (r *mandateReductionPass) size() {
	st, v := r.st, r.v
	candidates, leftOut, covered := r.engine.mandateCandidates(r.policy, r.in, r.pos, r.now)
	r.covered = covered
	// A hedge never makes the reduction sell: the calls are sized as if it were
	// not held, so a book inside its room without it sells nothing. Its rise
	// loss stays in the measure, but no
	// call sale takes that off, and selling a call to offset it would only leave
	// the hedge further past neutral. It stays out of the gap steps for the same
	// reason: selling a call raises a neutral book's volatility.
	sizing := mandateBookWithoutShortHedges(*r.in.Input)
	alone := mandate.Evaluate(sizing)
	hedgeLoss := max(0, mandateLoss(*v)-mandateLoss(alone))
	// The sizing book also leaves out the protection the book has outgrown
	// (Leg.ProtectionExcess): that part is the trim's to sell, not a short
	// hedge to buy back, and the reason names each for what it is.
	if v.Loss != nil {
		r.excessLoss = min(hedgeLoss, v.Loss.ProtectionExcessBase)
	}
	r.futureLoss = hedgeLoss - r.excessLoss
	if hedgeLoss > 0 && !r.stopOver && alone.Status == mandate.StatusWithin {
		candidates = nil
	}
	batch := mandateSizeBatch(sizing, candidates, r.standing, r.now)
	if hedgeLoss > 0 {
		batch.lossBefore, batch.lossAfter = batch.lossBefore+hedgeLoss, batch.lossAfter+hedgeLoss
		batch.reached = batch.reached && batch.lossAfter <= batch.target+mandateReductionEpsilon
	}
	batch.leftOut = append(leftOut, batch.leftOut...)
	st.LeftOut = batch.leftOut
	st.LossRoomBase, st.LossTargetBase, st.LossBase, st.RiskAnnualBase = batch.budget, batch.target, batch.lossBefore, batch.riskBefore
	st.TargetReached = batch.reached
	closes, hedgesLeft := r.engine.mandateHedgeCloses(r.in, r.pos)
	st.LeftOut = append(st.LeftOut, hedgesLeft...)
	r.batch, r.closes = batch, closes
}

// nothingReducible states a breach no held leg can take off, and what is
// left for a hand.
func (r *mandateReductionPass) nothingReducible() {
	st, batch, ccy := r.st, r.batch, r.ccy
	st.State = rpc.MandateReductionNothingReducible
	st.Reason = fmt.Sprintf("%s, but no held leg can be reduced", mandateBreachSentence(r.v, batch.budget, ccy))
	if r.futureLoss > 0 {
		st.Reason += fmt.Sprintf("; %s of the measure is the index hedge's loss in a rise, which goes when it is bought back", riskcapital.FormatMoney(r.futureLoss, ccy))
	}
	if r.excessLoss > 0 {
		st.Reason += fmt.Sprintf("; %s of the measure is index puts past the hedge band, which the hedge trim offers to sell for your confirmation", riskcapital.FormatMoney(r.excessLoss, ccy))
	}
	if len(batch.leftOut) > 0 {
		st.Reason += ": " + strings.Join(batch.leftOut, "; ")
	}
	if len(r.covered) > 0 {
		st.Reason += "; a covered position needs your hand: " + strings.Join(r.covered, "; ")
	}
}

// cutRows lists every cut on the plan and returns the orders this cycle
// offers, with how many of them are part of their cut.
func (r *mandateReductionPass) cutRows() ([]rpc.TradeProposal, int) {
	st, in := r.st, r.in
	var out []rpc.TradeProposal
	partialOrders := 0
	for _, c := range r.batch.cuts {
		qty, waits := mandateCycleQuantity(c, in, st.BaseCurrency)
		st.Plan = append(st.Plan, rpc.TradeProposalMandatePlanOrder{Rank: c.rank, Contract: budgetDisplayContract(c.row), Action: mandateAction(c.row),
			Units: c.units, Quantity: qty, Waits: waits, Phase: c.phase, LossBase: c.loss, LossCutBase: c.lossCut, ContributionPct: c.contribution, RiskCutAnnualBase: c.riskCut, Sleeve: c.sleeve})
		if qty <= 0 {
			continue
		}
		// 23/5 mixed-mark policy:
		// outside the US options session, option rows are unmarked and cannot
		// serve as a fresh quote for automated reduction sizing.
		optionClosed := optionOnUSOptionsCalendar(c.row) && !optionSessionOpen(r.now)
		staleOption := (c.row.Stale || optionClosed) && strings.EqualFold(positionWireSecType(c.row.SecType), "OPT")
		if !staleOption {
			// A row blocked here is not sent, so the later rows are judged
			// against the book without it.
			in.Exits.record(c.row, mandateAction(c.row), qty)
		}
		if qty < c.units {
			partialOrders++
		}
		p := r.engine.mandateReductionRow(r.policy, r.status, r.sources, r.now, in, st, r.batch, c, qty, waits, r.ccy)
		if staleOption {
			msg := "the position mark is stale, so the order cannot be priced from it"
			if !c.row.Stale && optionClosed {
				msg = "the US options session is closed, so the option mark is not a fresh quote for order sizing"
			}
			budgetBlock(&p, rpc.TradingBlocker{Code: "fresh_option_quote_required", Message: msg, Action: "Refresh during the options session (09:30-16:15 ET) so the mark is current before acting."})
		}
		enrichProposalPositionContext(&p, c.row, r.acct)
		applyMarketEventFlagsToProposal(&p, r.marketEvents)
		out = append(out, p)
	}
	return out, partialOrders
}

// hedgeCloseRows returns the orders that buy back the index hedge the book no
// longer needs, each listed on the plan.
func (r *mandateReductionPass) hedgeCloseRows() []rpc.TradeProposal {
	st := r.st
	var out []rpc.TradeProposal
	for _, c := range r.closes {
		p := r.engine.mandateHedgeCloseRow(r.policy, r.status, r.sources, r.now, r.in, st, r.batch, c, r.ccy)
		st.Plan = append(st.Plan, rpc.TradeProposalMandatePlanOrder{Contract: budgetDisplayContract(c.row), Action: p.Action, Units: c.qty, Quantity: c.qty, Phase: rpc.MandatePhaseHedge,
			LossBase: c.lossCut, LossCutBase: c.lossCut})
		enrichProposalPositionContext(&p, c.row, r.acct)
		applyMarketEventFlagsToProposal(&p, r.marketEvents)
		out = append(out, p)
	}
	return out
}

// reducing states the plan: what it takes the loss measure to, what it leaves
// and why, and how much of it this cycle offers.
func (r *mandateReductionPass) reducing(orders, partialOrders int) {
	st, v, batch, ccy := r.st, r.v, r.batch, r.ccy
	st.State = rpc.MandateReductionReducing
	st.Reason = fmt.Sprintf("%s; the full plan of %d %s is sized to take the loss measure to %s if all planned units fill", mandateBreachSentence(v, batch.budget, ccy), len(batch.cuts), briefview.PluralNoun(len(batch.cuts), "cut"), riskcapital.FormatMoney(batch.lossAfter, ccy))
	if len(r.closes) > 0 {
		st.Reason += fmt.Sprintf("; the index hedge is more than the book needs, so %d of its contracts are bought back", mandateHedgeCloseUnits(r.closes))
	}
	if r.futureLoss > 0 {
		st.Reason += fmt.Sprintf("; %s of the measure is the index hedge's loss in a rise, which no call sale takes off", riskcapital.FormatMoney(r.futureLoss, ccy))
	}
	if r.excessLoss > 0 {
		st.Reason += fmt.Sprintf("; %s of the measure is index puts past the hedge band, which the hedge trim offers to sell for your confirmation", riskcapital.FormatMoney(r.excessLoss, ccy))
	}
	switch {
	case len(batch.cuts) == 0:
	case batch.reached && v.Status == mandate.StatusWithin && r.stopOver:
		st.Reason += fmt.Sprintf(", the sleeve's risk to its stop target %s", riskcapital.FormatMoney(v.OwnerStop.TargetUseBase, ccy))
	case batch.reached:
		st.Reason += fmt.Sprintf(", inside the %s target", riskcapital.FormatMoney(batch.target, ccy))
	default:
		st.Reason += fmt.Sprintf("; even the full plan does not reach the %s target, with no further eligible cut on this verdict", riskcapital.FormatMoney(batch.target, ccy))
		if len(r.covered) > 0 {
			st.Reason += "; a covered position needs your hand: " + strings.Join(r.covered, "; ")
		}
	}
	if partialOrders > 0 {
		st.Reason += fmt.Sprintf("; this cycle offers %d %s, including %d partial %s; after fills, a fresh verdict measures the remaining cuts", orders, briefview.PluralNoun(orders, "order"), partialOrders, briefview.PluralNoun(partialOrders, "installment"))
	}
}

// mandateBookWithoutShortHedges is the book the cuts are sized on: its held
// short index futures taken out, and no protection counted as outgrown. Both
// are in the verdict's measure and neither is the reduction's to sell, so
// sizing on them would sell calls to offset a hedge, which leaves the hedge
// larger still against what remains.
func mandateBookWithoutShortHedges(book mandate.Input) mandate.Input {
	book.Legs = slices.DeleteFunc(slices.Clone(book.Legs), func(l mandate.Leg) bool { return mandate.IsIndexFuture(l) && l.Quantity < 0 })
	for i := range book.Legs {
		book.Legs[i].ProtectionExcess = 0
	}
	return book
}

// mandateHedgeClose is one held index hedge's buy-back.
type mandateHedgeClose struct {
	row           rpc.PositionView
	qty, full     int
	fall, lossCut float64 // the book's loss in the fall as held (below zero: it gains); the rise loss the close takes off
}

func mandateHedgeCloseUnits(closes []mandateHedgeClose) int {
	units := 0
	for _, c := range closes {
		units += c.qty
	}
	return units
}

// mandateHedgeCloses sizes the buy-back of the held index hedges that have
// passed neutral on the book as held: a hedge allowed at the maximum loss
// must not outlive what it hedged. As the
// reduction sells the calls, or a fall leaves them with less to lose, the short
// stays while the loss it was offsetting goes; left alone it would end a bare
// short of the index. It is sized on the verdict's book, so a fill shows at the
// next verdict, and it never enters the relief ranking: a future gives up almost
// no value, so the ranking would unwind the hedge before the first call sold.
// Nearest expiry first. A locked hedge, an ignored row and a buy-back already
// working are left as they are.
func (e *proposalEngine) mandateHedgeCloses(in mandateReductionInput, pos *rpc.PositionsResult) ([]mandateHedgeClose, []string) {
	var rows []rpc.PositionView
	for _, row := range pos.Stocks {
		if heldIndexHedge(row) {
			rows = append(rows, row)
		}
	}
	slices.SortStableFunc(rows, func(a, b rpc.PositionView) int { return cmp.Compare(a.Expiry, b.Expiry) })
	var out []mandateHedgeClose
	var leftOut []string
	book := *in.Input
	for _, row := range rows {
		id := mandateLegID(row)
		i := slices.IndexFunc(book.Legs, func(l mandate.Leg) bool { return l.ID == id && mandate.IsIndexFuture(l) })
		if i < 0 {
			continue
		}
		leg, name := book.Legs[i], legDesc(row)
		full := int(math.Floor(math.Min(-leg.Quantity, -row.Quantity) + 1e-9))
		if full <= 0 {
			continue
		}
		qty, fall := mandateHedgeExcess(book, leg, full)
		if qty <= 0 {
			continue
		}
		key := proposalKey(rpc.TradeProposalBucketMandateReduction, proposalContractFromPosition(row, positionWireSecType(row.SecType)), rpc.OrderActionBuy)
		switch {
		case in.Locked != nil && in.Locked(row.ConID):
			leftOut = append(leftOut, name+" (locked: you keep it, past neutral as it is)")
			continue
		case in.Ignored != nil && in.Ignored(key):
			leftOut = append(leftOut, name+" (its row is ignored, past neutral as it is)")
			continue
		}
		if in.WorkingOrder != nil {
			if found, _ := in.WorkingOrder(row, rpc.OrderActionBuy); found {
				leftOut = append(leftOut, name+" (a buy-back is already working)")
				continue
			}
			if found, _ := in.WorkingOrder(row, rpc.OrderActionSell); found {
				leftOut = append(leftOut, name+" (a hedge sale is working; the next verdict sizes the book with its fill)")
				continue
			}
		}
		fx := 1.0
		if ccy := strings.ToUpper(leg.Currency); !strings.EqualFold(ccy, book.BaseCurrency) {
			fx = book.FXNow[ccy]
		}
		out = append(out, mandateHedgeClose{row: row, qty: qty, full: int(math.Ceil(math.Abs(row.Quantity))), fall: fall, lossCut: float64(qty) * mandate.IndexFutureLossPerUnit(leg, fx)})
		leg.Quantity = float64(qty)
		book = mandateInputWithLegs(book, []mandate.Leg{leg})
	}
	return out, leftOut
}

// mandateHedgeExcess is how many of the held contracts are past neutral, and
// the book's loss in the fall as held: a contract goes while the book without
// it is still even or ahead in the fall, so the hedge rests less than one
// contract past neutral and a small move does not trade it, or while the
// hedge makes the rise lose more than the book would without any of it. Both
// are the sale's own rule read from the other side, so a sale to neutral is
// never bought back by the next pass. An unmeasured book buys nothing.
func mandateHedgeExcess(book mandate.Input, leg mandate.Leg, held int) (int, float64) {
	eval := func(bought int) *mandate.Stresses {
		leg.Quantity = float64(bought)
		return mandate.Evaluate(mandateInputWithLegs(book, []mandate.Leg{leg})).Stresses
	}
	now, none := eval(0), eval(held)
	if now == nil || none == nil {
		return 0, 0
	}
	riseRoom := max(0, none.IndexRiseLossBase)
	excess, at := 0, now
	for excess < held {
		next := eval(excess + 1)
		if next == nil {
			return 0, 0
		}
		if next.IndexLossBase > mandateReductionEpsilon && at.IndexRiseLossBase <= riseRoom+mandateReductionEpsilon {
			break
		}
		excess, at = excess+1, next
	}
	return excess, now.IndexLossBase
}

// mandateHedgeCloseRow is the buy-back as a row of the batch: same bucket and
// veto as a cut, rank 0 so it keeps its own clock, neither waiting behind the
// cuts nor holding them (mandateWaitsForBetterRank).
func (e *proposalEngine) mandateHedgeCloseRow(policy protectionPolicy, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, in mandateReductionInput, st *rpc.TradeProposalMandateStatus, batch mandateBatch, c mandateHedgeClose, ccy string) rpc.TradeProposal {
	v := in.Result.Verdict
	effect := rpc.OrderPositionEffectReduce
	if c.qty == c.full {
		effect = rpc.OrderPositionEffectClose
	}
	reason := fmt.Sprintf("the index hedge is past neutral: the book gains %s in a %g%% S&P fall, so what it hedged has gone; buy back %d of %d %s",
		riskcapital.FormatMoney(-c.fall, ccy), mandate.IndexShockPct, c.qty, c.full, briefview.PluralNoun(c.full, "contract"))
	if c.fall >= 0 {
		reason = fmt.Sprintf("the index hedge would make the book lose in a %g%% S&P rise, because what it holds no longer gains enough to pay for it; buy back %d of %d %s",
			mandate.IndexShockPct, c.qty, c.full, briefview.PluralNoun(c.full, "contract"))
	}
	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketMandateReduction, c.row, rpc.OrderActionBuy, c.qty, effect, reason)
	p.Details = []string{
		fmt.Sprintf("takes %s of the hedge's loss in a %g%% rise off the loss measure", riskcapital.FormatMoney(c.lossCut, ccy), mandate.IndexShockPct),
		fmt.Sprintf("sized on the %s verdict of %s (%s), afresh at every verdict", v.Status, mandateClock(v.AsOf), st.VerdictFingerprint),
		"a limit at the ask in US regular hours; the hedge is only ever sold on your device, and only this close is automatic",
		"waits the full veto window even under a latched brake",
	}
	p.Score = c.lossCut
	p.NeverSkipVeto = true
	p.Mandate = &rpc.TradeProposalMandate{
		BatchRows: len(batch.cuts), Phase: rpc.MandatePhaseHedge, Units: c.qty,
		LossBase: batch.lossBefore, LossRoomBase: batch.budget, LossTargetBase: batch.target,
		LegLossBase: c.lossCut, LossCutBase: c.lossCut, LossAfterBase: batch.lossAfter - c.lossCut,
		RiskAnnualBase: batch.riskBefore, BudgetAnnualSD: v.Capital.BudgetAnnualSD, RiskAfterAnnualBase: batch.riskAfter,
		VerdictStatus: v.Status, VerdictAt: v.AsOf, VerdictFingerprint: st.VerdictFingerprint, Episode: st.Episode, BaseCurrency: ccy,
		Lot: 1, Session: riskcapital.MandateSessionDate(v.AsOf),
	}
	return p
}

// hedgeCloseAdmitted is the one future a proposal may order: the reduction's
// buy-back of the index hedge. The future path itself refuses a sale under the
// proposal's source (indexFuturePreviewRefusal).
func hedgeCloseAdmitted(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) bool {
	return prop.Bucket == rpc.TradeProposalBucketMandateReduction && prop.Mandate != nil && prop.Mandate.Phase == rpc.MandatePhaseHedge &&
		strings.EqualFold(prop.Action, rpc.OrderActionBuy) && strings.EqualFold(preview.Draft.Action, rpc.OrderActionBuy) &&
		isIndexFutureContract(prop.Contract) && isIndexFutureContract(preview.Draft.Contract)
}

// mandateBreachSentence says what the batch answers: the loss measure over
// its room, or, inside the room, the owner sleeve's stop with risk still to
// cut.
func mandateBreachSentence(v *mandate.Verdict, room float64, ccy string) string {
	if v.Status == mandate.StatusWithin && riskcapital.MandateStopOver(*v) {
		return fmt.Sprintf("the loss measure is within the mandate's maximum loss, but %s (risk %s a year, over its stop target %s)", riskcapital.MandateOwnerStopSentence(v.OwnerStop, ccy), riskcapital.FormatMoney(v.OwnerStop.UseBase, ccy), riskcapital.FormatMoney(v.OwnerStop.TargetUseBase, ccy))
	}
	return fmt.Sprintf("the verdict reads %s (the loss measure %s is %s of the loss room %s)", v.Status, riskcapital.FormatMoney(mandateLossOf(v), ccy), mandatePctOfRoom(v), riskcapital.FormatMoney(room, ccy))
}

// mandateAction is the reducing side of a held line.
func mandateAction(row rpc.PositionView) string {
	if row.Quantity < 0 {
		return rpc.OrderActionBuy
	}
	return rpc.OrderActionSell
}

// mandateClock is a verdict time as the rows state it.
func mandateClock(at time.Time) string {
	return at.Local().Format("15:04 MST")
}

// mandatePctOfRoom states the verdict's loss measure as a share of the
// loss room.
func mandatePctOfRoom(v *mandate.Verdict) string {
	if v == nil || v.Loss == nil || math.IsInf(v.Loss.RatioToRoom, 0) || v.Loss.RoomBase <= 0 {
		return "all"
	}
	return fmt.Sprintf("%.0f%%", v.Loss.RatioToRoom*100)
}

// mandateLossOf is a verdict's loss measure, zero when it carries none.
func mandateLossOf(v *mandate.Verdict) float64 {
	if v == nil || v.Loss == nil {
		return 0
	}
	return v.Loss.TotalBase
}

// mandateBookDrift compares the book the verdict measured with the positions
// held now, leg by leg; empty when they agree, else the first differences.
func mandateBookDrift(in mandate.Input, pos *rpc.PositionsResult, now time.Time) string {
	held, _, _, _ := mandateLegsFromPositions(pos, in.BaseCurrency, now)
	sum := func(legs []mandate.Leg) (map[string]float64, map[string]string) {
		qty, names := map[string]float64{}, map[string]string{}
		for _, l := range legs {
			qty[l.ID] += l.Quantity
			names[l.ID] = l.Symbol
		}
		return qty, names
	}
	// The verdict splits a holding the owner and a strategy share; the broker
	// holds it whole.
	was, wasNames := sum(mandateMergedLegs(in.Legs))
	is, isNames := sum(held)
	var diffs []string
	for id, q := range was {
		if math.Abs(q-is[id]) > 1e-9 {
			diffs = append(diffs, fmt.Sprintf("%s %g → %g", wasNames[id], q, is[id]))
		}
	}
	for id, q := range is {
		if _, ok := was[id]; !ok && math.Abs(q) > 1e-9 {
			diffs = append(diffs, fmt.Sprintf("%s 0 → %g", isNames[id], q))
		}
	}
	slices.Sort(diffs)
	if len(diffs) > 3 {
		diffs = append(diffs[:3], fmt.Sprintf("%d more", len(diffs)-3))
	}
	return strings.Join(diffs, "; ")
}

// mandateStandingRows keeps the standing batch's rows, in rank order.
func mandateStandingRows(previous []rpc.TradeProposal) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	for _, p := range previous {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Contract.ConID > 0 && p.Quantity > 0 {
			out = append(out, p)
		}
	}
	slices.SortStableFunc(out, func(a, b rpc.TradeProposal) int { return cmp.Compare(a.Mandate.Rank, b.Mandate.Rank) })
	return out
}

// mandateHeldRows carries the standing batch forward, unsent, while no
// verdict can confirm its sizing: every row keeps its key, quantity and
// effect (so its revision and its veto window stand) and says why it waits.
// A row whose position moved since it was sized is dropped; a fresh verdict
// sizes again. Without a standing batch nothing is proposed.
func (e *proposalEngine) mandateHeldRows(policy protectionPolicy, status rpc.ProtectionPolicyStatus, standing []rpc.TradeProposal, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, now time.Time, st *rpc.TradeProposalMandateStatus, why string) ([]rpc.TradeProposal, *rpc.TradeProposalMandateStatus) {
	if len(standing) == 0 {
		return nil, st
	}
	note := "held: " + why + "; not sent, by the daemon or by hand, until a fresh verdict confirms the sizing; the veto window keeps running"
	rows := mandatePositionRows(pos)
	// The hedge's close holds with the cuts and keeps its clock. It is no cut
	// candidate, which is why mandatePositionRows leaves futures out.
	for _, row := range pos.Stocks {
		if heldIndexHedge(row) {
			rows[mandateLegID(row)] = row
		}
	}
	pol := e.rulebookPolicy()
	var out []rpc.TradeProposal
	for _, prev := range standing {
		row, ok := rows[mandateLegID(rpc.PositionView{ConID: prev.Contract.ConID})]
		if !ok || row.Quantity != prev.PositionQuantity {
			continue
		}
		if mandateHedgePut(pol, row) {
			st.LeftOut = append(st.LeftOut, legDesc(row)+mandateProtectionLeftOut)
			continue
		}
		full := int(math.Floor(math.Abs(row.Quantity) + 1e-9))
		if prev.Quantity > full {
			continue
		}
		p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketMandateReduction, row, prev.Action, prev.Quantity, prev.PositionEffect, prev.Reason)
		p.Mandate = rpc.CloneProposalMandate(prev.Mandate)
		p.Mandate.Held, p.Mandate.HoldReason = true, why
		p.NeverSkipVeto = true
		p.Score = prev.Score
		for _, d := range prev.Details {
			if !strings.HasPrefix(d, "held: ") {
				p.Details = append(p.Details, d)
			}
		}
		p.Details = append(p.Details, note)
		enrichProposalPositionContext(&p, row, acct)
		applyMarketEventFlagsToProposal(&p, marketEvents)
		out = append(out, p)
		st.Plan = append(st.Plan, rpc.TradeProposalMandatePlanOrder{Rank: p.Mandate.Rank, Contract: budgetDisplayContract(row), Action: p.Action,
			Units: p.Mandate.Units, Quantity: p.Quantity, Phase: p.Mandate.Phase, LossBase: p.Mandate.LegLossBase, LossCutBase: p.Mandate.LossCutBase, ContributionPct: p.Mandate.ContributionPct, RiskCutAnnualBase: p.Mandate.RiskCutAnnualBase})
	}
	if len(out) == 0 {
		return nil, st
	}
	first := out[0].Mandate
	st.State, st.Held, st.HoldReason, st.Rows = rpc.MandateReductionHeld, true, why, len(out)
	st.VerdictStatus, st.VerdictAt, st.VerdictFingerprint = first.VerdictStatus, first.VerdictAt, first.VerdictFingerprint
	st.RiskAnnualBase, st.BudgetAnnualSD = first.RiskAnnualBase, first.BudgetAnnualSD
	st.LossBase, st.LossRoomBase, st.LossTargetBase = first.LossBase, first.LossRoomBase, first.LossTargetBase
	if st.Episode == "" {
		st.Episode = first.Episode
	}
	st.Reason = fmt.Sprintf("%d standing %s held: %s", len(out), briefview.PluralNoun(len(out), "row"), why)
	return out, st
}

const mandateProtectionLeftOut = " (protection: the reduction never sells it)"

// mandateHedgePut is a hedge-listed long put, which stays whatever it measures
// as, in a fresh batch and in one held over from before: the mandate flattens
// to its hedges.
func mandateHedgePut(pol risk.RulebookPolicy, row rpc.PositionView) bool {
	return row.Quantity > 0 && strings.EqualFold(strings.TrimSpace(row.Right), "P") && pol.IsHedgeSymbol(row.Symbol)
}

// mandatePositionRows indexes the held stock and option rows by leg id.
func mandatePositionRows(pos *rpc.PositionsResult) map[string]rpc.PositionView {
	out := map[string]rpc.PositionView{}
	if pos == nil {
		return out
	}
	for _, row := range pos.Stocks {
		if positionQuotesAsStock(row) {
			if _, seen := out[mandateLegID(row)]; !seen {
				out[mandateLegID(row)] = row
			}
		}
	}
	for _, row := range pos.Options {
		if _, seen := out[mandateLegID(row)]; !seen {
			out[mandateLegID(row)] = row
		}
	}
	return out
}

// mandateMergedLegs sums the verdict's legs per contract, in their order. A
// line the owner and a register entry both hold is split in the verdict
// (strategy_placement.go); the reduction sizes it as one line, its row on
// the position the broker holds, so the entry's units are within its reach,
// and its fill takes the owner's units first, then the entry's (placement
// rule 2, strategy_ledger.go).
func mandateMergedLegs(legs []mandate.Leg) []mandate.Leg {
	index := map[string]int{}
	var out []mandate.Leg
	for _, l := range legs {
		if strings.HasPrefix(l.ID, "sleeve:") {
			if id := mandateLegConID(l.ID); id > 0 {
				l.ID = mandateConLegID(id)
			}
		}
		if i, ok := index[l.ID]; ok {
			out[i].Quantity += l.Quantity
			continue
		}
		index[l.ID] = len(out)
		out = append(out, l)
	}
	return out
}

// mandateCandidates lists the legs the batch may cut, each stock no further
// than the shares its own options leave free. Never cut: a short option
// (buying it back is the owner's: short options come from hand trades, and
// unwinding one with its shares takes a combination order Canary does not
// route), the shares short options are covered by, the shares long options
// would deliver or take at exercise (so an exercise never flips the line), a
// protection leg (a Rulebook-classified index put, a long option that protects its own
// stock, a leg the option policy derives as protection: the budget
// governor's test), a leg of a multi-leg unit (the strategy workflow reduces
// it), a row the owner ignored, and a line a working stop or trail holds
// (netting would hold the row for as long as it works). leftOut names what
// was left out and why; covered names each covered position the batch
// leaves to the owner.
func (e *proposalEngine) mandateCandidates(policy protectionPolicy, in mandateReductionInput, pos *rpc.PositionsResult, now time.Time) (map[string]*mandateCut, []string, []string) {
	rows := mandatePositionRows(pos)
	cfg := policy.Buckets.TrailingStop.Options
	unitLegs, ambiguous := optionExitStrategyScope(pos, directionalOptionIntents(cfg), now)
	pol := e.rulebookPolicy()
	legs := mandateMergedLegs(in.Input.Legs)
	// What each underlying's options hold of its shares, in shares.
	type optionHold struct{ shortCalls, shortPuts, longCalls, longPuts float64 }
	holds := map[string]*optionHold{}
	for _, l := range legs {
		if l.Kind != mandate.KindOption || l.Quantity == 0 {
			continue
		}
		h := holds[l.Underlying]
		if h == nil {
			h = &optionHold{}
			holds[l.Underlying] = h
		}
		shares := math.Abs(l.Quantity) * l.Multiplier
		switch {
		case l.Quantity < 0 && l.Right == "C":
			h.shortCalls += shares
		case l.Quantity < 0 && l.Right == "P":
			h.shortPuts += shares
		case l.Right == "C":
			h.longCalls += shares
		case l.Right == "P":
			h.longPuts += shares
		}
	}
	out := map[string]*mandateCut{}
	var leftOut, covered []string
	for _, leg := range legs {
		row, held := rows[leg.ID]
		if !held || leg.Quantity == 0 || row.Quantity == 0 || (leg.Quantity > 0) != (row.Quantity > 0) {
			continue
		}
		name := legDesc(row)
		if positionWireSecType(row.SecType) == "STK" {
			name = normSym(row.Symbol)
		}
		action := mandateAction(row)
		option := leg.Kind == mandate.KindOption
		switch {
		case option && leg.Quantity < 0:
			leftOut = append(leftOut, name+" (a short option: buying it back is yours, the reduction never does)")
			continue
		case option && (mandateHedgePut(pol, row) || budgetLegRole(cfg, row, pos, unitLegs, ambiguous, pol, now) == risk.IndexPutRoleProtection):
			leftOut = append(leftOut, name+mandateProtectionLeftOut)
			continue
		case option && budgetLegRole(cfg, row, pos, unitLegs, ambiguous, pol, now) == risk.IndexPutRoleUnclassified:
			leftOut = append(leftOut, name+" (index-put classification unavailable; reduction waits for complete position data)")
			continue
		case option && (unitLegs[row.ConID] || ambiguous[normSym(row.Symbol)]):
			leftOut = append(leftOut, name+" (a leg of a multi-leg unit; reduce it through the strategy workflow)")
			continue
		case in.Locked != nil && in.Locked(row.ConID):
			leftOut = append(leftOut, name+" (locked: you keep it out of every reduction)")
			continue
		case in.Ignored != nil && in.Ignored(proposalKey(rpc.TradeProposalBucketMandateReduction, proposalContractFromPosition(row, positionWireSecType(row.SecType)), action)):
			leftOut = append(leftOut, name+" (its row is ignored)")
			continue
		}
		if in.WorkingOrder != nil {
			if found, conditional := in.WorkingOrder(row, action); found && conditional {
				leftOut = append(leftOut, name+" (a working stop or trail holds this line, so the reduction cannot "+strings.ToLower(action)+" beside it and the next line is cut instead)")
				continue
			}
		}
		full := int(math.Floor(math.Min(math.Abs(leg.Quantity), math.Abs(row.Quantity)) + 1e-9))
		if leg.Kind == mandate.KindStock {
			if h := holds[leg.Underlying]; h != nil {
				// A long line covers short calls and stays for the long puts'
				// exercise; a short sale covers short puts and stays for the
				// long calls'.
				cover, deliver, what := h.shortCalls, h.longPuts, "calls"
				if leg.Quantity < 0 {
					cover, deliver, what = h.shortPuts, h.longCalls, "puts"
				}
				shares := math.Abs(row.Quantity)
				if cover > 0 {
					covered = append(covered, fmt.Sprintf("%s: %.0f shares cover short %s", name, math.Min(shares, cover), what))
				}
				if keep := math.Max(cover, deliver); keep > 0 {
					full = min(full, int(math.Floor(shares-keep+1e-9)))
					switch {
					case full > 0:
					case cover > 0:
						leftOut = append(leftOut, fmt.Sprintf("%s (its shares cover short %s: a covered position needs your hand)", name, what))
					default:
						leftOut = append(leftOut, name+" (its shares stay for what the long options on it deliver at exercise)")
					}
				}
			}
		}
		if full <= 0 {
			continue
		}
		c := &mandateCut{id: leg.ID, leg: leg, row: row, full: full, step: 1}
		if leg.Kind == mandate.KindStock {
			c.step = mandateShareLot(full)
		} else if paid, _, ok, _ := risk.PremiumAtRiskLeg(mandateOptionPremiumInput(row, in.Input.BaseCurrency)); ok {
			c.paid = paid
		}
		out[leg.ID] = c
	}
	return out, leftOut, covered
}

// mandateShareLot is the lot a stock cut moves in: a tenth of the line at
// most, in round numbers, so a cut is a whole number of shares a trader
// would type and small moves in the risk do not re-size it.
func mandateShareLot(shares int) int {
	switch {
	case shares >= 1000:
		return 100
	case shares >= 100:
		return 10
	default:
		return 1
	}
}

// mandateSizer sizes one batch on the verdict's book.
type mandateSizer struct {
	in         mandate.Input
	candidates map[string]*mandateCut
	ids        []string
	cuts       []*mandateCut
	// budget is the loss room and target the share of it the batch sizes to;
	// volBudget the volatility budget the expiry gate judges an exercise by.
	budget    float64
	target    float64
	volBudget float64
	leftOut   []string
	// expiry and sessions are the expiry gate's cuts, which lead every pass.
	expiry   map[string]int
	sessions map[string]int
}

// book is the evaluator input with every cut applied, over in place of a
// cut's own units.
func (z *mandateSizer) book(over map[string]int) mandate.Input {
	out := z.in
	out.Legs = slices.Clone(z.in.Legs)
	for i := range out.Legs {
		l := &out.Legs[i]
		units := 0
		if c, ok := z.candidates[l.ID]; ok {
			units = c.units
		}
		if u, ok := over[l.ID]; ok {
			units = u
		}
		if units <= 0 {
			continue
		}
		cut := math.Min(float64(units), math.Abs(l.Quantity))
		if l.Quantity > 0 {
			l.Quantity -= cut
		} else {
			l.Quantity += cut
		}
	}
	return out
}

// eval evaluates book(over).
func (z *mandateSizer) eval(over map[string]int) mandate.Verdict {
	return mandate.Evaluate(z.book(over))
}

// commit applies one leg's cut, the leg joining the batch in the given
// phase the first time.
func (z *mandateSizer) commit(c *mandateCut, units int, phase string) {
	if units <= c.units {
		return
	}
	c.units = units
	if !slices.Contains(z.cuts, c) {
		c.phase = phase
		z.cuts = append(z.cuts, c)
	}
}

// move sizes one leg's next cut against f to limit, on the leg's own grid.
// It returns the cut, and false when no step lowers f.
func (z *mandateSizer) move(c *mandateCut, f func(over map[string]int) float64, limit float64) (int, bool) {
	return mandateCutTo(c, c.units, func(u int) float64 { return f(map[string]int{c.id: u}) }, limit)
}

// mandateSizeBatch sizes the batch afresh on the verdict's book, the sleeve
// furthest over its allocation first. The allocations' order never stops short where
// the whole book's order (largest contributor first) reaches the target:
// the reduction protects the whole book first, so it then takes that one.
func mandateSizeBatch(verdictBook mandate.Input, candidates map[string]*mandateCut, standing []rpc.TradeProposal, now time.Time) mandateBatch {
	for id, c := range candidates {
		c.sleeve = verdictBook.Allocations.SleeveOf(id)
	}
	return mandateSizeBatchBy(verdictBook, candidates, standing, now)
}

// mandateSizeBatchBy sizes one batch on the verdict's book: cut by cut,
// re-evaluating the book after each, the gap breaches and then the largest
// premium at risk left, name by name, to 0.95 × the loss room; then the
// expiry gate, sizing again around any option it cuts; then the damping
// against the standing batch.
func mandateSizeBatchBy(verdictBook mandate.Input, candidates map[string]*mandateCut, standing []rpc.TradeProposal, now time.Time) mandateBatch {
	in := verdictBook
	in.Legs = mandateMergedLegs(verdictBook.Legs)
	z := &mandateSizer{in: in, candidates: candidates, expiry: map[string]int{}, sessions: map[string]int{}}
	base := mandate.Evaluate(in)
	z.budget = mandate.LossRoomBase(in.Policy, in.Capital)
	z.target = mandateReductionTargetFactor * z.budget
	z.volBudget = base.Capital.BudgetAnnualSD
	for _, rep := range base.Legs {
		if c, ok := candidates[rep.ID]; ok {
			c.contribution, c.loss, c.value = rep.ContributionPct, rep.LossBase, math.Abs(rep.ValueBase)
			// The batch's order is the relief on the verdict itself; a later
			// pass re-reads c.loss as what is left of the leg, which must not
			// move its place (a leg cut in the gap phase and re-read as its
			// remainder once ranked last).
			c.relief = mandateRelief(max(c.loss, c.paid), c.value)
		}
	}
	for id := range candidates {
		z.ids = append(z.ids, id)
	}
	slices.Sort(z.ids)
	for pass := 0; ; pass++ {
		z.reset()
		z.sizeMain()
		if pass == 3 || !z.expiryGate(now) {
			break
		}
	}
	mandateKeepStanding(z, standing)
	batch := mandateBatch{budget: z.budget, target: z.target, leftOut: z.leftOut}
	if base.Risk != nil {
		batch.riskBefore = base.Risk.SDAnnualBase
	}
	if base.Loss != nil {
		batch.lossBefore = base.Loss.TotalBase
	}
	// Expiry cuts lead the batch; the rest go nearest expiry first, options
	// before shares, and within an expiry cheapest relief first: the most of
	// the loss measure removed per unit of market value given up, whatever
	// name or phase cut them.
	batch.cuts = slices.DeleteFunc(slices.Clone(z.cuts), func(c *mandateCut) bool { return c.units <= 0 })
	slices.SortStableFunc(batch.cuts, func(a, b *mandateCut) int {
		if c := cmp.Compare(boolRank(a.phase != rpc.MandatePhaseExpiry), boolRank(b.phase != rpc.MandatePhaseExpiry)); c != 0 {
			return c
		}
		return mandateCheaperFirst(a, b)
	})
	riskBefore, lossBefore := batch.riskBefore, batch.lossBefore
	applied := map[string]int{}
	for id := range candidates {
		applied[id] = 0
	}
	for i, c := range batch.cuts {
		c.rank = i + 1
		applied[c.id] = c.units
		after := z.eval(applied)
		risk, loss := mandateRisk(after), mandateLoss(after)
		if math.IsInf(risk, 0) {
			risk = riskBefore
		}
		if math.IsInf(loss, 0) {
			loss = lossBefore
		}
		c.riskCut, c.lossCut = riskBefore-risk, lossBefore-loss
		riskBefore, lossBefore = risk, loss
	}
	batch.riskAfter, batch.lossAfter = riskBefore, lossBefore
	batch.reached = mandateTargetReached(z.eval(nil), batch.target)
	return batch
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// mandateKeepStanding damps the batch against small moves of the risk: a
// line whose position has not moved keeps the last generation's cut when the
// fresh one is smaller by no more than one step (never kept larger than
// that, and never kept where the fresh batch drops the line), so a steady
// risk does not re-size, and re-revise, a row every verdict.
func mandateKeepStanding(z *mandateSizer, standing []rpc.TradeProposal) {
	for _, p := range standing {
		c, ok := z.candidates[mandateLegID(rpc.PositionView{ConID: p.Contract.ConID})]
		if !ok || p.PositionQuantity != c.row.Quantity {
			continue
		}
		c.prevUnits, c.prevQty = p.Mandate.Units, p.Quantity
		if c.units > 0 && c.units < p.Mandate.Units && p.Mandate.Units <= min(c.units+c.step, c.full) {
			c.units = p.Mandate.Units
		}
	}
}

// reset starts a sizing pass from the expiry gate's cuts alone.
func (z *mandateSizer) reset() {
	z.cuts, z.leftOut = nil, nil
	for _, c := range z.candidates {
		c.units, c.phase, c.gapLoss, c.gapCap, c.sessions = 0, "", nil, nil, nil
	}
	ids := make([]string, 0, len(z.expiry))
	for id := range z.expiry {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c := z.candidates[id]
		s := z.sessions[id]
		c.units, c.phase, c.sessions = z.expiry[id], rpc.MandatePhaseExpiry, &s
		z.cuts = append(z.cuts, c)
	}
}

// sizeMain cuts gap breaches first, then the premium at risk left, the
// cheapest relief first, until
// the loss measure reaches the target or nothing reduces further. Inside the target only
// the owner sleeve's stop can be left, cut in its own sleeve alone by the
// sleeve's volatility, as before.
func (z *mandateSizer) sizeMain() {
	skipped := map[string]bool{}
	exhausted := map[string]bool{}
	for range mandateReductionMaxCuts {
		v := z.eval(nil)
		if math.IsInf(mandateRisk(v), 0) || math.IsInf(mandateLoss(v), 0) {
			return
		}
		if name := mandateFirstBreach(v, skipped); name != "" {
			if !z.gapStep(v, name) {
				skipped[name] = true
				z.leftOut = append(z.leftOut, name+" (its gap loss is over the cap, but no held leg of it can be reduced to bring it under)")
			}
			continue
		}
		// The book at its target: only the owner sleeve's stop can be left,
		// and it is cut in its own sleeve alone, nothing of the machine's.
		stopPhase := mandateLoss(v) <= z.target+mandateReductionEpsilon
		if stopPhase && !riskcapital.MandateStopOver(v) {
			return
		}
		var top *mandateCut
		if stopPhase {
			contribution := map[string]float64{}
			for _, rep := range v.Legs {
				contribution[rep.ID] = rep.ContributionPct
			}
			for _, id := range z.ids {
				c := z.candidates[id]
				if z.in.Allocations.SleeveOf(c.id) != v.OwnerStop.Sleeve || c.units >= c.full || exhausted[c.id] || contribution[c.id] <= mandateReductionEpsilon {
					continue
				}
				if top == nil || contribution[c.id] > contribution[top.id] {
					top = c
				}
			}
			if top == nil {
				return
			}
			// The stop's cut: the smallest step that takes the sleeve's use to
			// its stop target, half its risk at the stop.
			units, ok := z.move(top, func(over map[string]int) float64 { return mandateSleeveUseOf(z.eval(over), v.OwnerStop.Sleeve) }, v.OwnerStop.TargetUseBase)
			if !ok {
				exhausted[top.id] = true
				continue
			}
			z.commit(top, units, rpc.MandatePhaseStop)
			continue
		}
		top = z.cheapestPremium(v, exhausted)
		if top == nil {
			return
		}
		units, ok := z.move(top, func(over map[string]int) float64 { return mandateLoss(z.eval(over)) }, z.target)
		if !ok {
			exhausted[top.id] = true
			continue
		}
		z.commit(top, units, rpc.MandatePhasePremium)
	}
}

// cheapestPremium picks the next premium cut: the leg still reducible that
// gives the cheapest relief per unit of market value given up. The batch then
// sells its cuts nearest expiry first (mandateCheaperFirst). A deep
// out-of-the-money option, whose premium at risk is its price paid while it
// is worth little, goes first; a dated option worth about what it cost next;
// shares, whose loss to the stop is a fraction of their value, last. Ties go
// to the larger loss.
//
// The loss measure counts an option at its value, so every
// option removes its own value from the measure and that ratio no longer
// tells one from another. The order therefore keeps the figure it was decided
// on, the option's premium at risk over its value (mandateCut.paid), read
// once on the verdict; a share line keeps its loss to the stop over its
// value as it stands after each cut.
func (z *mandateSizer) cheapestPremium(v mandate.Verdict, exhausted map[string]bool) *mandateCut {
	legLoss, legValue := map[string]float64{}, map[string]float64{}
	for _, rep := range v.Legs {
		legLoss[rep.ID], legValue[rep.ID] = rep.LossBase, math.Abs(rep.ValueBase)
	}
	relief := func(c *mandateCut) float64 {
		if c.paid > 0 {
			return c.relief
		}
		return mandateRelief(legLoss[c.id], legValue[c.id])
	}
	var top *mandateCut
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.units >= c.full || exhausted[c.id] || legLoss[c.id] <= mandateReductionEpsilon {
			continue
		}
		if top == nil {
			top = c
			continue
		}
		if rc, rt := relief(c), relief(top); rc > rt || rc == rt && legLoss[c.id] > legLoss[top.id] {
			top = c
		}
	}
	if top != nil {
		top.loss = legLoss[top.id]
	}
	return top
}

// mandateRelief is a cut's loss removed per unit of value given up; a leg
// worth nothing removes its loss for free.
func mandateRelief(loss, value float64) float64 {
	if value <= mandateReductionEpsilon {
		return math.Inf(1)
	}
	return loss / value
}

// mandateCheaper reports whether a cut removing loss a for value av is
// cheaper relief than one removing b for bv: the higher relief, then the
// larger loss.
func mandateCheaper(a, av, b, bv float64) bool {
	ra, rb := mandateRelief(a, av), mandateRelief(b, bv)
	if ra != rb {
		return ra > rb
	}
	return a > b
}

// mandateCheaperFirst orders two sized cuts: the nearer expiry first,
// options before shares, then the higher relief on the verdict, the
// contract id breaking a tie so the order is stable across verdicts.
func mandateCheaperFirst(a, b *mandateCut) int {
	if c := cmp.Compare(mandateExpiryKey(a), mandateExpiryKey(b)); c != 0 {
		return c
	}
	if c := cmp.Compare(b.relief, a.relief); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

// mandateExpiryKey sorts a cut by its option's expiry, nearest first; a
// share line, which never expires, sorts after every option: the earlier
// expiries sell first.
func mandateExpiryKey(c *mandateCut) string {
	if c.leg.Kind != mandate.KindOption {
		return "99999999"
	}
	if e := strings.ReplaceAll(strings.TrimSpace(c.row.Expiry), "-", ""); e != "" {
		return e
	}
	return "99999998"
}

// mandateSleeveUseOf is one sleeve's use on a verdict: its allocation's use,
// or, with every leg in one sleeve, the book's risk; +Inf unmeasured.
func mandateSleeveUseOf(v mandate.Verdict, sleeve string) float64 {
	if risk := mandateRisk(v); math.IsInf(risk, 0) {
		return risk
	}
	if a, ok := v.Allocation(sleeve); ok {
		return a.UseBase
	}
	return v.Risk.SDAnnualBase
}

// gapStep cuts a gap loser of one breached name, the cheapest relief first
// (gap loss removed per unit of value given up), the losers tried in order
// until one lowers the name's gap loss; false when none can. A gap
// cut never leaves the book riskier than before it.
func (z *mandateSizer) gapStep(v mandate.Verdict, name string) bool {
	loss, capBase := mandateGapLoss(v, name)
	var report mandate.UnderlyingReport
	for _, u := range v.Underlyings {
		if u.Underlying == name {
			report = u
		}
	}
	up := report.GapUpLossBase != nil && *report.GapUpLossBase > report.GapDownLossBase
	// The gap the name was stressed by: a broad index takes the index gap.
	shock := report.GapShockPct
	if shock <= 0 && v.Stresses != nil {
		shock = v.Stresses.GapShockPct
	}
	riskNow := mandateRisk(v)
	var losers []*mandateCut
	losses := map[string]float64{}
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.units >= c.full || c.leg.Underlying != name {
			continue
		}
		if l := mandateLegGapLoss(z.in, c.leg, math.Abs(c.leg.Quantity)-float64(c.units), shock, up); l > mandateReductionEpsilon {
			losers = append(losers, c)
			losses[c.id] = l
		}
	}
	// The gap loss removed per unit of value given up decides which loser
	// goes first, as in the premium phase.
	slices.SortStableFunc(losers, func(a, b *mandateCut) int {
		if mandateCheaper(losses[a.id], a.value, losses[b.id], b.value) {
			return -1
		}
		if mandateCheaper(losses[b.id], b.value, losses[a.id], a.value) {
			return 1
		}
		return cmp.Compare(a.id, b.id)
	})
	for _, c := range losers {
		units, ok := z.move(c, func(over map[string]int) float64 {
			after := z.eval(over)
			if mandateRisk(after) > riskNow+mandateReductionEpsilon {
				return math.Inf(1)
			}
			l, _ := mandateGapLoss(after, name)
			return l
		}, capBase)
		if !ok {
			continue
		}
		z.commit(c, units, rpc.MandatePhaseGap)
		c.gapLoss, c.gapCap = new(loss), new(capBase)
		return true
	}
	return false
}

// expiryGate checks the planned book against the exercise of every
// in-the-money long option within three sessions of expiry: where the
// delivered shares alone would push the planned book over budget, adding
// risk, the option is cut, ahead of the batch, by the fewest contracts that
// keep the exercised book inside the target, or closed. It reports whether
// any expiry cut grew, so the batch is sized again around it.
func (z *mandateSizer) expiryGate(now time.Time) bool {
	held := z.eval(nil)
	if !mandateTargetReached(held, z.target) {
		return false // over anyway: the exercise is not what pushes it
	}
	grew := false
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.units >= c.full || c.leg.Kind != mandate.KindOption || c.leg.Quantity <= 0 || !mandateInTheMoney(c.leg) {
			continue
		}
		sessions, ok := mandateSessionsToExpiry(c.row.Expiry, now)
		if !ok || sessions > mandateReductionExpirySessions {
			continue
		}
		exercised := func(units int) mandate.Verdict {
			return mandate.Evaluate(mandateExercise(z.book(map[string]int{c.id: units}), c.leg, c.full-units))
		}
		ex := exercised(c.units)
		if math.IsInf(mandateRisk(ex), 0) || !mandateExerciseOverBudget(ex, z.volBudget) || !mandateExerciseAddsRisk(ex, held) {
			continue
		}
		units := c.full
		steps := mandateCutSteps(c, c.units)
		if first := mandateFirst(steps, func(u int) bool { return mandateExerciseFits(exercised(u), z.volBudget) }); first >= 0 {
			units = steps[first]
		}
		if units > z.expiry[id] {
			z.expiry[id], z.sessions[id], grew = units, sessions, true
		}
	}
	return grew
}

// mandateExerciseOverBudget reports an exercised book whose volatility is
// over the volatility budget or that breaches a gap cap: the delivered
// shares carry no premium, so the exercise is judged by the sizing input
// the loss measure does not see.
func mandateExerciseOverBudget(v mandate.Verdict, volBudget float64) bool {
	return mandateRisk(v) > volBudget+mandateReductionEpsilon || v.Stresses != nil && len(v.Stresses.GapBreaches) > 0
}

// mandateExerciseFits reports an exercised book with its volatility at or
// under the sizing target and no gap breach.
func mandateExerciseFits(v mandate.Verdict, volBudget float64) bool {
	return mandateRisk(v) <= mandateReductionTargetFactor*volBudget+mandateReductionEpsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0)
}

// mandateRisk is a verdict's annual risk; +Inf when it was not measured.
func mandateRisk(v mandate.Verdict) float64 {
	if v.Status == mandate.StatusUnknown || v.Risk == nil {
		return math.Inf(1)
	}
	return v.Risk.SDAnnualBase
}

// mandateLoss is a verdict's loss measure; +Inf when it was not measured.
func mandateLoss(v mandate.Verdict) float64 {
	if v.Status == mandate.StatusUnknown || v.Loss == nil {
		return math.Inf(1)
	}
	return v.Loss.TotalBase
}

// mandateTargetReached reports a verdict with the loss measure at or under
// the target, no gap breach and the owner sleeve's stop, when engaged, with
// nothing left to cut: the book the next verdict reads within and sizes
// nothing on.
func mandateTargetReached(v mandate.Verdict, target float64) bool {
	return mandateLoss(v) <= target+mandateReductionEpsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0) && !riskcapital.MandateStopOver(v)
}

// mandateGapLoss is one name's gap loss on a verdict; zero when it holds
// nothing of the name any more.
func mandateGapLoss(v mandate.Verdict, name string) (loss, capBase float64) {
	for _, u := range v.Underlyings {
		if u.Underlying == name {
			return u.GapLossBase, u.GapCapBase
		}
	}
	if v.Stresses != nil {
		capBase = v.Stresses.GapCapBase
	}
	return 0, capBase
}

// mandateFirstBreach names the first gap breach not given up on.
func mandateFirstBreach(v mandate.Verdict, skipped map[string]bool) string {
	if v.Stresses == nil {
		return ""
	}
	for _, name := range v.Stresses.GapBreaches {
		if !skipped[name] {
			return name
		}
	}
	return ""
}

// mandateCutSteps lists the cuts a leg may take above from: each lot on its
// grid, up to the whole line.
func mandateCutSteps(c *mandateCut, from int) []int {
	var out []int
	for k := from/c.step + 1; ; k++ {
		u := min(k*c.step, c.full)
		if u > from {
			out = append(out, u)
		}
		if u >= c.full {
			return out
		}
	}
}

// mandateFirst is the index of the first cut for which ok holds, ok being
// false then true along cuts; -1 when it holds for none.
func mandateFirst(cuts []int, ok func(int) bool) int {
	lo, hi := 0, len(cuts)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if ok(cuts[mid]) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo == len(cuts) {
		return -1
	}
	return lo
}

// mandateArgMin is the index of the smallest value of f along cuts, the
// first on a tie. f is convex along one leg's cuts (risk is a norm of P&L
// linear in the cut, a gap loss the larger of two linear losses), so the
// first cut after which f stops falling is the minimum.
func mandateArgMin(cuts []int, f func(int) float64) int {
	lo, hi := 0, len(cuts)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if f(cuts[mid+1]) >= f(cuts[mid])-mandateReductionEpsilon {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// mandateCutTo sizes one leg's cut above from against a convex f: the
// smallest step that brings f to limit or under, or, when no step does, the
// step at which f is least. improved is false when no step lowers f at all.
func mandateCutTo(c *mandateCut, from int, f func(int) float64, limit float64) (units int, improved bool) {
	cuts := append([]int{from}, mandateCutSteps(c, from)...)
	memo := map[int]float64{}
	g := func(u int) float64 {
		if v, ok := memo[u]; ok {
			return v
		}
		v := f(u)
		memo[u] = v
		return v
	}
	best := mandateArgMin(cuts, g)
	if best == 0 || g(cuts[best]) >= g(from)-mandateReductionEpsilon {
		return from, false
	}
	if g(cuts[best]) <= limit+mandateReductionEpsilon {
		first := mandateFirst(cuts[1:best+1], func(u int) bool { return g(u) <= limit+mandateReductionEpsilon })
		return cuts[1+first], true
	}
	return cuts[best], true
}

// mandateExerciseAddsRisk reports an exercise that leaves the book riskier
// than holding the option: more annual risk, or a gap breach the held book
// does not have.
func mandateExerciseAddsRisk(exercised, held mandate.Verdict) bool {
	if mandateRisk(exercised) > mandateRisk(held)+mandateReductionEpsilon {
		return true
	}
	if exercised.Stresses == nil {
		return false
	}
	for _, name := range exercised.Stresses.GapBreaches {
		if held.Stresses == nil || !slices.Contains(held.Stresses.GapBreaches, name) {
			return true
		}
	}
	return false
}

// mandateInTheMoney reports a long option that would be exercised: a call
// with the spot above the strike, a put below it.
func mandateInTheMoney(l mandate.Leg) bool {
	switch l.Right {
	case "C":
		return l.Spot > l.Strike
	case "P":
		return l.Spot < l.Strike
	}
	return false
}

// mandateExercise returns the book with keep contracts of the option leg
// exercised: the leg itself gone and the delivered shares in its place, long
// for a call and short for a put, at the spot.
func mandateExercise(book mandate.Input, leg mandate.Leg, keep int) mandate.Input {
	out := book
	out.Legs = slices.Clone(book.Legs)
	for i := range out.Legs {
		if out.Legs[i].ID == leg.ID {
			out.Legs[i].Quantity = 0
		}
	}
	shares := float64(keep) * leg.Multiplier
	if leg.Right == "P" {
		shares = -shares
	}
	out.Legs = append(out.Legs, mandate.Leg{ID: "exercise:" + leg.ID, Symbol: leg.Underlying, Underlying: leg.Underlying, Kind: mandate.KindStock,
		Quantity: shares, Multiplier: 1, Currency: leg.Currency, Spot: leg.Spot})
	return out
}

// mandateLegGapLoss is the loss, in base currency, of qty units of one leg
// in the one-name gap (down, or up for the breach that loses on the upside):
// positive when the leg loses, so a hedge never counts as a loser.
func mandateLegGapLoss(in mandate.Input, leg mandate.Leg, qty, gapShockPct float64, up bool) float64 {
	factor := 1 - gapShockPct/100
	if up {
		factor = 1 + gapShockPct/100
	}
	if leg.Quantity < 0 {
		qty = -qty
	}
	value := func(spot float64) float64 {
		if leg.Kind == mandate.KindOption {
			if leg.IV == nil {
				return 0
			}
			return qty * leg.Multiplier * mandate.OptionPrice(leg.Right == "C", spot, leg.Strike, leg.TimeToExpiryYears, *leg.IV)
		}
		return qty * leg.Multiplier * spot
	}
	fx := 1.0
	if ccy := strings.ToUpper(leg.Currency); ccy != "" && ccy != strings.ToUpper(in.BaseCurrency) {
		fx = in.FXNow[ccy]
	}
	return (value(leg.Spot) - value(leg.Spot*factor)) * fx
}

// mandateSessionsToExpiry counts the US option sessions after today up to
// and including the expiry day; zero on the expiry day itself. False when
// the expiry cannot be read.
func mandateSessionsToExpiry(expiryYMD string, now time.Time) (int, bool) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		ny = time.UTC
	}
	day, err := time.ParseInLocation("20060102", strings.TrimSpace(expiryYMD), ny)
	if err != nil {
		return 0, false
	}
	local := now.In(ny)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, ny)
	if !day.After(today) {
		return 0, true
	}
	if day.Sub(today) > 14*24*time.Hour {
		return 99, true // far beyond the gate; the calendar is not consulted
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	sessions := 0
	for d := today.AddDate(0, 0, 1); !d.After(day); d = d.AddDate(0, 0, 1) {
		noon := time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, ny)
		s, err := cal.SessionAt(marketcal.MarketUSOptions, noon)
		if err != nil || s.State == marketcal.StateUnknown {
			// No calendar: a weekday counts.
			if d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
				sessions++
			}
			continue
		}
		if s.State == marketcal.StateRegular || s.State == marketcal.StateEarlyClose {
			sessions++
		}
	}
	return sessions, true
}

// mandateMoneyOrderLimit is the most units one order may carry under the
// money caps in force at the row's mark: max_order_notional as the issuer
// trim and the governor apply it, and the [order_limits] cap in base
// currency when the row's rate is known. Never below one, as the governor's:
// one unit above a cap is the order gate's to judge, which admits it only as
// a delta-reducing exit. Zero when nothing bounds it.
func mandateMoneyOrderLimit(row rpc.PositionView, base string, maxOrderNotional, capBase float64) int {
	mark := math.Abs(row.Mark)
	if mark <= 0 {
		mark = math.Abs(row.ValuationMark)
	}
	if mark <= 0 || maxOrderNotional <= 0 && capBase <= 0 {
		return 0
	}
	unit := mark * float64(max(row.Multiplier, 1))
	limit := 0
	if maxOrderNotional > 0 {
		limit = int(math.Floor(maxOrderNotional / unit))
	}
	if capBase > 0 {
		if rate, ok := positionBaseRate(row, base); ok && rate > 0 {
			// A positive cap may admit zero whole units. Keep it binding;
			// only an absent cap yields to the other limit before the
			// existing one-unit exit exception is applied below.
			if byCap := int(math.Floor(capBase / (unit * rate))); maxOrderNotional <= 0 || byCap < limit {
				limit = byCap
			}
		}
	}
	return max(1, limit)
}

// mandateCycleQuantity is this cycle's order for a planned cut: no more
// shares than are free of cover with the short options as they are held now
// (a buyback goes first and must fill before the shares it frees are sold),
// held to the money caps, and an option to max_option_contracts as well
// unless the order gate would pass it as a delta-reducing exit (in.Exits,
// the gate's own test: a cut the gate does not admit past the contract cap
// was refused at every send, so that one keeps the cap).
// A kept cut keeps its order while the caps still admit it, so a moving
// mark does not re-size it; an order last held within the contract cap is
// sized again once the gate lifts that cap. waits says why the order is
// below the cut, and names the order as it is kept, not the cap of the
// cycle that set it (a kept order under a cap that no longer
// binds read "the batch asks for 150; " with nothing after, and one kept at
// 110 under a cap now at 111 named the 111).
func mandateCycleQuantity(c *mandateCut, in mandateReductionInput, base string) (int, string) {
	qty := c.units
	limit := mandateMoneyOrderLimit(c.row, base, in.MaxOrderNotional, in.OrderCapBase)
	if limit > 0 {
		qty = min(qty, limit)
	}
	lifted := false
	if contracts := in.MaxOptionContracts; contracts > 0 && positionWireSecType(c.row.SecType) == "OPT" && qty > contracts {
		if lifted = in.Exits.admits(c.row, mandateAction(c.row), qty); !lifted {
			limit, qty = contracts, contracts
		}
	}
	capped := limit > 0 && c.units > limit
	kept := c.units == c.prevUnits && c.prevQty > 0 && c.prevQty < qty && !(lifted && c.prevQty <= in.MaxOptionContracts)
	if kept {
		qty = c.prevQty
	}
	qty = max(0, min(qty, c.full))
	waits := ""
	switch {
	case qty >= c.units:
	case kept && capped:
		waits = fmt.Sprintf("the order caps hold one order to %d; this order is kept at %d, the size the caps admitted last cycle, so a moving mark does not re-size it, and the next cycle measures the rest", limit, qty)
	case kept:
		waits = fmt.Sprintf("this order is kept at %d, the size the order caps admitted last cycle, so a moving mark does not re-size it; the next cycle measures the rest", qty)
	case capped:
		waits = fmt.Sprintf("the order caps hold one order to %d, and the next cycle measures the rest", limit)
	}
	return qty, waits
}

// mandateReductionRow builds one row of the batch: a reduce-only order of
// qty on the leg this cycle, with the arithmetic and the verdict it was
// sized on. Every row is NeverSkipVeto.
func (e *proposalEngine) mandateReductionRow(policy protectionPolicy, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, in mandateReductionInput, st *rpc.TradeProposalMandateStatus, batch mandateBatch, c *mandateCut, qty int, waits, ccy string) rpc.TradeProposal {
	row := c.row
	action := mandateAction(row)
	effect := rpc.OrderPositionEffectReduce
	if qty == c.full && c.full == int(math.Ceil(math.Abs(row.Quantity))) {
		effect = rpc.OrderPositionEffectClose
	}
	unit := "shares"
	if c.leg.Kind == mandate.KindOption {
		unit = briefview.PluralNoun(c.full, "contract")
	}
	verb := "sell"
	if action == rpc.OrderActionBuy {
		verb = "buy back"
	}
	v := in.Result.Verdict
	risk := fmt.Sprintf("the loss measure %s is %s of the mandate's loss room %s (%s)", riskcapital.FormatMoney(batch.lossBefore, ccy), mandatePctOfRoom(v), riskcapital.FormatMoney(batch.budget, ccy), v.Status)
	order := fmt.Sprintf("%s %d of %d %s", verb, qty, c.full, unit)
	if qty < c.units {
		order += fmt.Sprintf(" now (the full plan asks for %d; %s)", c.units, waits)
	}
	var why string
	switch {
	case c.phase == rpc.MandatePhaseExpiry:
		sessions := 0
		if c.sessions != nil {
			sessions = *c.sessions
		}
		why = fmt.Sprintf("in the money %d %s before expiry; exercised, the delivered shares would push the reduced book's volatility over its budget, so it goes first", sessions, briefview.PluralNoun(sessions, "session"))
	case c.phase == rpc.MandatePhaseGap:
		loss, capBase := 0.0, 0.0
		if c.gapLoss != nil {
			loss = *c.gapLoss
		}
		if c.gapCap != nil {
			capBase = *c.gapCap
		}
		why = fmt.Sprintf("a gap in %s would lose %s, over the cap %s", c.leg.Underlying, riskcapital.FormatMoney(loss, ccy), riskcapital.FormatMoney(capBase, ccy))
	case c.phase == rpc.MandatePhaseStop && v.OwnerStop != nil:
		why = fmt.Sprintf("%s: the largest risk contributor left in %s, cut to half the sleeve's risk at the stop (%s a year) (%.0f%% of the risk)",
			riskcapital.MandateOwnerStopSentence(v.OwnerStop, ccy), riskcapital.SleeveName(c.sleeve), riskcapital.FormatMoney(v.OwnerStop.TargetUseBase, ccy), c.contribution)
	default:
		why = fmt.Sprintf("the cheapest relief left, %s in %s: %s of the loss measure for %s of value", c.leg.Underlying, riskcapital.SleeveName(c.sleeve), riskcapital.FormatMoney(c.loss, ccy), riskcapital.FormatMoney(c.value, ccy))
		if c.paid > 0 {
			why = fmt.Sprintf("the cheapest relief left, %s in %s: premium at risk %s against %s of value", c.leg.Underlying, riskcapital.SleeveName(c.sleeve), riskcapital.FormatMoney(c.paid, ccy), riskcapital.FormatMoney(c.value, ccy))
		}
	}
	reason := fmt.Sprintf("%s; %s: %s; the full plan projects the loss measure to %s if all planned units fill", risk, why, order, riskcapital.FormatMoney(batch.lossAfter, ccy))
	if batch.reached {
		reason += fmt.Sprintf(", inside the %s target", riskcapital.FormatMoney(batch.target, ccy))
	} else {
		reason += fmt.Sprintf(", short of the %s target", riskcapital.FormatMoney(batch.target, ccy))
	}
	details := []string{
		fmt.Sprintf("loss measure %s · loss room %s · target %s (%.0f%% of the room, the full plan's sizing objective)", riskcapital.FormatMoney(batch.lossBefore, ccy), riskcapital.FormatMoney(batch.budget, ccy), riskcapital.FormatMoney(batch.target, ccy), mandateReductionTargetFactor*100),
		fmt.Sprintf("planned cut %d of %d, acted on in this order; if all %d planned %s fill, this cut takes %s off the loss measure and %s a year off the volatility", c.rank, len(batch.cuts), c.units, unit, riskcapital.FormatMoney(c.lossCut, ccy), riskcapital.FormatMoney(c.riskCut, ccy)),
		fmt.Sprintf("volatility %s a year against the sizing budget %s, the 1-day swing beside the loss measure", riskcapital.FormatMoney(batch.riskBefore, ccy), riskcapital.FormatMoney(v.Capital.BudgetAnnualSD, ccy)),
	}
	if c.phase != rpc.MandatePhasePremium && c.phase != rpc.MandatePhaseStop {
		details = append(details, fmt.Sprintf("%.0f%% of the risk on the verdict", c.contribution))
	}
	if stop := v.OwnerStop; stop != nil && stop.Engaged {
		details = append(details, fmt.Sprintf("owner sleeve stop: %.0f%% below its high-water mark %s, stop %g%%, releases under %g%%; engaged since %s, reduce-only to %s a year, half its risk %s at the stop, the target pinned until the release",
			stop.DrawdownPct, riskcapital.FormatMoney(stop.HWMRiskBase, ccy), stop.StopPct, stop.ReleasePct, mandateClock(stop.EngagedAt), riskcapital.FormatMoney(stop.TargetUseBase, ccy), riskcapital.FormatMoney(stop.UseAtStopBase, ccy)))
	}
	details = append(details, fmt.Sprintf("sized on the %s verdict of %s (%s), afresh at every verdict", v.Status, mandateClock(v.AsOf), st.VerdictFingerprint))
	if qty < c.units {
		details = append(details, fmt.Sprintf("current order: %d of %d planned %s; %s; after it fills, a fresh verdict measures the remaining cut from the resulting holding", qty, c.units, unit, waits))
	}
	if effect == rpc.OrderPositionEffectClose {
		details = append(details, "full close: the target leaves nothing of this line to keep")
	}
	if !batch.reached {
		note := "even if the full plan fills, its projection does not reach the target; there is no further eligible cut on this verdict"
		if len(batch.leftOut) > 0 {
			note += " (left out: " + strings.Join(batch.leftOut, "; ") + ")"
		}
		details = append(details, note)
	}
	details = append(details, "waits the full veto window even under a latched brake: a reduction to budget is a discretionary-scale action, not a stop; re-sized within this breach, it keeps its veto clock")

	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketMandateReduction, row, action, qty, effect, reason)
	p.Details = details
	p.Score = c.lossCut
	if p.Score <= 0 {
		p.Score = c.riskCut
	}
	p.NeverSkipVeto = true
	p.Mandate = &rpc.TradeProposalMandate{
		Rank: c.rank, BatchRows: len(batch.cuts), Phase: c.phase, ContributionPct: c.contribution, Units: c.units,
		GapLossBase: cloneFloat64Ptr(c.gapLoss), GapCapBase: cloneFloat64Ptr(c.gapCap),
		LossBase: batch.lossBefore, LossRoomBase: batch.budget, LossTargetBase: batch.target,
		LegLossBase: c.loss, LossCutBase: c.lossCut, LossAfterBase: batch.lossAfter,
		RiskAnnualBase: batch.riskBefore, BudgetAnnualSD: v.Capital.BudgetAnnualSD,
		RiskCutAnnualBase: c.riskCut, RiskAfterAnnualBase: batch.riskAfter,
		VerdictStatus: v.Status, VerdictAt: v.AsOf, VerdictFingerprint: st.VerdictFingerprint, Episode: st.Episode, BaseCurrency: ccy,
		Lot: c.step, Session: riskcapital.MandateSessionDate(v.AsOf), Sleeve: c.sleeve,
	}
	if c.sessions != nil {
		s := *c.sessions
		p.Mandate.SessionsToExpiry = &s
	}
	return p
}

// mandateHeldBlockers is the preview and submit refusal of a held row: the
// verdict it was sized on cannot be confirmed right now, so nobody sends it,
// the daemon or a hand. The row itself stays unblocked, so its automatic
// record and veto window stand; the scheduler holds it (submitDueAutomatic).
func mandateHeldBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	if p.Mandate == nil || !p.Mandate.Held {
		return nil
	}
	return []rpc.TradingBlocker{{Code: mandateSizingHeldCode,
		Message: "the mandate verdict this row was sized on cannot be confirmed right now: " + p.Mandate.HoldReason,
		Action:  "Wait for a fresh verdict (`canary mandate --refresh`); the row is sent, or withdrawn, once one reads."}}
}

// mandateHeldRefusal reports a submission refused only because its mandate
// row is held: the record keeps waiting instead of failing.
func mandateHeldRefusal(blockers []rpc.TradingBlocker) bool {
	return len(blockers) > 0 && !slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code != mandateSizingHeldCode })
}

// prioritizeMandateRecords orders the mandate batch's records among their
// slots by the rows' rank, so one cycle dispatches them in batch order.
func prioritizeMandateRecords(records []automaticSubmissionRecord, proposals []rpc.TradeProposal) {
	ranks := map[string]int{}
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Mandate.Rank > 0 {
			ranks[automaticRecordKey(p.Key, p.Revision)] = p.Mandate.Rank
		}
	}
	var slots []int
	var batch []automaticSubmissionRecord
	for i, rec := range records {
		if rec.Bucket == rpc.PreAuthorisedBucketMandateReduction && ranks[automaticRecordKey(rec.Key, rec.Revision)] > 0 {
			slots, batch = append(slots, i), append(batch, rec)
		}
	}
	slices.SortStableFunc(batch, func(a, b automaticSubmissionRecord) int {
		return cmp.Compare(ranks[automaticRecordKey(a.Key, a.Revision)], ranks[automaticRecordKey(b.Key, b.Revision)])
	})
	for i, slot := range slots {
		records[slot] = batch[i]
	}
}

// mandateWaitsForBetterRank holds a due mandate record behind a better-ranked
// row of its batch still inside its veto window, so the decided send order
// binds across clocks and not only within one
// dispatch pass. It delays a row by at most one window past its own clock. A
// better row that was refused, is held behind a hand order or stands more than
// a window away does not hold it: nothing proves that row goes first, and the
// batch must not jam. Nor does a better line that has sold since this row fell
// due: its next tranche is a new clock, and holding behind it would sell one
// line at a time.
func mandateWaitsForBetterRank(rec automaticSubmissionRecord, records []automaticSubmissionRecord, proposals []rpc.TradeProposal, now time.Time, window time.Duration) bool {
	if rec.Bucket != rpc.PreAuthorisedBucketMandateReduction || !now.Before(rec.SubmitAt.Add(window)) {
		return false
	}
	ranks := map[string]int{}
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Mandate.Rank > 0 {
			ranks[automaticRecordKey(p.Key, p.Revision)] = p.Mandate.Rank
		}
	}
	rank := ranks[automaticRecordKey(rec.Key, rec.Revision)]
	if rank == 0 {
		return false
	}
	return slices.ContainsFunc(records, func(better automaticSubmissionRecord) bool {
		betterRank := ranks[automaticRecordKey(better.Key, better.Revision)]
		return better.Bucket == rpc.PreAuthorisedBucketMandateReduction && betterRank > 0 && betterRank < rank &&
			better.AccountID == rec.AccountID && better.AccountMode == rec.AccountMode &&
			better.pending() && better.HeldAt.IsZero() && !better.ResubmitAt.After(now) &&
			better.SubmitAt.After(now) && !better.SubmitAt.After(now.Add(window)) &&
			!slices.ContainsFunc(records, func(sold automaticSubmissionRecord) bool {
				return sold.Key == better.Key && sold.AccountID == rec.AccountID && sold.AccountMode == rec.AccountMode &&
					sold.State == rpc.TradeProposalAutomaticSubmitted && !sold.SubmittedAt.Before(rec.SubmitAt)
			})
	})
}

// mandateReductionView is the forced reduction in brief for the mandate
// surface: the served batch, how many rows the daemon will place and until
// when the veto runs.
func (s *Server) mandateReductionView() *rpc.MandateReductionView {
	if s == nil || s.engines.tradeProposals == nil {
		return nil
	}
	snap := s.engines.tradeProposals.snapshotForRead(false, false)
	st := snap.MandateReduction
	if st == nil {
		return nil
	}
	view := &rpc.MandateReductionView{State: st.State, Reason: st.Reason, Rows: st.Rows, Withdrawn: st.Withdrawn, Held: st.Held, HoldReason: st.HoldReason}
	if policy, ok := s.engines.tradeProposals.automaticPolicy(); ok {
		view.PreAuthorised = policy.preAuthorised(rpc.PreAuthorisedBucketMandateReduction)
	}
	for _, p := range snap.Proposals {
		if p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
			continue
		}
		order := rpc.MandateReductionOrder{Rank: p.Mandate.Rank, Key: p.Key, Contract: budgetDisplayContract(rpc.PositionView{ConID: p.Contract.ConID, Symbol: p.Contract.Symbol,
			SecType: p.Contract.SecType, Expiry: p.Contract.Expiry, Strike: p.Contract.Strike, Right: p.Contract.Right}),
			Action: p.Action, Quantity: p.Quantity, Phase: p.Mandate.Phase, ContributionPct: p.Mandate.ContributionPct, Held: p.Mandate.Held}
		if len(p.Blockers) > 0 {
			order.Blocked = p.Blockers[0].Code
		}
		if a := p.Automatic; a != nil {
			order.Automatic = a.State
			order.NoticeID = a.NoticeID
			switch a.State {
			case rpc.TradeProposalAutomaticPending, rpc.TradeProposalAutomaticDeferred:
				order.SubmitAt = a.SubmitAt
				view.Pending++
				if !a.SubmitAt.IsZero() && (view.VetoUntil.IsZero() || a.SubmitAt.Before(view.VetoUntil)) {
					view.VetoUntil = a.SubmitAt
				}
			case rpc.TradeProposalAutomaticSubmitting:
				// The elapsed window remains visible on this row, but an
				// in-flight order can no longer be vetoed or announced as pending.
				order.SubmitAt = a.SubmitAt
			}
		}
		view.Orders = append(view.Orders, order)
	}
	slices.SortStableFunc(view.Orders, func(a, b rpc.MandateReductionOrder) int { return cmp.Compare(a.Rank, b.Rank) })
	return view
}

// mandateReductionGive is the price a pre-authorised mandate cut gives after
// the open: the queued executor's bounded terms, halfway from
// the mid toward the touch, never beyond 25% from the row's mark, and only
// while the spread is within the line's cap (25% of mid for an option, 2% for
// shares, from the protection policy). Nil for any other row, or a row
// without a mark; the cut then goes at the mid.
func (e *proposalEngine) mandateReductionGive(prop rpc.TradeProposal) *rpc.OrderBoundedLimit {
	if prop.Bucket != rpc.TradeProposalBucketMandateReduction || prop.LimitPrice == nil || !positiveFinite(*prop.LimitPrice) || isIndexFutureContract(prop.Contract) {
		return nil
	}
	policy, ok := e.automaticPolicy()
	if !ok {
		return nil
	}
	action := strings.ToUpper(strings.TrimSpace(prop.Action))
	return &rpc.OrderBoundedLimit{Concession: queuedConcession, WorstPrice: queuedDefaultWorstPrice(action, *prop.LimitPrice, prop.Contract),
		MaxSpreadPctOfMid: queuedSpreadLimit(policy, prop)}
}

// mandateCheapLegSpreadPct is the spread bound a cheap-leg preview carries:
// any two-sided quote's spread is under 200% of its mid, so the give bound,
// not the spread, decides.
const mandateCheapLegSpreadPct = 200

// mandateCheapLeg prices an option cut the spread cap refused at the bid:
// the preview at
// the touch stands when its give, mid minus the limit for every unit in the
// base currency, is at most cheap_leg_give_pct_of_loss of the loss measure
// the row removes. Nil, with why, sends the cut to the mid: not an option,
// the bound unwritten, a refusal by the worst price, no FX rate, or a give
// above the bound.
func (e *proposalEngine) mandateCheapLeg(ctx context.Context, prop rpc.TradeProposal, given rpc.OrderPreviewParams, refused error) (*rpc.OrderPreviewResult, string) {
	if !previewRefusedWith(refused, previewBoundedSpreadCode) || !strings.EqualFold(prop.Contract.SecType, "OPT") || given.Bounded == nil ||
		prop.Mandate == nil || !(prop.Mandate.LossCutBase > 0) || prop.Mandate.Units <= 0 {
		return nil, ""
	}
	var m *risk.ConstitutionMandate
	if e.server.policies.riskPolicies != nil {
		if c := e.server.policies.riskPolicies.snapshot().policy; c != nil {
			m = c.Mandate
		}
	}
	pct, ok := m.CheapLegGivePct()
	if !ok || !(pct > 0) {
		return nil, ""
	}
	// At the touch the give bound replaces both the spread cap and the
	// worst price: a spread wider than half the mid puts the bid past a
	// worst price 25% from the mark, which would refuse every cheap leg the
	// rule exists for. What still bounds the price is the give itself, at
	// most cheap_leg_give_pct_of_loss of the loss the row removes.
	at, bound := given, *given.Bounded
	bound.Concession, bound.MaxSpreadPctOfMid, bound.WorstPrice = 1, mandateCheapLegSpreadPct, mandateCheapLegWorst(given.Action)
	at.Bounded = &bound
	preview, err := e.server.previewOrder(ctx, at)
	if err != nil {
		return nil, err.Error()
	}
	q, d := preview.Quote, preview.Draft
	if q.Bid == nil || q.Ask == nil || d.Contract.Multiplier <= 0 || d.Quantity <= 0 {
		return nil, "the preview at the bid carries no two-sided quote or multiplier"
	}
	_, rate, _, reason := e.server.fillQuoteFX(ctx, nonEmptyString(d.Contract.Currency, prop.Contract.Currency))
	if rate == nil || !(*rate > 0) {
		return nil, "no exchange rate to measure the give: " + reason
	}
	give := math.Abs((*q.Bid+*q.Ask)/2-d.LimitPrice) * float64(d.Quantity) * float64(d.Contract.Multiplier) * *rate
	removes := prop.Mandate.LossCutBase * min(1, float64(d.Quantity)/float64(prop.Mandate.Units))
	words := fmt.Sprintf("the give %.2f is %.1f%% of the %.2f of the loss measure the cut removes, against %g%%", give, give/removes*100, removes, pct)
	if give > pct/100*removes {
		return nil, words
	}
	return preview, words
}

// mandateCheapLegWorst is the worst price a cheap-leg preview carries: no
// bound of its own, below any bid for a sale and above any ask for a
// purchase.
func mandateCheapLegWorst(action string) float64 {
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return 1e12
	}
	return 1e-6
}

// previewRefusedWith reports a preview refusal carrying the code.
func previewRefusedWith(err error, code string) bool {
	for _, b := range previewFailureBlockers(err) {
		if b.Code == code {
			return true
		}
	}
	return false
}

// mandateGiveRefused reports a preview refused only by the give's own
// bounds: a spread beyond the cap or a limit past the worst price.
func mandateGiveRefused(err error) bool {
	for _, b := range previewFailureBlockers(err) {
		if b.Code == previewBoundedSpreadCode || b.Code == previewBoundedWorstCode {
			return true
		}
	}
	return false
}
