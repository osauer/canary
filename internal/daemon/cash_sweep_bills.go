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

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Bill selection (internal-docs/design/cash-sweep.md Phase B). An invest row
// names one bill: for USD the outstanding bill from TreasuryDirect's list
// maturing nearest the rung's target inside [min_maturity_days,
// max_maturity_days], resolved at the broker by CUSIP; for EUR, GBP and CAD
// the owner's listed ISINs, resolved and filtered the same way. Each is asked
// as its instrument's security types (A10: BILL for US bills; BILL then
// BOND for the others). A candidate becomes the row's bill only once
// contract details name exactly one BILL or BOND line with its size rules
// and minimum tick and a quote carries a price;
// the row's quantity is then sized in the bill's order unit on that grid.
// Otherwise the currency reads universe_unavailable (no list to choose from)
// or instrument_unresolved (nothing confirmed), with the evidence, and no
// row exists. A stale quote keeps the row and adds
// fresh_bill_quote_required. A redemption reads its held bill's line by
// contract id for the same grid and its session.

// cashSweepBillSource is what bill selection reads. The server implements
// it; tests fake it.
type cashSweepBillSource interface {
	// usBills is TreasuryDirect's outstanding list, when it can be served.
	usBills(now time.Time) ([]bondsource.USBill, time.Time, string)
	// lines are the broker's lines for an identifier in a currency, asked as
	// secTypes in order (BILL, BOND).
	lines(ctx context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error)
	// quote reads one quote for a line.
	quote(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error)
	// held are the broker's lines for a held contract id, asked as secTypes.
	held(ctx context.Context, conID int, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error)
}

// cashSweepResolveBudget bounds bill selection per refresh, so a slow
// gateway cannot stall the proposal cycle; lookups keep running detached and
// the next cycle finds them.
const cashSweepResolveBudget = 10 * time.Second

// cashSweepMaxBillAttempts bounds how many candidates one currency confirms
// and quotes per cycle, nearest the rung first; the best net of those is
// bought.
const cashSweepMaxBillAttempts = 6

// serverBillSource reads the daemon's own list, directory and quotes.
type serverBillSource struct{ s *Server }

func (src serverBillSource) usBills(now time.Time) ([]bondsource.USBill, time.Time, string) {
	u := src.s.billUniverse()
	bills, at, reason := u.Snapshot(now)
	if reason != "" {
		u.RequestRefresh()
	}
	return bills, at, reason
}

func (src serverBillSource) lines(ctx context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	return src.s.bondDirectory().Lookup(ctx, ibkrlib.BondContractRequest{IDType: idType, ID: id, Currency: ccy, SecTypes: secTypes}, bondline.DetailsWait)
}

func (src serverBillSource) quote(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error) {
	return src.s.bondDirectory().QuoteFor(ctx, line)
}

func (src serverBillSource) held(ctx context.Context, conID int, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error) {
	return src.s.bondDirectory().Lookup(ctx, ibkrlib.BondContractRequest{ConID: conID, Currency: ccy, SecTypes: secTypes}, bondline.DetailsWait)
}

// cashSweepBillSourceFor is the bill source the engine reads: the test
// override, else the server's own, else none.
func (e *proposalEngine) cashSweepBillSourceFor() cashSweepBillSource {
	if e == nil || e.server == nil {
		return nil
	}
	b := e.server.bondSupport()
	b.mu.Lock()
	override := b.source
	b.mu.Unlock()
	if override != nil {
		return override
	}
	return serverBillSource{s: e.server}
}

// cashSweepBillCandidate is one bill a currency could buy.
type cashSweepBillCandidate struct {
	idType, id, instrument, source string
	maturity                       time.Time
	days                           int
	maturitySource                 string
	publicFetchedAt                time.Time
	resolutionSource               string
	// line is set when the candidate was found by resolving it (an owner's
	// ISIN); a TreasuryDirect bill is resolved when it is tried.
	line *ibkrlib.BondContractDetails
}

