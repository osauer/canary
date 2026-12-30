// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// EarningsWindow is the one window test rules 8 and 20 and the per-name
// earnings row share, so the row and the rules cannot disagree. It returns
// "" when the date is unknown, stale or its session distance uncomputable.
func EarningsWindow(e EarningsInput, freezeSessions int) string {
	if !e.Known || e.Stale || e.SessionsUntil == nil {
		return ""
	}
	if *e.SessionsUntil >= 0 && *e.SessionsUntil <= freezeSessions {
		return EarningsWindowInside
	}
	return EarningsWindowOutside
}

// earningsFor resolves usable earnings context for a name; ok=false means
// unknown/stale and the caller must degrade, not pass.
func (c *ruleContext) earningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.Known || e.Stale {
		return e, false
	}
	return e, true
}

func (c *ruleContext) terminalEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.TerminalNonReporting || e.Stale || e.Source != "verified_terminal" || e.Reason == "" {
		return e, false
	}
	return e, true
}

// nonIssuerSecurityEarningsFor recognizes a holding whose security type has no
// issuer earnings concept. The daemon classifies the type; this only accepts
// its closed vocabulary. Unlike the broker-identity path it needs no exact
// contract, because an index or a fund has no issuer to report at any conID.
func (c *ruleContext) nonIssuerSecurityEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.NonIssuerSecurity || e.Stale || e.Source != "security_type" {
		return e, false
	}
	return e, true
}

func (c *ruleContext) brokerNonIssuerEarningsFor(name NameInput) (EarningsInput, bool) {
	e, found := c.in.Earnings[name.Symbol]
	// The broker proof identifies the held stock contract only. Without each
	// option leg's exact underlying ConID, a mixed symbol group must use the
	// ordinary issuer-event evidence path.
	if len(name.Legs) != 0 || !found || !e.NotApplicable || e.Stale || e.Source != "broker_identity" || e.Reason != EarningsReasonBrokerNonIssuer {
		return e, false
	}
	return e, true
}

// heldStockNonIssuer reports a broker-proven ETF held as stock beside options
// on it. Only rule 1's hedge credit reads it (EarningsInput.HeldStockNonIssuer).
func (c *ruleContext) heldStockNonIssuer(sym string) bool {
	e := c.in.Earnings[sym]
	return e.HeldStockNonIssuer && !e.Known && !e.Stale
}

// unresolvedTerminalEarningsFor identifies exact-contract terminal authority
// that was present but could not grant the exemption (expired, stale, identity
// conflict, or date-source conflict). The daemon's Source vocabulary is the
// typed boundary; these states must fail closed before option-side or size
// relevance can turn absence into a pass.
func (c *ruleContext) unresolvedTerminalEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || e.Source != "verified_terminal" {
		return e, false
	}
	if _, accepted := c.terminalEarningsFor(sym); accepted {
		return e, false
	}
	return e, true
}

func (c *ruleContext) unresolvedBrokerEarningsFor(name NameInput) (EarningsInput, bool) {
	e, found := c.in.Earnings[name.Symbol]
	if !found || e.Source != "broker_identity" {
		return e, false
	}
	if _, accepted := c.brokerNonIssuerEarningsFor(name); accepted {
		return e, false
	}
	return e, true
}

func unresolvedTerminalEarningsOffender(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact-contract terminal authority is unresolved; no date or exemption is usable"}
}

func unresolvedBrokerEarningsOffender(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact-contract broker identity authority is unresolved; no date or exemption is usable"}
}

func unresolvedIssuerEarningsOffender(sym string, e EarningsInput) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "ordinary issuer earnings date " + earningsGapWord(e)}
}

func terminalEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact contract is verified terminal/non-reporting; no future issuer earnings event applies"}
}

func brokerNonIssuerEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact broker identity proves a nonissuer security; issuer earnings do not apply"}
}

func nonIssuerSecurityEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "security type has no issuer earnings; issuer earnings do not apply"}
}

