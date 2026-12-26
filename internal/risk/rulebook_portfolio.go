// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// redOnGreen is rule 9: stock-holding names down past red_on_green_name_drop_pct
// while SPY is up at least red_on_green_spy_up_pct during the US regular
// session. Off-session evaluates as not_evaluated. Fail-closed on portfolio
// gates and market tape: missing or non-finite SPY day change reads unknown;
// per-name missing or non-finite stock day change is not screened (fail-open
// per name, with option-only names disclosed in Notes).
func (c *ruleContext) redOnGreen() RuleRow {
	row := RuleRow{ID: RuleRedOnGreen, Number: 9, Title: "Holding falls while the market rises", Unit: "% day"}
	if !c.in.SessionOpen {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonOffSession
		row.Evidence = "Tape rules evaluate during the US regular session only."
		return row
	}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	if c.in.SPYDayChangePct == nil || math.IsNaN(*c.in.SPYDayChangePct) || math.IsInf(*c.in.SPYDayChangePct, 0) {
		row.Status = RuleStatusUnknown
		row.Reason = "no_spy_tape"
		row.Evidence = "SPY day change unavailable — market tape not assessable."
		return row
	}
	spy := *c.in.SPYDayChangePct
	row.Threshold = new(c.pol.RedOnGreenNameDropPct)
	if spy < c.pol.RedOnGreenSPYUpPct {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("Tape not green (SPY %+.1f%%) — the %s%% relative-weakness screen is idle.", spy, limitText(c.pol.RedOnGreenNameDropPct))
		return row
	}
	var offenders []RuleOffender
	skipped := 0
	for _, n := range c.in.Names {
		if n.StockDayChangePct == nil || math.IsNaN(*n.StockDayChangePct) || math.IsInf(*n.StockDayChangePct, 0) {
			if !n.HasStockLeg {
				skipped++
			}
			continue
		}
		if *n.StockDayChangePct <= c.pol.RedOnGreenNameDropPct {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				ImpactBase: math.Abs(n.ExposureBase),
				Note:       fmt.Sprintf("%+.1f%% against SPY %+.1f%%", round1(*n.StockDayChangePct), round1(spy))})
		}
	}
	sortOffenders(offenders)
	row.Offenders = offenders
	if skipped > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("%d option-only name(s) have no stock-leg tape and were not screened.", skipped))
	}
	if len(offenders) > 0 {
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%d name(s) at or below %s%% on a green tape — the market is naming your exits.", len(offenders), limitText(c.pol.RedOnGreenNameDropPct))
		for _, o := range offenders {
			row.ImpactBase += o.ImpactBase
		}
	} else {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No held name at or below %s%% on a green tape.", limitText(c.pol.RedOnGreenNameDropPct))
	}
	return row
}