// cashSweepResolveBills names the bill every invest currency buys, or turns
// the currency into universe_unavailable or instrument_unresolved. It keeps
// plan.status.Currencies in step with plan.currencies.
func cashSweepResolveBills(ctx context.Context, src cashSweepBillSource, bucket *policyfiles.CashSweep, plan *cashSweepPlan, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, cashSweepResolveBudget)
	defer cancel()
	for i := range plan.currencies {
		cp := &plan.currencies[i]
		switch {
		case cp.side == rpc.CashSweepSideInvest && policyfiles.SweepIsBill(cp.instrument):
			cashSweepResolveCurrency(ctx, src, bucket.ForCurrency(cp.status.Currency), cp, plan.feeRates, now)
		case cp.side == rpc.CashSweepSideInvest:
			// The declared ETF is matched by contract id, which Canary does not
			// resolve: there is nothing it could order, so there is no row.
			cp.side = ""
			cp.status.State = rpc.CashSweepStateInstrumentUnresolved
			cp.status.Reason = "the declared ETF is matched by contract id, which Canary does not resolve yet; no ETF order is proposed and the cash stays cash"
		case cp.side == rpc.CashSweepSideRedeem && cp.holding != nil && policyfiles.SweepIsBill(cp.holding.Instrument):
			cashSweepResolveRedemption(ctx, src, cp, now)
		}
		if i < len(plan.status.Currencies) && plan.status.Currencies[i].Currency == cp.status.Currency {
			plan.status.Currencies[i] = cp.status
		}
	}
}

// cashSweepResolveRedemption reads the held bill's line by contract id for
// its order grid and session and puts the sale on the grid. A line without
// the rules, or a sale the grid refuses, keeps the row and blocks it: the
// shortfall below keep_cash is news the owner needs even when Canary cannot
// order the sale.
func cashSweepResolveRedemption(ctx context.Context, src cashSweepBillSource, cp *cashSweepCurrencyPlan, now time.Time) {
	h := cp.holding
	ccy := cp.status.Currency
	held := int(math.Floor(h.Row.Quantity + 1e-9))
	cp.units = cp.quantity
	var line *ibkrlib.BondContractDetails
	if src != nil {
		if lines, err := src.held(ctx, h.Row.ConID, ccy, bondline.HeldSecTypes(h.Row.SecType, h.Instrument)); err == nil {
			if l, _, err := bondline.Pick(lines, ccy, h.Row.ConID); err == nil {
				terms := rpc.OrderBondTerms{Maturity: h.Maturity.Format(time.DateOnly), CUSIP: h.Bond.CUSIP, ISIN: h.Bond.ISIN}
				if h.Bond.ResolutionSource == cashSweepResolutionRequestBound {
					terms.Instrument, terms.MaturitySource = h.Instrument, h.Bond.MaturitySource
					if issuerSrc, ok := src.(germanBillSource); ok {
						if err := cashSweepCheckGermanPreview(ctx, issuerSrc, lines, l, terms, now); err == nil {
							line = &l
						}
					}
				} else if err := cashSweepCheckReviewedMaturity(src, lines, l, terms, now); err == nil {
					line = &l
				}
			}
		}
	}
	cp.session = bondline.SessionOf(line, h.Instrument, now)
	if line == nil {
		cp.blockers = append(cp.blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBillRules,
			Message: "the held bill's contract details cannot be read now, so the sale cannot be put on its size and price grid",
			Action:  "Refresh once the gateway answers; the row then sizes the sale."})
		return
	}
	rules, err := ibkrlib.BondOrderRulesFrom(*line)
	if err != nil {
		cp.blockers = append(cp.blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBillRules,
			Message: "the held bill's contract details carry no minimum size or minimum tick (" + err.Error() + "), so the sale cannot be sized",
			Action:  "Sell by hand if cash must be raised; the row sizes the sale once the details carry the rules."})
		return
	}
	cp.rules = &rules
	units, reason := cashSweepRedeemUnits(cp.quantity, min(held, max(cp.capUnits, 1)), rules)
	if units == 0 {
		cp.blockers = append(cp.blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBelowMinimum, Message: reason,
			Action: "Sell by hand if cash must be raised; Canary sends only orders on the bill's size grid."})
		return
	}
	cp.units = units
}