// earningsExemptionReason names the exemption class when exactly one kind of
// authority produced every exempt row. A mix stays the generic not-applicable
// reason so a reader cannot infer a single authority from a mixed set.
func earningsExemptionReason(terminal, broker, secType int) string {
	switch {
	case broker > 0 && terminal == 0 && secType == 0:
		return EarningsReasonBrokerNonIssuer
	case terminal > 0 && broker == 0 && secType == 0:
		return EarningsReasonTerminalNonReporting
	case secType > 0 && terminal == 0 && broker == 0:
		return EarningsReasonNonIssuerSecurity
	default:
		return EarningsReasonNotApplicable
	}
}

// earningsApplicability tracks non-issuer exemptions and unresolved
// non-issuer/terminal classifications in the canonical precedence order shared
// by rules 6, 7, 8, and 20.
type earningsApplicability struct {
	exempt                    []RuleOffender
	terminal, broker, secType int
}

func (a *earningsApplicability) checkExemptOrUnresolved(c *ruleContext, n NameInput) (handled bool, unknown *RuleOffender) {
	if _, terminal := c.terminalEarningsFor(n.Symbol); terminal {
		a.exempt = append(a.exempt, terminalEarningsExemption(n.Symbol))
		a.terminal++
		return true, nil
	}
	if _, nonissuer := c.brokerNonIssuerEarningsFor(n); nonissuer {
		a.exempt = append(a.exempt, brokerNonIssuerEarningsExemption(n.Symbol))
		a.broker++
		return true, nil
	}
	if _, nonissuer := c.nonIssuerSecurityEarningsFor(n.Symbol); nonissuer {
		a.exempt = append(a.exempt, nonIssuerSecurityEarningsExemption(n.Symbol))
		a.secType++
		return true, nil
	}
	if _, unresolved := c.unresolvedTerminalEarningsFor(n.Symbol); unresolved {
		o := unresolvedTerminalEarningsOffender(n.Symbol)
		return true, &o
	}
	if _, unresolved := c.unresolvedBrokerEarningsFor(n); unresolved {
		o := unresolvedBrokerEarningsOffender(n.Symbol)
		return true, &o
	}
	return false, nil
}

func (a *earningsApplicability) reason() string {
	return earningsExemptionReason(a.terminal, a.broker, a.secType)
}

// catalystCoverage is rule 6: out-of-the-money long options expiring before
// the issuer's next earnings announcement. Fail-closed: an unhealthy account
// or positions source, missing NLV, an unknown/stale/conflicting/withdrawn
// earnings date on an ordinary issuer, unresolved terminal or broker non-issuer
// evidence, or a missing underlying price (OTM-ness unassessable) reads
// unknown when no measured breach is present, never pass.
func (c *ruleContext) catalystCoverage() RuleRow {
	row := RuleRow{ID: RuleCatalystCoverage, Number: 6, Title: "Earnings timing"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	earningsDrove := false
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				earningsDrove = true
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if possible := expectedCatalystOffenders(n, e.Expected); len(possible) > 0 {
				expected = append(expected, possible...)
				continue
			}
			// Unknown ordinary issuers are unresolved before option relevance.
			// Absence of a long option is not evidence that earnings do not
			// apply to the held name.
			earningsDrove = true
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		hasLong := false
		for _, l := range n.Legs {
			if l.Quantity > 0 {
				hasLong = true
				break
			}
		}
		if !hasLong {
			continue
		}
		assessed++
		var otmLegs []LegInput
		unassessable := 0
		for _, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			if l.Underlying == nil {
				// OTM-ness unassessable — a named unknown, never a silent
				// skip: skipping here once produced a false pass on a leg
				// that expired before its earnings date.
				unassessable++
				continue
			}
			if OptionIntrinsicPerShare(l.Right, *l.Underlying, l.Strike) > 0 {
				continue
			}
			otmLegs = append(otmLegs, l)
		}
		if unassessable > 0 {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d long leg(s) with underlying unavailable — OTM-ness unassessable", unassessable)})
		}
		if len(otmLegs) == 0 {
			continue
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			earningsDrove = true
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d OTM long leg(s), earnings date %s", len(otmLegs), earningsGapWord(e))})
			continue
		}
		for _, l := range otmLegs {
			if expiresBeforeCatalyst(l.Expiry, e) {
				offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
					Observed: float64(l.DTE), ImpactBase: math.Abs(l.MarketValueBase),
					Note: fmt.Sprintf("expires %s, earnings %s%s", l.Expiry.Format("Jan 2"), e.Date.Format("Jan 2"), estNote(e))})
			}
		}
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s %s before the next earnings announcement.", countNoun(len(offenders), "out-of-the-money long option"), agree(len(offenders), "expires", "expire"))
		row.Offenders = append(row.Offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s may expire before the next earnings announcement, whose date is expected but not published.", countNoun(len(expected), "out-of-the-money long option"))
		row.Offenders = append(row.Offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "underlying_unavailable"
		if earningsDrove {
			row.Reason = "earnings_unknown"
		}
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs an earnings date or underlying price for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = "No out-of-the-money long option expires before the next earnings announcement."
	}
	return row
}