// winnerTrim is rule 10: stock-holding names up at least winner_trim_day_up_pct
// with exposure at least winner_trim_min_expo_pct of NLV during the US regular
// session. Off-session evaluates as not_evaluated. Fail-closed on portfolio
// gates and on exposure measurement once a name's day gain triggers (incomplete
// base exposure reads unknown rather than under the size floor); missing or
// non-finite per-name stock day change is skipped (fail-open per name).
func (c *ruleContext) winnerTrim() RuleRow {
	row := RuleRow{ID: RuleWinnerTrim, Number: 10, Title: "Large winner today", Unit: "% day"}
	if !c.in.SessionOpen {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonOffSession
		row.Evidence = "Tape rules evaluate during the US regular session only."
		return row
	}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	row.Threshold = new(c.pol.WinnerTrimDayUpPct)
	var offenders, unmeasured []RuleOffender
	for _, n := range c.in.Names {
		if n.StockDayChangePct == nil || math.IsNaN(*n.StockDayChangePct) || math.IsInf(*n.StockDayChangePct, 0) {
			continue
		}
		if *n.StockDayChangePct < c.pol.WinnerTrimDayUpPct {
			// Not up past the trigger — a true negative on the measured tape,
			// whatever the name's size.
			continue
		}
		// The name is up past the trigger, so the size floor decides. A name
		// whose exposure was never fully measured (missing FX or price, no
		// greeks gap to catch it) degrades to a sum under the floor by
		// construction — comparing it silently skips a winner the rule may
		// exist to trim. Disclosed unknown, never exposure 0.
		if !n.ExposureBaseComplete && !c.greeksGapMaterial(n) {
			unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				Note: fmt.Sprintf("+%.1f%% today with exposure not fully measured — the %.0f%% NLV trim floor can't be ruled out", round1(*n.StockDayChangePct), c.pol.WinnerTrimMinExpoPct)})
			continue
		}
		expo := pct(math.Abs(n.ExposureBase), c.nlv)
		if expo >= c.pol.WinnerTrimMinExpoPct {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				ImpactBase: math.Abs(n.ExposureBase),
				Note:       fmt.Sprintf("+%.1f%% today at %.1f%% of NLV — someone is paying up", round1(*n.StockDayChangePct), round1(expo))})
		}
	}
	sortOffenders(offenders)
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusWatch
		// A measured breach stands; the unmeasured winners stay disclosed on
		// the same row with no ImpactBase — no weight they cannot prove.
		row.Offenders = append(offenders, unmeasured...)
		row.Evidence = fmt.Sprintf("%d oversized name(s) up %s%% or more today — sell strength while the bid is there.", len(offenders), limitText(c.pol.WinnerTrimDayUpPct))
		for _, o := range offenders {
			row.ImpactBase += o.ImpactBase
		}
	case len(unmeasured) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "exposure_incomplete"
		row.Offenders = unmeasured
		row.Evidence = fmt.Sprintf("%d name(s) up %s%% or more today with unmeasured exposure — the %s%% NLV floor can't be ruled out.", len(unmeasured), limitText(c.pol.WinnerTrimDayUpPct), limitText(c.pol.WinnerTrimMinExpoPct))
	default:
		row.Status = RuleStatusPass
		row.Offenders = offenders
		row.Evidence = fmt.Sprintf("No oversized name up %s%% or more today.", limitText(c.pol.WinnerTrimDayUpPct))
	}
	return row
}

// greenDayAction is rule 11: an informational nudge when portfolio daily P&L
// is positive while at least one other rule is at act severity. Fail-open /
// idle by design when daily P&L is unavailable, non-finite, or the account
// source is unhealthy: returns not_evaluated (pnl_unavailable), never blocking
// or masking the underlying act-severity rules themselves.
func (c *ruleContext) greenDayAction(rows []RuleRow) RuleRow {
	row := RuleRow{ID: RuleGreenDayAction, Number: 11, Title: "Positive day with urgent risks open"}
	if !c.in.Account.Healthy || c.in.DailyPnLBase == nil ||
		math.IsNaN(*c.in.DailyPnLBase) || math.IsInf(*c.in.DailyPnLBase, 0) {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonPnLUnavailable
		row.Evidence = "Daily P&L unavailable — nudge idle."
		return row
	}
	actOpen := 0
	for _, r := range rows {
		if r.Status == RuleStatusAct {
			actOpen++
		}
	}
	if *c.in.DailyPnLBase > 0 && actOpen > 0 {
		row.Status = RuleStatusInfo
		row.Evidence = fmt.Sprintf("Portfolio green today with %d act-severity rule(s) open — run the de-risk list now, not on a hypothetical better day.", actOpen)
	} else {
		row.Status = RuleStatusPass
		row.Evidence = "No green-day nudge: either the tape is red or nothing is at act severity."
	}
	return row
}