// cashSweepResolveCurrency chooses the bill one currency buys: it lists the
// candidates, confirms the nearest rungs by contract details and a quote, and
// takes the one that earns most over the cash. Every way that ends without a
// bill leaves the currency without a side and says why.
func cashSweepResolveCurrency(ctx context.Context, src cashSweepBillSource, cfg policyfiles.SweepCurrency, cp *cashSweepCurrencyPlan, feeRates map[string]float64, now time.Time) {
	st := &cp.status
	ccy := st.Currency
	fail := func(state, reason string, evidence []string) {
		cp.side, cp.bill = "", nil
		st.State, st.Reason, st.Evidence, st.Bill = state, reason, evidence, nil
	}
	if src == nil {
		fail(rpc.CashSweepStateInstrumentUnresolved, "no gateway is attached, so no bill can be resolved or quoted", nil)
		return
	}
	window := fmt.Sprintf("%d–%d days", cfg.MinMaturityDays, cfg.MaxMaturityDays)
	var candidates []cashSweepBillCandidate
	var evidence []string
	var state, reason string
	if ccy == "USD" {
		candidates, state, reason = cashSweepTreasuryCandidates(src, cfg, window, now)
	} else {
		candidates, evidence, state, reason = cashSweepListedCandidates(ctx, src, cfg, ccy, window, now)
	}
	if state != "" {
		fail(state, reason, evidence)
		return
	}
	slices.SortFunc(candidates, func(a, b cashSweepBillCandidate) int {
		return cmp.Or(cmp.Compare(cashSweepAbs(a.days-cp.targetDays), cashSweepAbs(b.days-cp.targetDays)), cmp.Compare(a.days, b.days), strings.Compare(a.id, b.id))
	})
	var picks []cashSweepPick
	for _, cand := range candidates[:min(len(candidates), cashSweepMaxBillAttempts)] {
		pick, why := cashSweepConfirmBill(ctx, src, cand, cp, feeRates, now)
		if why != "" {
			evidence = append(evidence, why)
			continue
		}
		picks = append(picks, pick)
	}
	if len(picks) == 0 {
		if len(evidence) > 0 && strings.Contains(evidence[len(evidence)-1], "buys less than") {
			cp.side = ""
			st.State, st.Reason, st.Evidence = rpc.CashSweepStateHold, st.Reason+"; "+evidence[len(evidence)-1]+", so nothing is swept", evidence
			return
		}
		fail(rpc.CashSweepStateInstrumentUnresolved, fmt.Sprintf("no %s bill maturing within %s was confirmed by contract details and a quote", ccy, window), evidence)
		return
	}
	// The bill that earns most over the cash it replaces, after the entry
	// spread, the fee and the interest forgone; the rung only breaks ties
	// (picks are in rung order). None above zero: the currency holds and no
	// row is listed. With
	// no cash rate the estimate is unavailable and the rung order stands.
	best := cashSweepBestPick(picks)
	if best.gainKnown && best.gain <= 0 {
		cp.side = ""
		st.State = rpc.CashSweepStateHold
		st.Reason += fmt.Sprintf("; no listed bill maturing within %s earns more than the cash: the best, %s maturing %s, earns about %.2f %s against it after %s, so the cash stays cash",
			window, cashSweepBillName(best.bill), best.bill.Maturity, best.gain, cp.sizing.BaseCurrency, cashSweepFeeWords(best.feeKnown))
		return
	}
	bill, conv := best.bill, bondline.ConventionOf(best.bill.Instrument)
	st.Evidence = nil
	st.Bill = rpc.CloneCashSweepBill(&bill)
	st.Reason += fmt.Sprintf("; the bill is %s maturing %s (%d days), quoted %s per 100 of face", cashSweepBillName(bill), bill.Maturity, bill.DaysToMaturity, formatBillPrice(bill.Price))
	if best.gainKnown {
		st.Reason += fmt.Sprintf(", the best of %d listed bills: about %.2f %s more than the cash after %s", len(picks), best.gain, cp.sizing.BaseCurrency, cashSweepFeeWords(best.feeKnown))
	}
	cp.bill, cp.rules, cp.units, cp.session = &bill, &best.rules, best.units, rpc.CloneBondSession(bill.Session)
	st.Reason += fmt.Sprintf("; the order is %d × %s (%s of face)", best.units, conv.QuantityUnit, formatBudgetMoney(float64(best.units)*conv.FacePerUnit, ccy))
}