// overwriteEarnings is rule 7: short options open across an issuer's next
// earnings gap, rising to act on short calls or when short-put assignment
// notional breaches the line or issuer NLV cap. Fail-closed: missing portfolio
// gates, unresolved or missing ordinary-issuer earnings, or unknown print
// time-of-day on boundary expiries never pass (ambiguous timing flags
// conservatively; missing FX on a spanning short put stays at watch with
// assignment notional disclosed as unassessable).
func (c *ruleContext) overwriteEarnings() RuleRow {
	row := RuleRow{ID: RuleOverwriteEarnings, Number: 7, Title: "Short options held through earnings"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	var actOffenders, watchOffenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if possible := expectedOverwriteOffenders(n, e.Expected); len(possible) > 0 {
				expected = append(expected, possible...)
				continue
			}
			// Resolve ordinary issuer applicability before short-option
			// relevance so a stock-only name cannot pass by omission.
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		hasShort := false
		for _, l := range n.Legs {
			if l.Quantity < 0 {
				hasShort = true
				break
			}
		}
		if !hasShort {
			continue
		}
		assessed++
		var shortCalls, shortPuts []LegInput
		for _, l := range n.Legs {
			switch {
			case l.Quantity < 0 && isCall(l.Right):
				shortCalls = append(shortCalls, l)
			case l.Quantity < 0 && isPut(l.Right):
				shortPuts = append(shortPuts, l)
			}
		}
		if len(shortCalls) == 0 && len(shortPuts) == 0 {
			continue
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d short option leg(s), earnings date %s", len(shortCalls)+len(shortPuts), earningsGapWord(e))})
			continue
		}
		for _, l := range shortCalls {
			spans, ambiguous := spansEarningsGap(c.in.AsOf, l.Expiry, e)
			if !spans {
				continue
			}
			note := fmt.Sprintf("short through earnings %s%s", e.Date.Format("Jan 2"), estNote(e))
			if ambiguous {
				note += "; time-of-day unknown, flagged conservatively"
			}
			actOffenders = append(actOffenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
				ImpactBase: math.Abs(l.MarketValueBase), Note: note})
		}
		// Short puts spanning the print: watch by default, act when the
		// assignment notional would move the book (a gap through the strike
		// is a forced size-up on earnings day). FX unknown ⇒ the notional
		// tier is unassessable — stay at watch, disclosed, never quietly
		// escalate or drop.
		var namePutOffenders []RuleOffender
		namePutPct, nameTierKnown := 0.0, true
		for _, l := range shortPuts {
			spans, ambiguous := spansEarningsGap(c.in.AsOf, l.Expiry, e)
			if !spans {
				continue
			}
			note := fmt.Sprintf("short put through earnings %s%s", e.Date.Format("Jan 2"), estNote(e))
			if ambiguous {
				note += "; time-of-day unknown, flagged conservatively"
			}
			o := RuleOffender{Symbol: n.Symbol, Leg: l.Desc, ImpactBase: math.Abs(l.MarketValueBase)}
			if l.FXToBase == nil {
				nameTierKnown = false
				o.Note = note + "; assignment notional unassessable (FX unknown)"
				namePutOffenders = append(namePutOffenders, o)
				continue
			}
			assignBase := l.Strike * l.Multiplier * math.Abs(l.Quantity) * *l.FXToBase
			linePct := pct(assignBase, c.nlv)
			namePutPct += linePct
			o.Observed = round1(linePct)
			o.Note = note + fmt.Sprintf("; assignment %.1f%% of NLV", round1(linePct))
			if linePct >= c.pol.ShortPutActLinePctNLV {
				actOffenders = append(actOffenders, o)
			} else {
				namePutOffenders = append(namePutOffenders, o)
			}
		}
		if nameTierKnown && namePutPct >= c.pol.ShortPutActNamePctNLV {
			actOffenders = append(actOffenders, namePutOffenders...)
		} else {
			watchOffenders = append(watchOffenders, namePutOffenders...)
		}
	}
	sortOffenders(actOffenders)
	sortOffenders(watchOffenders)
	sortOffenders(expected)
	offenders := slices.Concat(actOffenders, watchOffenders, expected)
	row.Offenders = offenders
	row.Exempt = app.exempt
	for _, o := range offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(actOffenders) > 0:
		row.Status = RuleStatusAct
		row.Evidence = fmt.Sprintf("%s %s open through earnings and %s the assignment-exposure limit.", countNoun(len(actOffenders), "short option position"), agree(len(actOffenders), "remains", "remain"), agree(len(actOffenders), "exceeds", "exceed"))
		row.Offenders = append(offenders, unknowns...)
	case len(watchOffenders) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s %s open through the next earnings announcement.", countNoun(len(watchOffenders), "short option position"), agree(len(watchOffenders), "remains", "remain"))
		row.Offenders = append(offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s may be open through the next earnings announcement, whose date is expected but not published.", countNoun(len(expected), "short option position"))
		row.Offenders = append(offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = "No short option remains open through a known earnings announcement."
	}
	return row
}