// rule12HedgeLeg reports whether rule 12 sizes this leg as a hedge: a long
// put on a hedge-listed underlying with delta and underlying present that the
// index-put role pass classified as protection. Rules 2, 3, 4, 13 and 16 use
// the same predicate for their hedge tiers and exemptions, so nothing is
// treated as a hedge that rule 12 cannot size. A derived underlying
// (stock-leg join) never classifies a hedge: pairing a greeks-tick delta
// with a different-source spot is the apples-and-oranges sizing the join
// exists to avoid.
func rule12HedgeLeg(l LegInput) bool {
	return RulebookHedgeLeg(l)
}

// RulebookHedgeLeg exposes the policy-owned hedge classification outside
// the package without duplicating rule 12's predicate. Callers map their
// typed position row into LegInput and receive the exact classification used
// by rules 2, 3, 4, 12, 13 and 16.
func RulebookHedgeLeg(l LegInput) bool {
	return indexPutRoleEligible(l) && l.IndexPutRole == IndexPutRoleProtection
}

// hedgeIntegrity is rule 12: protection-classified index-put short delta as a
// share of gross long delta against regime-dependent bands. Fail-closed:
// missing portfolio gates, missing option delta on any material leg, or
// incomplete base exposure on any held name poisons the ratio and reads
// unknown, never pass; a stale or unseen regime stage takes the worse verdict.
func (c *ruleContext) hedgeIntegrity() RuleRow {
	row := RuleRow{ID: RuleHedgeIntegrity, Number: 12, Title: "Index protection size", Unit: "% gross long"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	grossLong, hedgeShort := 0.0, 0.0
	var gaps, unmeasured []RuleOffender
	var hedgeLegs, directionalLegs []RuleOffender
	for _, n := range c.in.Names {
		if c.greeksGapMaterial(n) {
			gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "delta unavailable on material legs"})
			continue
		}
		// A name whose base exposure was never fully measured (missing FX or
		// price, no greeks gap to catch it) contributes a degraded or zero
		// sum. Dropping it from grossLong shrinks the ratio's denominator, so
		// an under-hedged book reads adequately hedged — the quiet direction.
		// Like a delta gap, it poisons the ratio itself: whole row unknown.
		if !n.ExposureBaseComplete {
			unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol,
				Note: "exposure not fully measured (FX or price missing) — gross long exposure cannot be trusted"})
			continue
		}
		if n.ExposureBase > 0 {
			grossLong += n.ExposureBase
		}
		shorts := indexPutShorts(n.Legs)
		for li, l := range n.Legs {
			if rule12HedgeLeg(l) {
				short := shorts[li]
				hedgeShort += short
				hedgeLegs = append(hedgeLegs, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: round1(short), Note: "portfolio protection"})
			} else if l.IndexPutRole == IndexPutRoleDirectional {
				directionalLegs = append(directionalLegs, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Note: "directional index short"})
			}
		}
	}
	if len(gaps) > 0 || len(unmeasured) > 0 {
		row.Status = RuleStatusUnknown
		row.Offenders = append(gaps, unmeasured...)
		switch {
		case len(gaps) == 0:
			row.Reason = "exposure_incomplete"
			row.Evidence = "Canary cannot calculate protection size because an exposure is incomplete."
		case len(unmeasured) == 0:
			row.Reason = "greeks_gap"
			row.Evidence = "Canary cannot calculate protection size because option delta is missing."
		default:
			row.Reason = "greeks_gap"
			row.Evidence = "Canary cannot calculate protection size because exposure and option delta are incomplete."
		}
		if len(gaps) > 0 {
			c.offSessionGreeksNote(&row)
		}
		return row
	}
	if grossLong <= 0 {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonNoLongBook
		row.Evidence = "No net-long exposure to hedge."
		return row
	}
	if hedgeShort == 0 {
		// A gross-long book with no protection is covered 0%, below every
		// band's bottom: a watch, like any under-hedged book (amendment 17).
		// Act stays the over-hedge tier only.
		row.Observed = new(0.0)
		row.Reason = RuleReasonUnhedged
		for _, leg := range directionalLegs {
			label := strings.TrimSpace(leg.Leg)
			if label == "" {
				label = leg.Symbol
			}
			row.Notes = append(row.Notes, label+" is directional short exposure, not protection")
		}
		return c.regimeEval(func(set string, rt RegimeThresholds) RuleRow {
			r := row
			r.setBands(rt.HedgeBandMinPct, c.pol.OverhedgeMultiple*rt.HedgeBandMaxPct)
			r.Status = RuleStatusWatch
			prefix := "No index protection is open"
			if len(directionalLegs) > 0 {
				prefix = "No index protection is open (the open index puts are directional short exposure)"
			}
			r.Evidence = fmt.Sprintf("%s; the %s band asks for %s–%s%% of gross long exposure.", prefix, RegimeSetWords(set), limitText(rt.HedgeBandMinPct), limitText(rt.HedgeBandMaxPct))
			return r
		})
	}
	ratio := pct(hedgeShort, grossLong)
	row.Observed = new(round1(ratio))
	row.Exempt = hedgeLegs
	return c.regimeEval(func(_ string, rt RegimeThresholds) RuleRow {
		r := row
		minB, maxB := rt.HedgeBandMinPct, rt.HedgeBandMaxPct
		actB := c.pol.OverhedgeMultiple * maxB
		// A range, not a rising pair: both edges belong to the range, the
		// watch limit is the edge on the ratio's side, and act sits above
		// the over-hedge multiple of the top. The owner's at-or-above
		// decision is not applied to these edges, which also
		// bound the protection/directional classification.
		edge := minB
		if ratio > maxB {
			edge = maxB
			// Set for every applicable threshold set: rule 5's hedge
			// exemption stays suppressed if the book is over-band under ANY
			// set the worse-of evaluation consulted.
			c.overHedged = true
		}
		r.setBands(edge, actB)
		rangeText := limitText(minB) + "–" + limitText(maxB)
		switch {
		case ratio > actB:
			r.Status = RuleStatusAct
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, above the %s%% act level (%s× the %s%% range top).", round1(ratio), limitText(actB), limitText(c.pol.OverhedgeMultiple), limitText(maxB))
		case ratio > maxB:
			r.Status = RuleStatusWatch
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, above the %s%% range.", round1(ratio), rangeText)
		case ratio < minB:
			r.Status = RuleStatusWatch
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, below the %s%% range.", round1(ratio), rangeText)
		default:
			r.Status = RuleStatusPass
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, within the %s%% range.", round1(ratio), rangeText)
		}
		return r
	})
}