// cashSweepTreasuryCandidates are the issued bills on TreasuryDirect's list
// that mature within the window. Without a current list, or a bill on it, it
// returns the state and the reason instead.
func cashSweepTreasuryCandidates(src cashSweepBillSource, cfg policyfiles.SweepCurrency, window string, now time.Time) (candidates []cashSweepBillCandidate, state, why string) {
	today := bondline.Day(now)
	bills, fetchedAt, reason := src.usBills(now)
	if reason != "" {
		return nil, rpc.CashSweepStateUniverseUnavailable, reason + "; USD bills are chosen from that list"
	}
	if fetchedAt.IsZero() || fetchedAt.After(now) || now.Sub(fetchedAt) > bondsource.ReceiptMaxAge {
		return nil, rpc.CashSweepStateUniverseUnavailable, "TreasuryDirect's bill list has no current, dated receipt; USD bills are chosen only from that list"
	}
	for _, bill := range bills {
		issue, okIssue := bondsource.TreasuryDirectDate(bill.IssueDate)
		maturity, okMaturity := bondsource.TreasuryDirectDate(bill.MaturityDate)
		if !okIssue || !okMaturity || issue.After(today) || !ibkrlib.ValidCUSIP(bill.CUSIP) || !bondline.IsUSTreasuryBillCUSIP(bill.CUSIP) {
			continue
		}
		if days := bondline.DaysLeft(today, maturity); days >= cfg.MinMaturityDays && days <= cfg.MaxMaturityDays {
			candidates = append(candidates, cashSweepBillCandidate{idType: ibkrlib.BondIdentifierCUSIP, id: bill.CUSIP,
				instrument: policyfiles.SweepUSTBill, source: rpc.CashSweepBillSourceTreasuryDirect, maturity: maturity, days: days, publicFetchedAt: fetchedAt})
		}
	}
	if len(candidates) == 0 {
		return nil, rpc.CashSweepStateInstrumentUnresolved, fmt.Sprintf("none of the %d bills in TreasuryDirect's list (read %s) is issued and matures within %s",
			len(bills), fetchedAt.UTC().Format(time.RFC3339), window)
	}
	return candidates, "", ""
}

// cashSweepListedCandidates are the bills the policy file lists for a currency
// that the broker resolves to an instrument declared for it, maturing within
// the window. Each listed bill passed over is explained in the evidence; with
// none left it returns the state and the reason.
func cashSweepListedCandidates(ctx context.Context, src cashSweepBillSource, cfg policyfiles.SweepCurrency, ccy, window string, now time.Time) (candidates []cashSweepBillCandidate, evidence []string, state, why string) {
	today := bondline.Day(now)
	if len(cfg.ISINs) == 0 {
		return nil, nil, rpc.CashSweepStateUniverseUnavailable, fmt.Sprintf("no isins are listed in [cash.sweep.currency.%s]; list the %s bills the sweep may buy", ccy, ccy)
	}
	plannable := policyfiles.SweepPlannable(cfg)
	for _, isin := range cfg.ISINs {
		instrument := policyfiles.SweepISINCountryInstrument[isin[:min(2, len(isin))]]
		if !slices.Contains(plannable, instrument) {
			evidence = append(evidence, fmt.Sprintf("%s: not an instrument declared for %s", isin, ccy))
			continue
		}
		lines, err := src.lines(ctx, ibkrlib.BondIdentifierISIN, isin, ccy, bondline.InstrumentSecTypes(instrument))
		if err != nil {
			evidence = append(evidence, fmt.Sprintf("%s: contract details %s", isin, bondline.LookupReason(err)))
			continue
		}
		line, _, err := bondline.Pick(lines, ccy, 0)
		if err != nil {
			evidence = append(evidence, fmt.Sprintf("%s: %v", isin, err))
			continue
		}
		if instrument == policyfiles.SweepDEBubill {
			if issuerSrc, ok := src.(germanBillSource); ok {
				candidate, err := cashSweepGermanCandidate(ctx, issuerSrc, lines, line, isin, now)
				if err != nil {
					evidence = append(evidence, fmt.Sprintf("%s: %v", isin, err))
					continue
				}
				if candidate.days >= cfg.MinMaturityDays && candidate.days <= cfg.MaxMaturityDays {
					candidates = append(candidates, candidate)
				}
				continue
			}
		}
		maturity, ok := line.MaturityDate()
		if !ok {
			evidence = append(evidence, fmt.Sprintf("%s: the contract carries no maturity", isin))
			continue
		}
		days := bondline.DaysLeft(today, maturity)
		if days < cfg.MinMaturityDays || days > cfg.MaxMaturityDays {
			evidence = append(evidence, fmt.Sprintf("%s: matures %s (%d days), outside %s", isin, maturity.Format(time.DateOnly), days, window))
			continue
		}
		candidates = append(candidates, cashSweepBillCandidate{idType: ibkrlib.BondIdentifierISIN, id: isin, instrument: instrument,
			source: rpc.CashSweepBillSourcePolicyISINs, maturity: maturity, days: days, line: &line})
	}
	if len(candidates) == 0 {
		return nil, evidence, rpc.CashSweepStateInstrumentUnresolved, fmt.Sprintf("none of the %d listed %s isins resolves to a bill maturing within %s", len(cfg.ISINs), ccy, window)
	}
	return candidates, evidence, "", ""
}