// earningsSizeFreeze is rule 8: holdings within earnings_freeze_sessions of
// earnings while the issuer breaches rule 1. Fail-closed: missing portfolio
// gates, unresolved or missing ordinary-issuer earnings, or an unmeasured
// rule-1 issuer loss when earnings are inside or not provably outside the
// freeze window reads unknown, never pass.
func (c *ruleContext) earningsSizeFreeze() RuleRow {
	row := RuleRow{ID: RuleEarningsSizeFreeze, Number: 8, Title: "Position size near earnings", Unit: "sessions"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	freeze := c.pol.EarningsFreezeSessions
	row.Threshold = new(float64(freeze))
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if issuer, found := c.issuerFor(n.Symbol); found && e.Expected.near(freeze) &&
				(issuer.status == RuleStatusWatch || issuer.status == RuleStatusAct) {
				expected = append(expected, RuleOffender{Symbol: n.Symbol, ImpactBase: issuer.exposure.WorstCaseLossBase,
					Note: fmt.Sprintf("issuer %s can lose %.1f%% of NLV at worst, earnings %s",
						issuer.exposure.Issuer, round1(issuer.exposure.WorstCaseLossPct), e.Expected.words())})
				continue
			}
			// Resolve ordinary issuer applicability before the size threshold.
			// A small holding is not proof that issuer earnings do not apply.
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		assessed++
		// "While rule 1 is breached": the size test is rule 1's own verdict on
		// the name's issuer, so the two rules cannot disagree about size.
		issuer, found := c.issuerFor(n.Symbol)
		if !found || issuer.status == RuleStatusUnknown {
			// Size not assessable — the freeze cannot be ruled out unless the
			// earnings date is provably outside the window.
			if e, _ := c.earningsFor(n.Symbol); EarningsWindow(e, freeze) == EarningsWindowOutside {
				continue
			}
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: "size not assessable (worst-case loss not measured) with earnings unknown or near — freeze window can't be ruled out"})
			continue
		}
		if issuer.status != RuleStatusWatch && issuer.status != RuleStatusAct {
			continue
		}
		p := issuer.exposure.WorstCaseLossPct
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Observed: round1(p),
				Note: "oversized with earnings date " + earningsGapWord(e)})
			continue
		}
		if e.SessionsUntil == nil {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Observed: round1(p), Note: "session distance uncomputable"})
			continue
		}
		if EarningsWindow(e, freeze) == EarningsWindowInside {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: float64(*e.SessionsUntil),
				ImpactBase: issuer.exposure.WorstCaseLossBase,
				Note: fmt.Sprintf("issuer %s can lose %.1f%% of NLV at worst, earnings %s%s in %d session(s)",
					issuer.exposure.Issuer, round1(p), e.Date.Format("Jan 2"), estNote(e), *e.SessionsUntil)})
		}
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusAct
		row.Evidence = fmt.Sprintf("%d position(s) on an issuer at or above rule 1's watch level are within %d trading sessions of earnings.", len(offenders), freeze)
		row.Offenders = append(row.Offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%d position(s) on an issuer at or above rule 1's watch level may be within %d trading sessions of earnings, whose date is expected but not published.", len(expected), freeze)
		row.Offenders = append(row.Offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		// Each offender note names what failed — the earnings date, the delta,
		// or the exposure measurement — so the sentence stays neutral.
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date or complete exposure for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No position on an issuer at or above rule 1's watch level is within %d trading sessions of earnings.", freeze)
	}
	return row
}