// exitDiscipline is rule 13: unrealized loss on non-hedge long options as a
// share of cost basis. Fail-closed: missing portfolio gates, a substituted
// non-base FX value, or missing/non-positive cost basis on any material long
// option leg reads unknown unless a measured watch/act breach already governs;
// an unclassifiable index put gets no hedge exemption.
func (c *ruleContext) exitDiscipline() RuleRow {
	row := RuleRow{ID: RuleExitDiscipline, Number: 13, Title: "Long option loss limit", Unit: "% premium lost"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	watch, act := c.pol.ExitWatchLossPct, c.pol.ExitActLossPct
	row.setBands(watch, act)
	var actOff, watchOff, unknowns, exempt []RuleOffender
	worst := 0.0
	for _, n := range c.in.Names {
		for _, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			if rule12HedgeLeg(l) {
				exempt = append(exempt, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
					Note: "hedge leg — decay is the cost of protection; rule 12 sizes it"})
				continue
			}
			if l.CostBasisBase == nil || *l.CostBasisBase <= 0 {
				// Same materiality floor, same reason it cannot be trusted on a
				// substituted base value: an understating pair would drop the leg
				// below the floor and hide an unassessable position.
				if l.MarketValueBaseSource == MarketValueBaseSourceSubstituted ||
					pct(math.Abs(l.MarketValueBase), c.nlv) >= c.pol.GreeksGapFloorPctNLV {
					unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Status: RuleStatusUnknown,
						Note: "cost basis unavailable — loss not assessable"})
				}
				continue
			}
			loss := pct(*l.CostBasisBase-l.MarketValueBase, *l.CostBasisBase)
			band := bandStatus(loss, watch, act)
			if band == RuleStatusPass {
				continue
			}
			worst = math.Max(worst, loss)
			o := RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: round1(loss),
				ImpactBase: math.Abs(l.MarketValueBase), Status: band,
				Note: fmt.Sprintf("-%.0f%% of premium paid; %.1f%% of NLV still salvageable", round1(loss), round1(pct(math.Abs(l.MarketValueBase), c.nlv)))}
			if band == RuleStatusAct {
				actOff = append(actOff, o)
			} else {
				watchOff = append(watchOff, o)
			}
		}
	}
	sortOffenders(actOff)
	sortOffenders(watchOff)
	offenders := append(actOff, watchOff...)
	row.Offenders = offenders
	row.Exempt = exempt
	for _, o := range offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(actOff) > 0:
		row.Status = RuleStatusAct
		row.Observed = new(round1(worst))
		row.Evidence = fmt.Sprintf("%s %s lost at least %s%% of premium paid.", countNoun(len(actOff), "long option position"), agree(len(actOff), "has", "have"), limitText(act))
		row.Offenders = append(offenders, unknowns...)
	case len(watchOff) > 0:
		row.Status = RuleStatusWatch
		row.Observed = new(round1(worst))
		row.Evidence = fmt.Sprintf("%s %s lost at least %s%% of premium paid.", countNoun(len(watchOff), "long option position"), agree(len(watchOff), "has", "have"), limitText(watch))
		row.Offenders = append(offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "cost_basis_unavailable"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs cost basis for %d material long option position(s).", len(unknowns))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No long option position has lost %s%% of premium paid.", limitText(watch))
	}
	return row
}

