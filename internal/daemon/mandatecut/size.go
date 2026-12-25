// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatecut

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

// cutSizer sizes one batch on the verdict's book.
type cutSizer struct {
	in         mandate.Input
	candidates map[string]*Cut
	ids        []string
	cuts       []*Cut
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
func (z *cutSizer) book(over map[string]int) mandate.Input {
	out := z.in
	out.Legs = slices.Clone(z.in.Legs)
	for i := range out.Legs {
		l := &out.Legs[i]
		units := 0
		if c, ok := z.candidates[l.ID]; ok {
			units = c.Units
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
func (z *cutSizer) eval(over map[string]int) mandate.Verdict {
	return mandate.Evaluate(z.book(over))
}

// commit applies one leg's cut, the leg joining the batch in the given
// phase the first time.
func (z *cutSizer) commit(c *Cut, units int, phase string) {
	if units <= c.Units {
		return
	}
	c.Units = units
	if !slices.Contains(z.cuts, c) {
		c.Phase = phase
		z.cuts = append(z.cuts, c)
	}
}

// move sizes one leg's next cut against f to limit, on the leg's own grid.
// It returns the cut, and false when no step lowers f.
func (z *cutSizer) move(c *Cut, f func(over map[string]int) float64, limit float64) (int, bool) {
	return cutTo(c, c.Units, func(u int) float64 { return f(map[string]int{c.ID: u}) }, limit)
}

// Size sizes the batch afresh on the verdict's book, the sleeve
// furthest over its allocation first. The allocations' order never stops short where
// the whole book's order (largest contributor first) reaches the target:
// the reduction protects the whole book first, so it then takes that one.
func Size(verdictBook mandate.Input, candidates map[string]*Cut, standing []rpc.TradeProposal, now time.Time) Batch {
	for id, c := range candidates {
		c.Sleeve = verdictBook.Allocations.SleeveOf(id)
	}
	return sizeBatchBy(verdictBook, candidates, standing, now)
}

// sizeBatchBy sizes one batch on the verdict's book: cut by cut,
// re-evaluating the book after each, the gap breaches and then the largest
// premium at risk left, name by name, to 0.95 × the loss room; then the
// expiry gate, sizing again around any option it cuts; then the damping
// against the standing batch.
func sizeBatchBy(verdictBook mandate.Input, candidates map[string]*Cut, standing []rpc.TradeProposal, now time.Time) Batch {
	in := verdictBook
	in.Legs = mandatebook.MergedLegs(verdictBook.Legs)
	z := &cutSizer{in: in, candidates: candidates, expiry: map[string]int{}, sessions: map[string]int{}}
	base := mandate.Evaluate(in)
	z.budget = mandate.LossRoomBase(in.Policy, in.Capital)
	z.target = TargetFactor * z.budget
	z.volBudget = base.Capital.BudgetAnnualSD
	for _, rep := range base.Legs {
		if c, ok := candidates[rep.ID]; ok {
			c.Contribution, c.Loss, c.Value = rep.ContributionPct, rep.LossBase, math.Abs(rep.ValueBase)
			// The batch's order is the relief on the verdict itself; a later
			// pass re-reads c.Loss as what is left of the leg, which must not
			// move its place (a leg cut in the gap phase and re-read as its
			// remainder once ranked last).
			c.relief = Relief(max(c.Loss, c.Paid), c.Value)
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
	keepStanding(z, standing)
	batch := Batch{Budget: z.budget, Target: z.target, LeftOut: z.leftOut}
	if base.Risk != nil {
		batch.RiskBefore = base.Risk.SDAnnualBase
	}
	if base.Loss != nil {
		batch.LossBefore = base.Loss.TotalBase
	}
	// Expiry cuts lead the batch; the rest go nearest expiry first, options
	// before shares, and within an expiry cheapest relief first: the most of
	// the loss measure removed per unit of market value given up, whatever
	// name or phase cut them.
	batch.Cuts = slices.DeleteFunc(slices.Clone(z.cuts), func(c *Cut) bool { return c.Units <= 0 })
	slices.SortStableFunc(batch.Cuts, func(a, b *Cut) int {
		if c := cmp.Compare(boolRank(a.Phase != rpc.MandatePhaseExpiry), boolRank(b.Phase != rpc.MandatePhaseExpiry)); c != 0 {
			return c
		}
		return cheaperFirst(a, b)
	})
	riskBefore, lossBefore := batch.RiskBefore, batch.LossBefore
	applied := map[string]int{}
	for id := range candidates {
		applied[id] = 0
	}
	for i, c := range batch.Cuts {
		c.Rank = i + 1
		applied[c.ID] = c.Units
		after := z.eval(applied)
		risk, loss := riskOf(after), LossOf(after)
		if math.IsInf(risk, 0) {
			risk = riskBefore
		}
		if math.IsInf(loss, 0) {
			loss = lossBefore
		}
		c.RiskCut, c.LossCut = riskBefore-risk, lossBefore-loss
		riskBefore, lossBefore = risk, loss
	}
	batch.RiskAfter, batch.LossAfter = riskBefore, lossBefore
	batch.Reached = targetReached(z.eval(nil), batch.Target)
	return batch
}

// keepStanding damps the batch against small moves of the risk: a
// line whose position has not moved keeps the last generation's cut when the
// fresh one is smaller by no more than one step (never kept larger than
// that, and never kept where the fresh batch drops the line), so a steady
// risk does not re-size, and re-revise, a row every verdict.
func keepStanding(z *cutSizer, standing []rpc.TradeProposal) {
	for _, p := range standing {
		c, ok := z.candidates[mandatebook.LegID(rpc.PositionView{ConID: p.Contract.ConID})]
		if !ok || p.PositionQuantity != c.Row.Quantity {
			continue
		}
		c.PrevUnits, c.PrevQty = p.Mandate.Units, p.Quantity
		if c.Units > 0 && c.Units < p.Mandate.Units && p.Mandate.Units <= min(c.Units+c.Step, c.Full) {
			c.Units = p.Mandate.Units
		}
	}
}

// reset starts a sizing pass from the expiry gate's cuts alone.
func (z *cutSizer) reset() {
	z.cuts, z.leftOut = nil, nil
	for _, c := range z.candidates {
		c.Units, c.Phase, c.GapLoss, c.GapCap, c.Sessions = 0, "", nil, nil, nil
	}
	ids := make([]string, 0, len(z.expiry))
	for id := range z.expiry {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c := z.candidates[id]
		s := z.sessions[id]
		c.Units, c.Phase, c.Sessions = z.expiry[id], rpc.MandatePhaseExpiry, &s
		z.cuts = append(z.cuts, c)
	}
}

// sizeMain cuts gap breaches first, then the premium at risk left, the
// cheapest relief first, until
// the loss measure reaches the target or nothing reduces further. Inside the target only
// the owner sleeve's stop can be left, cut in its own sleeve alone by the
// sleeve's volatility, as before.
func (z *cutSizer) sizeMain() {
	skipped := map[string]bool{}
	exhausted := map[string]bool{}
	for range reductionMaxCuts {
		v := z.eval(nil)
		if math.IsInf(riskOf(v), 0) || math.IsInf(LossOf(v), 0) {
			return
		}
		if name := firstBreach(v, skipped); name != "" {
			if !z.gapStep(v, name) {
				skipped[name] = true
				z.leftOut = append(z.leftOut, name+" (its gap loss is over the cap, but no held leg of it can be reduced to bring it under)")
			}
			continue
		}
		// The book at its target: only the owner sleeve's stop can be left,
		// and it is cut in its own sleeve alone, nothing of the machine's.
		stopPhase := LossOf(v) <= z.target+mandatebook.Epsilon
		if stopPhase && !riskcapital.MandateStopOver(v) {
			return
		}
		var top *Cut
		if stopPhase {
			contribution := map[string]float64{}
			for _, rep := range v.Legs {
				contribution[rep.ID] = rep.ContributionPct
			}
			for _, id := range z.ids {
				c := z.candidates[id]
				if z.in.Allocations.SleeveOf(c.ID) != v.OwnerStop.Sleeve || c.Units >= c.Full || exhausted[c.ID] || contribution[c.ID] <= mandatebook.Epsilon {
					continue
				}
				if top == nil || contribution[c.ID] > contribution[top.ID] {
					top = c
				}
			}
			if top == nil {
				return
			}
			// The stop's cut: the smallest step that takes the sleeve's use to
			// its stop target, half its risk at the stop.
			units, ok := z.move(top, func(over map[string]int) float64 { return sleeveUseOf(z.eval(over), v.OwnerStop.Sleeve) }, v.OwnerStop.TargetUseBase)
			if !ok {
				exhausted[top.ID] = true
				continue
			}
			z.commit(top, units, rpc.MandatePhaseStop)
			continue
		}
		top = z.cheapestPremium(v, exhausted)
		if top == nil {
			return
		}
		units, ok := z.move(top, func(over map[string]int) float64 { return LossOf(z.eval(over)) }, z.target)
		if !ok {
			exhausted[top.ID] = true
			continue
		}
		z.commit(top, units, rpc.MandatePhasePremium)
	}
}

// cheapestPremium picks the next premium cut: the leg still reducible that
// gives the cheapest relief per unit of market value given up. The batch then
// sells its cuts nearest expiry first (cheaperFirst). A deep
// out-of-the-money option, whose premium at risk is its price paid while it
// is worth little, goes first; a dated option worth about what it cost next;
// shares, whose loss to the stop is a fraction of their value, last. Ties go
// to the larger loss.
//
// The loss measure counts an option at its value, so every
// option removes its own value from the measure and that ratio no longer
// tells one from another. The order therefore keeps the figure it was decided
// on, the option's premium at risk over its value (Cut.paid), read
// once on the verdict; a share line keeps its loss to the stop over its
// value as it stands after each cut.
func (z *cutSizer) cheapestPremium(v mandate.Verdict, exhausted map[string]bool) *Cut {
	legLoss, legValue := map[string]float64{}, map[string]float64{}
	for _, rep := range v.Legs {
		legLoss[rep.ID], legValue[rep.ID] = rep.LossBase, math.Abs(rep.ValueBase)
	}
	relief := func(c *Cut) float64 {
		if c.Paid > 0 {
			return c.relief
		}
		return Relief(legLoss[c.ID], legValue[c.ID])
	}
	var top *Cut
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.Units >= c.Full || exhausted[c.ID] || legLoss[c.ID] <= mandatebook.Epsilon {
			continue
		}
		if top == nil {
			top = c
			continue
		}
		if rc, rt := relief(c), relief(top); rc > rt || rc == rt && legLoss[c.ID] > legLoss[top.ID] {
			top = c
		}
	}
	if top != nil {
		top.Loss = legLoss[top.ID]
	}
	return top
}

// Relief is a cut's loss removed per unit of value given up; a leg
// worth nothing removes its loss for free.
func Relief(loss, value float64) float64 {
	if value <= mandatebook.Epsilon {
		return math.Inf(1)
	}
	return loss / value
}

// cheaper reports whether a cut removing loss a for value av is
// cheaper relief than one removing b for bv: the higher relief, then the
// larger loss.
func cheaper(a, av, b, bv float64) bool {
	ra, rb := Relief(a, av), Relief(b, bv)
	if ra != rb {
		return ra > rb
	}
	return a > b
}

// cheaperFirst orders two sized cuts: the nearer expiry first,
// options before shares, then the higher relief on the verdict, the
// contract id breaking a tie so the order is stable across verdicts.
func cheaperFirst(a, b *Cut) int {
	if c := cmp.Compare(expiryKey(a), expiryKey(b)); c != 0 {
		return c
	}
	if c := cmp.Compare(b.relief, a.relief); c != 0 {
		return c
	}
	return cmp.Compare(a.ID, b.ID)
}

// expiryKey sorts a cut by its option's expiry, nearest first; a
// share line, which never expires, sorts after every option: the earlier
// expiries sell first.
func expiryKey(c *Cut) string {
	if c.Leg.Kind != mandate.KindOption {
		return "99999999"
	}
	if e := strings.ReplaceAll(strings.TrimSpace(c.Row.Expiry), "-", ""); e != "" {
		return e
	}
	return "99999998"
}

// sleeveUseOf is one sleeve's use on a verdict: its allocation's use,
// or, with every leg in one sleeve, the book's risk; +Inf unmeasured.
func sleeveUseOf(v mandate.Verdict, sleeve string) float64 {
	if risk := riskOf(v); math.IsInf(risk, 0) {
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
func (z *cutSizer) gapStep(v mandate.Verdict, name string) bool {
	loss, capBase := gapLossOf(v, name)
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
	riskNow := riskOf(v)
	var losers []*Cut
	losses := map[string]float64{}
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.Units >= c.Full || c.Leg.Underlying != name {
			continue
		}
		if l := legGapLoss(z.in, c.Leg, math.Abs(c.Leg.Quantity)-float64(c.Units), shock, up); l > mandatebook.Epsilon {
			losers = append(losers, c)
			losses[c.ID] = l
		}
	}
	// The gap loss removed per unit of value given up decides which loser
	// goes first, as in the premium phase.
	slices.SortStableFunc(losers, func(a, b *Cut) int {
		if cheaper(losses[a.ID], a.Value, losses[b.ID], b.Value) {
			return -1
		}
		if cheaper(losses[b.ID], b.Value, losses[a.ID], a.Value) {
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for _, c := range losers {
		units, ok := z.move(c, func(over map[string]int) float64 {
			after := z.eval(over)
			if riskOf(after) > riskNow+mandatebook.Epsilon {
				return math.Inf(1)
			}
			l, _ := gapLossOf(after, name)
			return l
		}, capBase)
		if !ok {
			continue
		}
		z.commit(c, units, rpc.MandatePhaseGap)
		c.GapLoss, c.GapCap = new(loss), new(capBase)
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
func (z *cutSizer) expiryGate(now time.Time) bool {
	held := z.eval(nil)
	if !targetReached(held, z.target) {
		return false // over anyway: the exercise is not what pushes it
	}
	grew := false
	for _, id := range z.ids {
		c := z.candidates[id]
		if c.Units >= c.Full || c.Leg.Kind != mandate.KindOption || c.Leg.Quantity <= 0 || !inTheMoney(c.Leg) {
			continue
		}
		sessions, ok := sessionsToExpiry(c.Row.Expiry, now)
		if !ok || sessions > reductionExpirySessions {
			continue
		}
		exercised := func(units int) mandate.Verdict {
			return mandate.Evaluate(Exercise(z.book(map[string]int{c.ID: units}), c.Leg, c.Full-units))
		}
		ex := exercised(c.Units)
		if math.IsInf(riskOf(ex), 0) || !exerciseOverBudget(ex, z.volBudget) || !exerciseAddsRisk(ex, held) {
			continue
		}
		units := c.Full
		steps := cutSteps(c, c.Units)
		if first := firstCut(steps, func(u int) bool { return exerciseFits(exercised(u), z.volBudget) }); first >= 0 {
			units = steps[first]
		}
		if units > z.expiry[id] {
			z.expiry[id], z.sessions[id], grew = units, sessions, true
		}
	}
	return grew
}

// exerciseOverBudget reports an exercised book whose volatility is
// over the volatility budget or that breaches a gap cap: the delivered
// shares carry no premium, so the exercise is judged by the sizing input
// the loss measure does not see.
func exerciseOverBudget(v mandate.Verdict, volBudget float64) bool {
	return riskOf(v) > volBudget+mandatebook.Epsilon || v.Stresses != nil && len(v.Stresses.GapBreaches) > 0
}

// exerciseFits reports an exercised book with its volatility at or
// under the sizing target and no gap breach.
func exerciseFits(v mandate.Verdict, volBudget float64) bool {
	return riskOf(v) <= TargetFactor*volBudget+mandatebook.Epsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0)
}

// riskOf is a verdict's annual risk; +Inf when it was not measured.
func riskOf(v mandate.Verdict) float64 {
	if v.Status == mandate.StatusUnknown || v.Risk == nil {
		return math.Inf(1)
	}
	return v.Risk.SDAnnualBase
}

// LossOf is a verdict's loss measure; +Inf when it was not measured.
func LossOf(v mandate.Verdict) float64 {
	if v.Status == mandate.StatusUnknown || v.Loss == nil {
		return math.Inf(1)
	}
	return v.Loss.TotalBase
}

// targetReached reports a verdict with the loss measure at or under
// the target, no gap breach and the owner sleeve's stop, when engaged, with
// nothing left to cut: the book the next verdict reads within and sizes
// nothing on.
func targetReached(v mandate.Verdict, target float64) bool {
	return LossOf(v) <= target+mandatebook.Epsilon && (v.Stresses == nil || len(v.Stresses.GapBreaches) == 0) && !riskcapital.MandateStopOver(v)
}

// gapLossOf is one name's gap loss on a verdict; zero when it holds
// nothing of the name any more.
func gapLossOf(v mandate.Verdict, name string) (loss, capBase float64) {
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

// firstBreach names the first gap breach not given up on.
func firstBreach(v mandate.Verdict, skipped map[string]bool) string {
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

// cutSteps lists the cuts a leg may take above from: each lot on its
// grid, up to the whole line.
func cutSteps(c *Cut, from int) []int {
	var out []int
	for k := from/c.Step + 1; ; k++ {
		u := min(k*c.Step, c.Full)
		if u > from {
			out = append(out, u)
		}
		if u >= c.Full {
			return out
		}
	}
}

// firstCut is the index of the first cut for which ok holds, ok being
// false then true along cuts; -1 when it holds for none.
func firstCut(cuts []int, ok func(int) bool) int {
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

// argMin is the index of the smallest value of f along cuts, the
// first on a tie. f is convex along one leg's cuts (risk is a norm of P&L
// linear in the cut, a gap loss the larger of two linear losses), so the
// first cut after which f stops falling is the minimum.
func argMin(cuts []int, f func(int) float64) int {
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

// cutTo sizes one leg's cut above from against a convex f: the
// smallest step that brings f to limit or under, or, when no step does, the
// step at which f is least. improved is false when no step lowers f at all.
func cutTo(c *Cut, from int, f func(int) float64, limit float64) (units int, improved bool) {
	cuts := append([]int{from}, cutSteps(c, from)...)
	memo := map[int]float64{}
	g := func(u int) float64 {
		if v, ok := memo[u]; ok {
			return v
		}
		v := f(u)
		memo[u] = v
		return v
	}
	best := argMin(cuts, g)
	if best == 0 || g(cuts[best]) >= g(from)-mandatebook.Epsilon {
		return from, false
	}
	if g(cuts[best]) <= limit+mandatebook.Epsilon {
		first := firstCut(cuts[1:best+1], func(u int) bool { return g(u) <= limit+mandatebook.Epsilon })
		return cuts[1+first], true
	}
	return cuts[best], true
}

// exerciseAddsRisk reports an exercise that leaves the book riskier
// than holding the option: more annual risk, or a gap breach the held book
// does not have.
func exerciseAddsRisk(exercised, held mandate.Verdict) bool {
	if riskOf(exercised) > riskOf(held)+mandatebook.Epsilon {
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

// inTheMoney reports a long option that would be exercised: a call
// with the spot above the strike, a put below it.
func inTheMoney(l mandate.Leg) bool {
	switch l.Right {
	case "C":
		return l.Spot > l.Strike
	case "P":
		return l.Spot < l.Strike
	}
	return false
}

// Exercise returns the book with keep contracts of the option leg
// exercised: the leg itself gone and the delivered shares in its place, long
// for a call and short for a put, at the spot.
func Exercise(book mandate.Input, leg mandate.Leg, keep int) mandate.Input {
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

// legGapLoss is the loss, in base currency, of qty units of one leg
// in the one-name gap (down, or up for the breach that loses on the upside):
// positive when the leg loses, so a hedge never counts as a loser.
func legGapLoss(in mandate.Input, leg mandate.Leg, qty, gapShockPct float64, up bool) float64 {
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

// sessionsToExpiry counts the US option sessions after today up to
// and including the expiry day; zero on the expiry day itself. False when
// the expiry cannot be read.
func sessionsToExpiry(expiryYMD string, now time.Time) (int, bool) {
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

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