// earningsPremiumFreeze: rule 20 — any long option premium at risk on a
// held name inside the earnings window acts, whatever the issuer's size.
// Only names carrying premium are assessed, so a stock-only name is rule
// 8's; the exemptions and the unknown handling are rule 8's own, and a name
// whose date is unknown, stale, withdrawn or past (reported, next date not
// published) keeps the row from passing while it carries premium.
func (c *ruleContext) earningsPremiumFreeze() RuleRow {
	row := RuleRow{ID: RuleEarningsPremiumFreeze, Number: 20, Title: "Premium at risk near earnings", Unit: "sessions"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	freeze := c.pol.EarningsFreezeSessions
	row.Threshold = new(float64(freeze))
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed, withPremium := 0, 0
	for _, n := range c.in.Names {
		premium, legs, measured := 0.0, 0, true
		figures := PremiumAtRiskLegs(n.Legs)
		for i, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			legs++
			atRisk, ok := figures[i].AtRisk, figures[i].OK
			if !ok {
				// The premium is there; only its size is unknown. The name is
				// assessed and the figure disclosed as a lower bound.
				measured = false
				continue
			}
			premium += atRisk
		}
		if legs == 0 {
			continue
		}
		withPremium++
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		size := fmt.Sprintf("%.1f%% of NLV", round1(pct(premium, c.nlv)))
		if !measured {
			size = "at least " + size + ", a leg unmeasured"
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok && e.Expected.near(freeze) {
			expected = append(expected, RuleOffender{Symbol: n.Symbol, ImpactBase: premium,
				Note: fmt.Sprintf("%s with %s of premium at risk, earnings %s", countNoun(legs, "long option position"), size, e.Expected.words())})
			continue
		}
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, ImpactBase: premium,
				Note: "premium at risk with earnings date " + earningsGapWord(e)})
			continue
		}
		if e.SessionsUntil == nil {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, ImpactBase: premium, Note: "session distance uncomputable"})
			continue
		}
		assessed++
		if EarningsWindow(e, freeze) != EarningsWindowInside {
			continue
		}
		offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: float64(*e.SessionsUntil), ImpactBase: premium,
			Note: fmt.Sprintf("%s with %s of premium at risk, earnings %s%s in %d session(s)",
				countNoun(legs, "long option position"), size, e.Date.Format("Jan 2"), estNote(e), *e.SessionsUntil)})
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusAct
		row.Offenders = append(row.Offenders, unknowns...)
		row.Evidence = fmt.Sprintf("%s %s premium at risk within %d trading sessions of earnings.",
			countNoun(len(offenders), "held name"), agree(len(offenders), "carries", "carry"), freeze)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Offenders = append(row.Offenders, unknowns...)
		row.Evidence = fmt.Sprintf("%s %s premium at risk and may be within %d trading sessions of earnings, whose date is expected but not published.",
			countNoun(len(expected), "held name"), agree(len(expected), "carries", "carry"), freeze)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date for %d name(s) carrying premium at risk.", len(unknowns))
	case withPremium == 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonNoLongOptions
		row.Evidence = "No long option position is open, so no premium is at risk into earnings."
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No held name carries premium at risk within %d trading sessions of earnings.", freeze)
	}
	return row
}