// fxExposure is rule 14: non-base-currency NLV as a share of NLV (watch-only).
// Fail-closed: an unhealthy account source, missing NLV, or missing/non-finite
// NonBaseNLVBase reads unknown, never pass.
func (c *ruleContext) fxExposure() RuleRow {
	row := RuleRow{ID: RuleFXExposure, Number: 14, Title: "Foreign-currency exposure", Unit: "% NLV"}
	if !c.in.Account.Healthy || !c.hasNLV {
		row.Status = RuleStatusUnknown
		row.Reason = nonEmpty(c.in.Account.Reason, "account_unavailable")
		row.Evidence = "Canary does not have a current account value."
		return row
	}
	if c.in.NonBaseNLVBase == nil || math.IsNaN(*c.in.NonBaseNLVBase) || math.IsInf(*c.in.NonBaseNLVBase, 0) {
		row.Status = RuleStatusUnknown
		row.Reason = "fx_unavailable"
		row.Evidence = "Canary could not calculate foreign-currency exposure from the current positions."
		return row
	}
	watch := c.pol.FXExposureWatchPct
	p := pct(math.Abs(*c.in.NonBaseNLVBase), c.nlv)
	row.Observed = new(round1(p))
	row.Threshold = new(watch)
	ccys := strings.Join(c.in.NonBaseCurrencies, ", ")
	if ccys == "" {
		ccys = "non-base currencies"
	}
	if p >= watch {
		// Watch-only by design: at structurally high non-base exposure a
		// permanent act would be pure alarm fatigue. The rule exists to make
		// the exposure explicit — hedge it or accept it, on purpose.
		row.Status = RuleStatusWatch
		row.ImpactBase = math.Abs(*c.in.NonBaseNLVBase)
		row.Evidence = fmt.Sprintf("%.1f%% of NLV is exposed to %s. The tracking level is %s%%; a 1%% currency move changes NLV by about %.1f%%.", round1(p), ccys, limitText(watch), round1(p/100))
	} else {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("%.1f%% of NLV in non-base currencies, under the %s%% threshold.", round1(p), limitText(watch))
	}
	return row
}

