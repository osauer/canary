// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// PlanHedgeTrim sizes the trim on rule 12's own measurement. It reports
// false while protection is inside the over-hedge line, and whenever the book
// is not whole: an unhealthy positions read, a name whose exposure or deltas
// are incomplete, or a hedge-listed long put without its delta, price or
// exchange rate. A long line missing from the sum makes the puts read
// over-hedged, so an unmeasured book sells no protection. For
// the same reason a book with no long exposure at all gets no plan, as rule
// 12 is not evaluated on one: a read that lost its long lines must not offer
// every put.
//
// A carried regime stage reads the higher line and the higher top of its set
// and the calm one, and a stage never observed the highest of all three:
// stale or missing regime data may keep more protection, never sell more.
// Whole contracts only, rounded down, so the hedge never ends under the band
// top.
func PlanHedgeTrim(in RuleInputs, pol RulebookPolicy) (HedgeTrimPlan, bool) {
	a := AssessHedgeTrim(in, pol)
	return a.Plan, a.State == HedgeTrimPlanned
}