// expectedCatalystOffenders is rule 6 on a name without a usable date: its
// out-of-the-money long options that expire before the expected window ends,
// so possibly before the report.
func expectedCatalystOffenders(n NameInput, x *ExpectedEarnings) []RuleOffender {
	if x == nil || x.Overdue {
		return nil
	}
	var out []RuleOffender
	for _, l := range n.Legs {
		if l.Quantity <= 0 || l.Underlying == nil || OptionIntrinsicPerShare(l.Right, *l.Underlying, l.Strike) > 0 || dateOnly(l.Expiry).After(dateOnly(x.To)) {
			continue
		}
		out = append(out, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE), ImpactBase: math.Abs(l.MarketValueBase),
			Note: fmt.Sprintf("expires %s, earnings %s", l.Expiry.Format("Jan 2"), x.words())})
	}
	return out
}

// expectedOverwriteOffenders is rule 7 on a name without a usable date: its
// short options still open when the expected window opens.
func expectedOverwriteOffenders(n NameInput, x *ExpectedEarnings) []RuleOffender {
	if x == nil {
		return nil
	}
	var out []RuleOffender
	for _, l := range n.Legs {
		if l.Quantity >= 0 || dateOnly(l.Expiry).Before(dateOnly(x.From)) {
			continue
		}
		out = append(out, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, ImpactBase: math.Abs(l.MarketValueBase),
			Note: "short with earnings " + x.words()})
	}
	return out
}

// expiresBeforeCatalyst: rule 6 — an OTM long that dies before its name's
// earnings gap. AMC on expiry day: the option expires at the close, the gap
// happens after → dies before the catalyst → true. BMO on expiry day: the
// gap happened pre-open → option lived through it → false. Unknown time of
// day on expiry day is conservative (true, disclosed by caller).
func expiresBeforeCatalyst(expiry time.Time, e EarningsInput) bool {
	ed, xd := dateOnly(e.Date), dateOnly(expiry)
	if xd.Before(ed) {
		return true
	}
	if xd.Equal(ed) {
		switch e.TimeOfDay {
		case "bmo":
			return false
		default: // amc or unknown → gap is after the close
			return true
		}
	}
	return false
}

// spansEarningsGap: rule 7 — a short call alive through the earnings gap.
// ambiguous=true when the verdict hinged on an unknown time-of-day.
func spansEarningsGap(now, expiry time.Time, e EarningsInput) (spans, ambiguous bool) {
	ed, xd, today := dateOnly(e.Date), dateOnly(expiry), dateOnly(now)
	if ed.Before(today) || xd.Before(ed) {
		return false, false
	}
	if xd.Equal(ed) {
		switch e.TimeOfDay {
		case "amc":
			return false, false // dies at the close, gap is after
		case "bmo":
			return true, false
		default:
			return true, true // conservative
		}
	}
	return true, false
}

func earningsGapWord(e EarningsInput) string {
	if e.Expected != nil {
		return e.Expected.words()
	}
	if e.Known && e.Stale {
		return "stale (" + earningsReasonWords(e.Reason) + ")"
	}
	if !e.Known && !e.ReportedOn.IsZero() {
		return "last reported on " + e.ReportedOn.Format("Jan 2") + ", next date not yet published"
	}
	if e.Reason != "" {
		return earningsReasonWords(e.Reason)
	}
	return "unknown"
}

func earningsReasonWords(reason string) string {
	switch reason {
	case "no_date_published":
		return "not published by the provider"
	case "unsupported_security":
		return "unsupported by the provider"
	case "format_change":
		return "unreadable after a provider format change"
	case "transport_failure":
		return "unavailable after a provider transport failure"
	case "conflicting_sources":
		return "conflicting across providers"
	case "not_observed":
		return "not checked yet"
	case "retained_last_good":
		return "retained from the last good provider result"
	case "single_source":
		return "confirmed by only one provider"
	case "date_elapsed":
		return "elapsed without a newly published date"
	case "date_withdrawn":
		return "withdrawn by the provider before the day"
	case "reported":
		return "reported, next date not yet published"
	default:
		return "unknown"
	}
}

func estNote(e EarningsInput) string {
	if e.Estimated {
		return " (estimated)"
	}
	return ""
}