// cashSweepConfirmBill confirms a candidate by its contract details and a
// quote and sizes the order. A candidate that fails any of them returns why
// instead of a pick.
func cashSweepConfirmBill(ctx context.Context, src cashSweepBillSource, cand cashSweepBillCandidate, cp *cashSweepCurrencyPlan, feeRates map[string]float64, now time.Time) (pick cashSweepPick, why string) {
	ccy := cp.status.Currency
	line := cand.line
	if line == nil {
		resolved, maturitySource, why := cashSweepResolveUSBill(ctx, src, cand, ccy, now)
		if why != "" {
			return cashSweepPick{}, why
		}
		cand.maturitySource = maturitySource
		line = &resolved
	}
	rules, err := ibkrlib.BondOrderRulesFrom(*line)
	if err != nil {
		return cashSweepPick{}, fmt.Sprintf("%s: %v, so no order can be sized", cand.id, err)
	}
	q, err := src.quote(ctx, *line)
	if err != nil {
		return cashSweepPick{}, fmt.Sprintf("%s: quote %s", cand.id, bondline.LookupReason(err))
	}
	if !q.HasPrice() {
		return cashSweepPick{}, fmt.Sprintf("%s: the quote carried no price (%s)", cand.id, q.StaleReason)
	}
	bill := cashSweepBillFrom(cand, *line, q, now)
	conv := bondline.ConventionOf(bill.Instrument)
	units, reason := cashSweepInvestUnits(cp.orderAmount, conv, rules, *bill.Price, ccy)
	if units == 0 {
		return cashSweepPick{}, fmt.Sprintf("%s: %s", cand.id, reason)
	}
	pick = cashSweepPick{bill: bill, rules: rules, units: units}
	pick.gain, pick.feeKnown, pick.gainKnown = cashSweepPlanGain(cp, bill, units, conv, feeRates)
	return pick, ""
}

// cashSweepResolveUSBill reads the broker's line for a listed bill and checks
// its maturity against TreasuryDirect's, returning where the maturity was
// confirmed.
func cashSweepResolveUSBill(ctx context.Context, src cashSweepBillSource, cand cashSweepBillCandidate, ccy string, now time.Time) (line ibkrlib.BondContractDetails, maturitySource, why string) {
	lines, err := src.lines(ctx, cand.idType, cand.id, ccy, bondline.InstrumentSecTypes(cand.instrument))
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: contract details %s", cand.id, bondline.LookupReason(err))
	}
	resolved, _, err := bondline.Pick(lines, ccy, 0)
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: %v", cand.id, err)
	}
	maturitySource, err = cashSweepUSBillMaturity(cand, resolved, now)
	if err == nil {
		// Deduplication must not hide contradictory observations of the
		// same broker contract. Check every sibling before selecting it.
		for _, sibling := range lines {
			if sibling.ConID != resolved.ConID {
				continue
			}
			var source string
			source, err = cashSweepUSBillMaturity(cand, sibling, now)
			if err != nil {
				break
			}
			if source == rpc.CashSweepMaturitySourceBrokerTreasuryDirect {
				maturitySource = source
			}
		}
	}
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: %v", cand.id, err)
	}
	return resolved, maturitySource, ""
}

