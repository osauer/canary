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

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/quoterow"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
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
func (e *proposalEngine) resolveMandateInput(ctx context.Context, policy policyfiles.Protection, pos *rpc.PositionsResult, scope stateio.BrokerScope, now time.Time) mandateReductionInput {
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
func (e *proposalEngine) mandateReductionInput(ctx context.Context, policy policyfiles.Protection, pos *rpc.PositionsResult, scope stateio.BrokerScope) mandateReductionInput {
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
func (e *proposalEngine) mandateReductionProposals(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, in mandateReductionInput, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalMandateStatus) {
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
	policy       policyfiles.Protection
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
		return fmt.Sprintf("the verdict is %s old; the batch trusts one up to %s", quoterow.FormatAge(age), mandateVerdictMaxAge)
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
		optionClosed := optionOnUSOptionsCalendar(c.row) && !marketcal.USOptionsOpen(r.now)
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
		leg, name := book.Legs[i], bookdelta.OptionDesc(row)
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
func (e *proposalEngine) mandateHedgeCloseRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, in mandateReductionInput, st *rpc.TradeProposalMandateStatus, batch mandateBatch, c mandateHedgeClose, ccy string) rpc.TradeProposal {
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
func (e *proposalEngine) mandateHeldRows(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, standing []rpc.TradeProposal, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, now time.Time, st *rpc.TradeProposalMandateStatus, why string) ([]rpc.TradeProposal, *rpc.TradeProposalMandateStatus) {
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
			st.LeftOut = append(st.LeftOut, bookdelta.OptionDesc(row)+mandateProtectionLeftOut)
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
func (e *proposalEngine) mandateCandidates(policy policyfiles.Protection, in mandateReductionInput, pos *rpc.PositionsResult, now time.Time) (map[string]*mandateCut, []string, []string) {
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
		name := bookdelta.OptionDesc(row)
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
