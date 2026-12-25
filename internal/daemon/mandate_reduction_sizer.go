// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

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
	in.Legs = mandatebook.MergedLegs(verdictBook.Legs)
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
		c, ok := z.candidates[mandatebook.LegID(rpc.PositionView{ConID: p.Contract.ConID})]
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
		stopPhase := mandateLoss(v) <= z.target+mandatebook.Epsilon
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
				if z.in.Allocations.SleeveOf(c.id) != v.OwnerStop.Sleeve || c.units >= c.full || exhausted[c.id] || contribution[c.id] <= mandatebook.Epsilon {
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
		if c.units >= c.full || exhausted[c.id] || legLoss[c.id] <= mandatebook.Epsilon {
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
	if value <= mandatebook.Epsilon {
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
		if l := mandateLegGapLoss(z.in, c.leg, math.Abs(c.leg.Quantity)-float64(c.units), shock, up); l > mandatebook.Epsilon {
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
			if mandateRisk(after) > riskNow+mandatebook.Epsilon {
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
	return mandateRisk(v) > volBudget+mandatebook.Epsilon || v.Stresses != nil && len(v.Stresses.GapBreaches) > 0
}

// mandateExerciseFits reports an exercised book with its volatility at or
// under the sizing target and no gap breach.
func mandateExerciseFits(v mandate.Verdict, volBudget float64) bool {
	return mandateRisk(v) <= mandateReductionTargetFactor*volBudget+mandatebook.Epsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0)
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
	return mandateLoss(v) <= target+mandatebook.Epsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0) && !riskcapital.MandateStopOver(v)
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
		if f(cuts[mid+1]) >= f(cuts[mid])-mandatebook.Epsilon {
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
	if best == 0 || g(cuts[best]) >= g(from)-mandatebook.Epsilon {
		return from, false
	}
	if g(cuts[best]) <= limit+mandatebook.Epsilon {
		first := mandateFirst(cuts[1:best+1], func(u int) bool { return g(u) <= limit+mandatebook.Epsilon })
		return cuts[1+first], true
	}
	return cuts[best], true
}

// mandateExerciseAddsRisk reports an exercise that leaves the book riskier
// than holding the option: more annual risk, or a gap breach the held book
// does not have.
func mandateExerciseAddsRisk(exercised, held mandate.Verdict) bool {
	if mandateRisk(exercised) > mandateRisk(held)+mandatebook.Epsilon {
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
	ny := marketcal.NewYork()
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