// cashSweepBestPick is the pick that earns most over the cash it replaces; the
// rung order decides ties, and everything when the first gain is unknown.
func cashSweepBestPick(picks []cashSweepPick) cashSweepPick {
	best := picks[0]
	if best.gainKnown {
		for _, p := range picks[1:] {
			if p.gainKnown && p.gain > best.gain+cashSweepMoneyEpsilon {
				best = p
			}
		}
	}
	return best
}

// cashSweepPick is one confirmed, quoted and sized bill a currency may buy.
type cashSweepPick struct {
	bill                rpc.TradeProposalCashSweepBill
	rules               ibkrlib.BondOrderRules
	units               int
	gain                float64
	feeKnown, gainKnown bool
}

// cashSweepPlanGain is a pick's conservative benefit over the cash it
// replaces, in base, at its ask, with the fee the last accepted WhatIf of the
// instrument implies (none known: no fee, which the preview's floor then
// catches). gainKnown is false without a usable cash rate or maturity.
func cashSweepPlanGain(cp *cashSweepCurrencyPlan, bill rpc.TradeProposalCashSweepBill, units int, conv bondline.Convention, feeRates map[string]float64) (float64, bool, bool) {
	ccy := cp.status.Currency
	rate, _ := policyfiles.UsableCashRate(cashInterestCreditSide(cp.interest, ccy), ccy)
	if rate == nil || bill.Price == nil || !positiveFinite(*bill.Price) || bill.DaysToMaturity <= 0 || !positiveFinite(cp.rate) || cp.sizing == nil {
		return 0, false, false
	}
	face := float64(units) * conv.FacePerUnit
	feeRate, feeKnown := feeRates[cashSweepBillUnitKey(ccy, bill.Instrument)]
	gain, ok := risk.CashSweepIncrementalGain(face, face**bill.Price/100, feeRate*face, *rate, float64(bill.DaysToMaturity), cp.rate)
	return gain, feeKnown, ok
}

func cashSweepFeeWords(known bool) string {
	if known {
		return "the broker fee, the entry spread and the interest forgone"
	}
	return "the entry spread and the interest forgone (no broker fee known yet)"
}

// cashSweepUSBillMaturity permits an omitted broker date only for the exact
// issued Treasury bill selected from the fresh public list. The public date
// never becomes a broker observation; contradictory broker fields still refuse.
func cashSweepUSBillMaturity(cand cashSweepBillCandidate, line ibkrlib.BondContractDetails, now time.Time) (string, error) {
	if cand.source != rpc.CashSweepBillSourceTreasuryDirect || cand.instrument != policyfiles.SweepUSTBill ||
		!ibkrlib.ValidCUSIP(cand.id) || !bondline.IsUSTreasuryBillCUSIP(cand.id) || line.CUSIP() != cand.id ||
		!strings.EqualFold(strings.TrimSpace(line.SecType), ibkrlib.SecTypeBill) || normCcy(line.Currency) != "USD" || line.Coupon != 0 {
		return "", fmt.Errorf("the broker did not confirm the exact USD Treasury BILL CUSIP without a contradictory coupon")
	}
	// CUSIP() chooses one identifier channel; a conflicting valid channel
	// must not disappear behind that precedence. Symbol remains display text.
	for _, raw := range []string{line.CUSIPField, line.SecIDs[ibkrlib.BondIdentifierCUSIP], line.SecIDs[ibkrlib.BondIdentifierISIN]} {
		id := strings.ToUpper(strings.TrimSpace(raw))
		if ibkrlib.ValidCUSIP(id) && id != cand.id ||
			ibkrlib.ValidISIN(id) && strings.HasPrefix(id, "US") && id[2:11] != cand.id {
			return "", fmt.Errorf("the broker's identifier channels contradict the exact Treasury CUSIP")
		}
	}
	if strings.TrimSpace(line.IssueDate) != "" {
		issue, ok := line.IssueDateValue()
		// Reopenings may have a different issue date from the earliest public
		// auction. It must still be issued by today and precede this maturity.
		if !ok || issue.After(bondline.Day(now)) || !issue.Before(cand.maturity) {
			return "", fmt.Errorf("the broker's issue date %q contradicts an issued bill maturing %s", line.IssueDate, cand.maturity.Format(time.DateOnly))
		}
	}
	if maturity, ok := line.MaturityDate(); ok {
		if !maturity.Equal(cand.maturity) {
			return "", fmt.Errorf("the broker's maturity %s differs from the list's %s", line.Maturity, cand.maturity.Format(time.DateOnly))
		}
		return rpc.CashSweepMaturitySourceBrokerTreasuryDirect, nil
	}
	if strings.TrimSpace(line.Maturity) != "" {
		return "", fmt.Errorf("the broker's maturity %q cannot be checked against the list's %s", line.Maturity, cand.maturity.Format(time.DateOnly))
	}
	return rpc.CashSweepMaturitySourceTreasuryDirect, nil
}