// netExposure is rule 15: the signed stock-equivalent exposure of the whole
// book, hedges included, as a share of NLV. It answers how far the book moves
// with the market, which premium and cash figures do not. Names with missing
// delta contribute an interval; partial data may indict, never acquit. The
// bands are regime-conditional (amendment 17), and the stress read consumes
// this verdict as its only net-exposure definition.
func (c *ruleContext) netExposure() RuleRow {
	row := RuleRow{ID: RuleNetExposure, Number: 15, Title: "Net market exposure", Unit: "% NLV"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	low, high, grossLong, grossShort := 0.0, 0.0, 0.0, 0.0
	var contributors, gaps []RuleOffender
	exact, bounded := true, true
	for _, n := range c.in.Names {
		if n.ExposureBaseComplete && !c.greeksGapMaterial(n) {
			low += n.ExposureBase
			high += n.ExposureBase
			if n.ExposureBase > 0 {
				grossLong += n.ExposureBase
			} else {
				grossShort -= n.ExposureBase
			}
			if n.ExposureBase != 0 {
				contributors = append(contributors, RuleOffender{Symbol: n.Symbol,
					Observed: round1(pct(n.ExposureBase, c.nlv)), ImpactBase: math.Abs(n.ExposureBase)})
			}
			continue
		}
		exact = false
		lo, hi, ok := nameExposureInterval(n)
		if !ok {
			bounded = false
			gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "exposure not measurable (delta, price or FX missing)"})
			continue
		}
		low += lo
		high += hi
		gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "delta missing on material legs; bounded, not measured"})
	}
	sortOffenders(contributors)
	net := low
	proven := 0.0
	switch {
	case exact:
		proven = math.Abs(net)
	case bounded && low > 0:
		proven, net = low, low
	case bounded && high < 0:
		proven, net = -high, high
	}
	p := pct(proven, c.nlv)
	direction := "long"
	if net < 0 {
		direction = "short"
	}
	bound := ""
	if !exact {
		bound = " at least"
	}
	return c.regimeEval(func(set string, rt RegimeThresholds) RuleRow {
		r := row
		watch, act := rt.NetExposureWatchPct, rt.NetExposureActPct
		r.setBands(watch, act)
		status := bandStatus(p, watch, act)
		name := RegimeSetWords(set)
		if !exact && (!bounded || status == RuleStatusPass) {
			r.Status = RuleStatusUnknown
			r.Reason = "greeks_gap"
			r.Offenders = gaps
			r.Evidence = fmt.Sprintf("Canary could not measure net exposure: %d underlying(s) lack option delta, a price or an FX rate.", len(gaps))
			c.offSessionGreeksNote(&r)
			return r
		}
		if exact && net == 0 {
			r.Status = RuleStatusPass
			r.Observed = new(0.0)
			r.Evidence = fmt.Sprintf("The book carries no net market exposure; the %s set's watch starts at %s%% of NLV.", name, limitText(watch))
			return r
		}
		r.Status = status
		r.Observed = new(round1(p))
		r.ObservedIsLowerBound = !exact
		r.ImpactBase = proven
		switch status {
		case RuleStatusAct:
			r.Evidence = fmt.Sprintf("The book is net %s%s %.1f%% of NLV, at or above the %s set's %s%% act level; orders that add to the net %s are held until it is back under %s%%.", direction, bound, round1(p), name, limitText(act), direction, limitText(watch))
		case RuleStatusWatch:
			r.Evidence = fmt.Sprintf("The book is net %s%s %.1f%% of NLV; the %s set's watch starts at %s%% and act at %s%%. Orders that add to the net %s are held until it is back under the watch level.", direction, bound, round1(p), name, limitText(watch), limitText(act), direction)
		default:
			r.Evidence = fmt.Sprintf("The book is net %s %.1f%% of NLV, under the %s set's %s%% watch level.", direction, round1(p), name, limitText(watch))
		}
		if status != RuleStatusPass {
			r.Offenders = nil
			for _, o := range contributors {
				if (net > 0) == (o.Observed > 0) {
					r.Offenders = append(r.Offenders, o)
				}
			}
			r.Offenders = append(r.Offenders, gaps...)
		}
		if exact {
			r.Notes = append(slices.Clone(r.Notes), fmt.Sprintf("gross long %.1f%%, gross short %.1f%% of NLV, hedges included", round1(pct(grossLong, c.nlv)), round1(pct(grossShort, c.nlv))))
		}
		return r
	})
}