// cashSweepBillFrom is the resolved bill a row names.
func cashSweepBillFrom(cand cashSweepBillCandidate, line ibkrlib.BondContractDetails, q rpc.BondQuote, now time.Time) rpc.TradeProposalCashSweepBill {
	conv := bondline.ConventionOf(cand.instrument)
	bill := rpc.TradeProposalCashSweepBill{ResolutionSource: cand.resolutionSource, Instrument: cand.instrument, Source: cand.source, ConID: line.ConID, SecType: ibkrlib.BillOrBondSecType(line.SecType), Symbol: line.Symbol,
		ISIN: line.ISIN(), CUSIP: line.CUSIP(), Maturity: cand.maturity.Format(time.DateOnly), DaysToMaturity: cand.days,
		MaturitySource: nonEmptyString(cand.maturitySource, rpc.CashSweepMaturitySourceBroker), MaturitySourceAsOf: cand.publicFetchedAt.UTC(),
		Quote: rpc.CloneBondQuote(&q), QuoteFresh: q.Fresh, QuantityUnit: conv.QuantityUnit, PriceConvention: conv.PriceConvention}
	switch cand.idType {
	case ibkrlib.BondIdentifierISIN:
		bill.ISIN = cand.id
	case ibkrlib.BondIdentifierCUSIP:
		bill.CUSIP = cand.id
	}
	if line.Complete {
		bill.MinSize, bill.SizeIncrement = ibkrpoll.Positive(line.MinSize), ibkrpoll.Positive(line.SizeIncrement)
	}
	bill.MinTick = ibkrpoll.Positive(line.MinTick)
	bill.Session = bondline.SessionOf(&line, cand.instrument, now)
	for _, p := range []struct {
		name string
		v    *float64
	}{{"ask", q.Ask}, {"last", q.Last}, {"bid", q.Bid}, {"close", q.Close}} {
		if p.v != nil {
			bill.Price, bill.PriceSource = new(*p.v), p.name
			break
		}
	}
	return bill
}

func cashSweepBillMaturityDetail(b rpc.TradeProposalCashSweepBill) string {
	switch b.MaturitySource {
	case rpc.CashSweepMaturitySourceGermanIssuer:
		return fmt.Sprintf("maturity from the German Finance Agency (read %s); issuer ISIN/currency bound to the exact resolution request, not reported by the broker", b.MaturitySourceAsOf.UTC().Format(time.RFC3339))
	case rpc.CashSweepMaturitySourceTreasuryDirect:
		return fmt.Sprintf("maturity from TreasuryDirect (read %s); the broker omitted its maturity", b.MaturitySourceAsOf.UTC().Format(time.RFC3339))
	case rpc.CashSweepMaturitySourceBrokerTreasuryDirect:
		return fmt.Sprintf("maturity matched by broker and TreasuryDirect (read %s)", b.MaturitySourceAsOf.UTC().Format(time.RFC3339))
	default:
		return "maturity from broker contract details"
	}
}

// cashSweepBillName names a bill by the identifier it was chosen by.
func cashSweepBillName(b rpc.TradeProposalCashSweepBill) string {
	if b.Source == rpc.CashSweepBillSourceTreasuryDirect && b.CUSIP != "" {
		return "CUSIP " + b.CUSIP
	}
	if b.ISIN != "" {
		return "ISIN " + b.ISIN
	}
	return "CUSIP " + b.CUSIP
}

func formatBillPrice(v *float64) string {
	if v == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.4f", *v)
}