func (c *ruleContext) greeksGapMaterial(n NameInput) bool {
	return c.hasNLV && pct(n.GreeksGapNotionalBase, c.nlv) >= c.pol.GreeksGapFloorPctNLV
}

// offSessionGreeksNote marks a greeks-driven unknown reached while the
// regular session is closed: the broker's model ticks pause off-session, so
// the gap is the expected closed-market state rather than a data fault. The
// status stays unknown — expected is still not clean — but the note lets a
// consumer defer action until the open instead of treating it as broken.
func (c *ruleContext) offSessionGreeksNote(row *RuleRow) {
	if c.in.SessionOpen {
		return
	}
	row.Notes = append(row.Notes, "off-session: option greeks pause outside the regular session; this unknown is expected to fill at the open")
}

// statusWeight orders rule statuses by severity for ranking and worse-of
// comparisons (regime worse-of, rule 2's two tiers).
func statusWeight(s string) int {
	switch s {
	case RuleStatusAct:
		return 5
	case RuleStatusWatch:
		return 4
	case RuleStatusUnknown:
		return 3
	case RuleStatusInfo:
		return 2
	case RuleStatusNotEvaluated:
		return 1
	default:
		return 0
	}
}

func rankRows(rows []RuleRow) []int {
	idx := make([]int, 0, len(rows))
	for i := range rows {
		idx = append(idx, i)
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ra, rb := rows[idx[a]], rows[idx[b]]
		if ruleModeWeight(ra.Mode) != ruleModeWeight(rb.Mode) {
			return ruleModeWeight(ra.Mode) > ruleModeWeight(rb.Mode)
		}
		if statusWeight(ra.Status) != statusWeight(rb.Status) {
			return statusWeight(ra.Status) > statusWeight(rb.Status)
		}
		if ra.ImpactBase != rb.ImpactBase {
			return ra.ImpactBase > rb.ImpactBase
		}
		return ra.Number < rb.Number
	})
	return idx
}

func ruleModeWeight(mode string) int {
	switch mode {
	case RuleModeAlert:
		return 3
	case RuleModeTrack:
		return 2
	default:
		return 1
	}
}

// worseRunway folds one offending leg into the row's status: a leg at the
// act horizon or inside it acts (at or within).
func worseRunway(current string, dte, actDTE int) string {
	if dte <= actDTE {
		return RuleStatusAct
	}
	if current != RuleStatusAct {
		return RuleStatusWatch
	}
	return current
}

func sortOffenders(o []RuleOffender) {
	sort.SliceStable(o, func(i, j int) bool {
		if o[i].ImpactBase != o[j].ImpactBase {
			return o[i].ImpactBase > o[j].ImpactBase
		}
		return math.Abs(o[i].Observed) > math.Abs(o[j].Observed)
	})
}

func isPut(right string) bool { return right == "P" || right == "PUT" || right == "p" }

func isCall(right string) bool { return right == "C" || right == "CALL" || right == "c" }

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

func pct(v, base float64) float64 {
	if base == 0 {
		return 0
	}
	return v / base * 100
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func nonEmpty(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}
