// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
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

// BillSource is what bill selection reads: the daemon's list, directory and
// quotes, or one broker session.
type BillSource interface {
	// USBills is TreasuryDirect's outstanding list, when it can be served.
	USBills(now time.Time) ([]bondsource.USBill, time.Time, string)
	// Lines are the broker's lines for an identifier in a currency, asked as
	// secTypes in order (BILL, BOND).
	Lines(ctx context.Context, idType, id, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error)
	// Quote reads one quote for a line.
	Quote(ctx context.Context, line ibkrlib.BondContractDetails) (rpc.BondQuote, error)
	// Held are the broker's lines for a held contract id, asked as secTypes.
	Held(ctx context.Context, conID int, ccy string, secTypes []string) ([]ibkrlib.BondContractDetails, error)
}

// ResolveBudget bounds bill selection per refresh, so a slow
// gateway cannot stall the proposal cycle; lookups keep running detached and
// the next cycle finds them.
const ResolveBudget = 10 * time.Second

// maxBillAttempts bounds how many candidates one currency confirms
// and quotes per cycle, nearest the rung first; the best net of those is
// bought.
const maxBillAttempts = 6

// BillCandidate is one bill a currency could buy.
type BillCandidate struct {
	idType, ID, instrument, source string
	Maturity                       time.Time
	Days                           int
	MaturitySource                 string
	PublicFetchedAt                time.Time
	ResolutionSource               string
	// line is set when the candidate was found by resolving it (an owner's
	// ISIN); a TreasuryDirect bill is resolved when it is tried.
	line *ibkrlib.BondContractDetails
}

// ResolveBills names the bill every invest currency buys, or turns
// the currency into universe_unavailable or instrument_unresolved. It keeps
// plan.status.Currencies in step with plan.currencies.
func ResolveBills(ctx context.Context, src BillSource, bucket *policyfiles.CashSweep, plan *Plan, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, ResolveBudget)
	defer cancel()
	for i := range plan.Currencies {
		cp := &plan.Currencies[i]
		switch {
		case cp.Side == rpc.CashSweepSideInvest && policyfiles.SweepIsBill(cp.Instrument):
			resolveCurrency(ctx, src, bucket.ForCurrency(cp.Status.Currency), cp, plan.FeeRates, now)
		case cp.Side == rpc.CashSweepSideInvest:
			// The declared ETF is matched by contract id, which Canary does not
			// resolve: there is nothing it could order, so there is no row.
			cp.Side = ""
			cp.Status.State = rpc.CashSweepStateInstrumentUnresolved
			cp.Status.Reason = "the declared ETF is matched by contract id, which Canary does not resolve yet; no ETF order is proposed and the cash stays cash"
		case cp.Side == rpc.CashSweepSideRedeem && cp.Holding != nil && policyfiles.SweepIsBill(cp.Holding.Instrument):
			resolveRedemption(ctx, src, cp, now)
		}
		if i < len(plan.Status.Currencies) && plan.Status.Currencies[i].Currency == cp.Status.Currency {
			plan.Status.Currencies[i] = cp.Status
		}
	}
}

// sameHeldBill reports whether the broker's line is still the bill the holding
// was classified as, so its size grid may size the sale. It decides nothing
// about an order: the preview compares the line with the reviewed terms itself.
func sameHeldBill(ctx context.Context, src BillSource, h *Holding, lines []ibkrlib.BondContractDetails, line ibkrlib.BondContractDetails, now time.Time) bool {
	held := h.Maturity.Format(time.DateOnly)
	if h.Bond.ResolutionSource == ResolutionRequestBound {
		issuerSrc, ok := src.(GermanBillSource)
		if !ok {
			return false
		}
		bill, err := GermanCandidate(ctx, issuerSrc, lines, line, h.Bond.ISIN, now)
		return err == nil && bill.Maturity.Format(time.DateOnly) == held &&
			h.Instrument == policyfiles.SweepDEBubill && h.Bond.MaturitySource == rpc.CashSweepMaturitySourceGermanIssuer
	}
	if h.Bond.CUSIP != "" && h.Bond.CUSIP != line.CUSIP() || h.Bond.ISIN != "" && h.Bond.ISIN != line.ISIN() {
		return false
	}
	date, _, _, err := HeldMaturity(src, lines, line, now)
	return err == nil && date == held
}

// resolveRedemption reads the held bill's line by contract id for
// its order grid and session and puts the sale on the grid. A line without
// the rules, or a sale the grid refuses, keeps the row and blocks it: the
// shortfall below keep_cash is news the owner needs even when Canary cannot
// order the sale.
func resolveRedemption(ctx context.Context, src BillSource, cp *CurrencyPlan, now time.Time) {
	h := cp.Holding
	ccy := cp.Status.Currency
	held := int(math.Floor(h.Row.Quantity + 1e-9))
	cp.Units = cp.Quantity
	var line *ibkrlib.BondContractDetails
	if src != nil {
		if lines, err := src.Held(ctx, h.Row.ConID, ccy, bondline.HeldSecTypes(h.Row.SecType, h.Instrument)); err == nil {
			if l, _, err := bondline.Pick(lines, ccy, h.Row.ConID); err == nil {
				if sameHeldBill(ctx, src, h, lines, l, now) {
					line = &l
				}
			}
		}
	}
	cp.Session = bondline.SessionOf(line, h.Instrument, now)
	if line == nil {
		cp.Blockers = append(cp.Blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBillRules,
			Message: "the held bill's contract details cannot be read now, so the sale cannot be put on its size and price grid",
			Action:  "Refresh once the gateway answers; the row then sizes the sale."})
		return
	}
	rules, err := ibkrlib.BondOrderRulesFrom(*line)
	if err != nil {
		cp.Blockers = append(cp.Blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBillRules,
			Message: "the held bill's contract details carry no minimum size or minimum tick (" + err.Error() + "), so the sale cannot be sized",
			Action:  "Sell by hand if cash must be raised; the row sizes the sale once the details carry the rules."})
		return
	}
	cp.Rules = &rules
	units, reason := redeemUnits(cp.Quantity, min(held, max(cp.CapUnits, 1)), rules)
	if units == 0 {
		cp.Blockers = append(cp.Blockers, rpc.TradingBlocker{Code: rpc.CashSweepBlockerBelowMinimum, Message: reason,
			Action: "Sell by hand if cash must be raised; Canary sends only orders on the bill's size grid."})
		return
	}
	cp.Units = units
}

// resolveCurrency chooses the bill one currency buys: it lists the
// candidates, confirms the nearest rungs by contract details and a quote, and
// takes the one that earns most over the cash. Every way that ends without a
// bill leaves the currency without a side and says why.
func resolveCurrency(ctx context.Context, src BillSource, cfg policyfiles.SweepCurrency, cp *CurrencyPlan, feeRates map[string]float64, now time.Time) {
	st := &cp.Status
	ccy := st.Currency
	fail := func(state, reason string, evidence []string) {
		cp.Side, cp.Bill = "", nil
		st.State, st.Reason, st.Evidence, st.Bill = state, reason, evidence, nil
	}
	if src == nil {
		fail(rpc.CashSweepStateInstrumentUnresolved, "no gateway is attached, so no bill can be resolved or quoted", nil)
		return
	}
	window := fmt.Sprintf("%d–%d days", cfg.MinMaturityDays, cfg.MaxMaturityDays)
	var candidates []BillCandidate
	var evidence []string
	var state, reason string
	if ccy == "USD" {
		candidates, state, reason = treasuryCandidates(src, cfg, window, now)
	} else {
		candidates, evidence, state, reason = listedCandidates(ctx, src, cfg, ccy, window, now)
	}
	if state != "" {
		fail(state, reason, evidence)
		return
	}
	slices.SortFunc(candidates, func(a, b BillCandidate) int {
		return cmp.Or(cmp.Compare(absInt(a.Days-cp.TargetDays), absInt(b.Days-cp.TargetDays)), cmp.Compare(a.Days, b.Days), strings.Compare(a.ID, b.ID))
	})
	var picks []billPick
	for _, cand := range candidates[:min(len(candidates), maxBillAttempts)] {
		pick, why := confirmBill(ctx, src, cand, cp, feeRates, now)
		if why != "" {
			evidence = append(evidence, why)
			continue
		}
		picks = append(picks, pick)
	}
	if len(picks) == 0 {
		if len(evidence) > 0 && strings.Contains(evidence[len(evidence)-1], "buys less than") {
			cp.Side = ""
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
	best := bestPick(picks)
	if best.gainKnown && best.gain <= 0 {
		cp.Side = ""
		st.State = rpc.CashSweepStateHold
		st.Reason += fmt.Sprintf("; no listed bill maturing within %s earns more than the cash: the best, %s maturing %s, earns about %.2f %s against it after %s, so the cash stays cash",
			window, BillName(best.bill), best.bill.Maturity, best.gain, cp.Sizing.BaseCurrency, feeWords(best.feeKnown))
		return
	}
	bill, conv := best.bill, bondline.ConventionOf(best.bill.Instrument)
	st.Evidence = nil
	st.Bill = rpc.CloneCashSweepBill(&bill)
	st.Reason += fmt.Sprintf("; the bill is %s maturing %s (%d days), quoted %s per 100 of face", BillName(bill), bill.Maturity, bill.DaysToMaturity, FormatBillPrice(bill.Price))
	if best.gainKnown {
		st.Reason += fmt.Sprintf(", the best of %d listed bills: about %.2f %s more than the cash after %s", len(picks), best.gain, cp.Sizing.BaseCurrency, feeWords(best.feeKnown))
	}
	cp.Bill, cp.Rules, cp.Units, cp.Session = &bill, &best.rules, best.units, rpc.CloneBondSession(bill.Session)
	st.Reason += fmt.Sprintf("; the order is %d × %s (%s of face)", best.units, conv.QuantityUnit, money(float64(best.units)*conv.FacePerUnit, ccy))
}

// treasuryCandidates are the issued bills on TreasuryDirect's list
// that mature within the window. Without a current list, or a bill on it, it
// returns the state and the reason instead.
func treasuryCandidates(src BillSource, cfg policyfiles.SweepCurrency, window string, now time.Time) (candidates []BillCandidate, state, why string) {
	today := marketcal.UTCDay(now)
	bills, fetchedAt, reason := src.USBills(now)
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
		if days := marketcal.DaysUntil(today, maturity); days >= cfg.MinMaturityDays && days <= cfg.MaxMaturityDays {
			candidates = append(candidates, BillCandidate{idType: ibkrlib.BondIdentifierCUSIP, ID: bill.CUSIP,
				instrument: policyfiles.SweepUSTBill, source: rpc.CashSweepBillSourceTreasuryDirect, Maturity: maturity, Days: days, PublicFetchedAt: fetchedAt})
		}
	}
	if len(candidates) == 0 {
		return nil, rpc.CashSweepStateInstrumentUnresolved, fmt.Sprintf("none of the %d bills in TreasuryDirect's list (read %s) is issued and matures within %s",
			len(bills), fetchedAt.UTC().Format(time.RFC3339), window)
	}
	return candidates, "", ""
}

// listedCandidates are the bills the policy file lists for a currency
// that the broker resolves to an instrument declared for it, maturing within
// the window. Each listed bill passed over is explained in the evidence; with
// none left it returns the state and the reason.
func listedCandidates(ctx context.Context, src BillSource, cfg policyfiles.SweepCurrency, ccy, window string, now time.Time) (candidates []BillCandidate, evidence []string, state, why string) {
	today := marketcal.UTCDay(now)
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
		lines, err := src.Lines(ctx, ibkrlib.BondIdentifierISIN, isin, ccy, bondline.InstrumentSecTypes(instrument))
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
			if issuerSrc, ok := src.(GermanBillSource); ok {
				candidate, err := GermanCandidate(ctx, issuerSrc, lines, line, isin, now)
				if err != nil {
					evidence = append(evidence, fmt.Sprintf("%s: %v", isin, err))
					continue
				}
				if candidate.Days >= cfg.MinMaturityDays && candidate.Days <= cfg.MaxMaturityDays {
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
		days := marketcal.DaysUntil(today, maturity)
		if days < cfg.MinMaturityDays || days > cfg.MaxMaturityDays {
			evidence = append(evidence, fmt.Sprintf("%s: matures %s (%d days), outside %s", isin, maturity.Format(time.DateOnly), days, window))
			continue
		}
		candidates = append(candidates, BillCandidate{idType: ibkrlib.BondIdentifierISIN, ID: isin, instrument: instrument,
			source: rpc.CashSweepBillSourcePolicyISINs, Maturity: maturity, Days: days, line: &line})
	}
	if len(candidates) == 0 {
		return nil, evidence, rpc.CashSweepStateInstrumentUnresolved, fmt.Sprintf("none of the %d listed %s isins resolves to a bill maturing within %s", len(cfg.ISINs), ccy, window)
	}
	return candidates, evidence, "", ""
}

// confirmBill confirms a candidate by its contract details and a
// quote and sizes the order. A candidate that fails any of them returns why
// instead of a pick.
func confirmBill(ctx context.Context, src BillSource, cand BillCandidate, cp *CurrencyPlan, feeRates map[string]float64, now time.Time) (pick billPick, why string) {
	ccy := cp.Status.Currency
	line := cand.line
	if line == nil {
		resolved, maturitySource, why := resolveUSBill(ctx, src, cand, ccy, now)
		if why != "" {
			return billPick{}, why
		}
		cand.MaturitySource = maturitySource
		line = &resolved
	}
	rules, err := ibkrlib.BondOrderRulesFrom(*line)
	if err != nil {
		return billPick{}, fmt.Sprintf("%s: %v, so no order can be sized", cand.ID, err)
	}
	q, err := src.Quote(ctx, *line)
	if err != nil {
		return billPick{}, fmt.Sprintf("%s: quote %s", cand.ID, bondline.LookupReason(err))
	}
	if !q.HasPrice() {
		return billPick{}, fmt.Sprintf("%s: the quote carried no price (%s)", cand.ID, q.StaleReason)
	}
	bill := billFrom(cand, *line, q, now)
	conv := bondline.ConventionOf(bill.Instrument)
	units, reason := investUnits(cp.OrderAmount, conv, rules, *bill.Price, ccy)
	if units == 0 {
		return billPick{}, fmt.Sprintf("%s: %s", cand.ID, reason)
	}
	pick = billPick{bill: bill, rules: rules, units: units}
	pick.gain, pick.feeKnown, pick.gainKnown = planGain(cp, bill, units, conv, feeRates)
	return pick, ""
}

// resolveUSBill reads the broker's line for a listed bill and checks
// its maturity against TreasuryDirect's, returning where the maturity was
// confirmed.
func resolveUSBill(ctx context.Context, src BillSource, cand BillCandidate, ccy string, now time.Time) (line ibkrlib.BondContractDetails, maturitySource, why string) {
	lines, err := src.Lines(ctx, cand.idType, cand.ID, ccy, bondline.InstrumentSecTypes(cand.instrument))
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: contract details %s", cand.ID, bondline.LookupReason(err))
	}
	resolved, _, err := bondline.Pick(lines, ccy, 0)
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: %v", cand.ID, err)
	}
	maturitySource, err = usBillMaturity(cand, resolved, now)
	if err == nil {
		// Deduplication must not hide contradictory observations of the
		// same broker contract. Check every sibling before selecting it.
		for _, sibling := range lines {
			if sibling.ConID != resolved.ConID {
				continue
			}
			var source string
			source, err = usBillMaturity(cand, sibling, now)
			if err != nil {
				break
			}
			if source == rpc.CashSweepMaturitySourceBrokerTreasuryDirect {
				maturitySource = source
			}
		}
	}
	if err != nil {
		return ibkrlib.BondContractDetails{}, "", fmt.Sprintf("%s: %v", cand.ID, err)
	}
	return resolved, maturitySource, ""
}

// bestPick is the pick that earns most over the cash it replaces; the
// rung order decides ties, and everything when the first gain is unknown.
func bestPick(picks []billPick) billPick {
	best := picks[0]
	if best.gainKnown {
		for _, p := range picks[1:] {
			if p.gainKnown && p.gain > best.gain+MoneyEpsilon {
				best = p
			}
		}
	}
	return best
}

// billPick is one confirmed, quoted and sized bill a currency may buy.
type billPick struct {
	bill                rpc.TradeProposalCashSweepBill
	rules               ibkrlib.BondOrderRules
	units               int
	gain                float64
	feeKnown, gainKnown bool
}

// planGain is a pick's conservative benefit over the cash it
// replaces, in base, at its ask, with the fee the last accepted WhatIf of the
// instrument implies (none known: no fee, which the preview's floor then
// catches). gainKnown is false without a usable cash rate or maturity.
func planGain(cp *CurrencyPlan, bill rpc.TradeProposalCashSweepBill, units int, conv bondline.Convention, feeRates map[string]float64) (float64, bool, bool) {
	ccy := cp.Status.Currency
	rate, _ := policyfiles.UsableCashRate(cashinterest.CreditSide(cp.Interest, ccy), ccy)
	if rate == nil || bill.Price == nil || !positiveFinite(*bill.Price) || bill.DaysToMaturity <= 0 || !positiveFinite(cp.Rate) || cp.Sizing == nil {
		return 0, false, false
	}
	face := float64(units) * conv.FacePerUnit
	feeRate, feeKnown := feeRates[BillUnitKey(ccy, bill.Instrument)]
	gain, ok := risk.CashSweepIncrementalGain(face, face**bill.Price/100, feeRate*face, *rate, float64(bill.DaysToMaturity), cp.Rate)
	return gain, feeKnown, ok
}

func feeWords(known bool) string {
	if known {
		return "the broker fee, the entry spread and the interest forgone"
	}
	return "the entry spread and the interest forgone (no broker fee known yet)"
}

// usBillMaturity permits an omitted broker date only for the exact
// issued Treasury bill selected from the fresh public list. The public date
// never becomes a broker observation; contradictory broker fields still refuse.
func usBillMaturity(cand BillCandidate, line ibkrlib.BondContractDetails, now time.Time) (string, error) {
	if cand.source != rpc.CashSweepBillSourceTreasuryDirect || cand.instrument != policyfiles.SweepUSTBill ||
		!ibkrlib.ValidCUSIP(cand.ID) || !bondline.IsUSTreasuryBillCUSIP(cand.ID) || line.CUSIP() != cand.ID ||
		!strings.EqualFold(strings.TrimSpace(line.SecType), ibkrlib.SecTypeBill) || wording.Code(line.Currency) != "USD" || line.Coupon != 0 {
		return "", fmt.Errorf("the broker did not confirm the exact USD Treasury BILL CUSIP without a contradictory coupon")
	}
	// CUSIP() chooses one identifier channel; a conflicting valid channel
	// must not disappear behind that precedence. Symbol remains display text.
	for _, raw := range []string{line.CUSIPField, line.SecIDs[ibkrlib.BondIdentifierCUSIP], line.SecIDs[ibkrlib.BondIdentifierISIN]} {
		id := strings.ToUpper(strings.TrimSpace(raw))
		if ibkrlib.ValidCUSIP(id) && id != cand.ID ||
			ibkrlib.ValidISIN(id) && strings.HasPrefix(id, "US") && id[2:11] != cand.ID {
			return "", fmt.Errorf("the broker's identifier channels contradict the exact Treasury CUSIP")
		}
	}
	if strings.TrimSpace(line.IssueDate) != "" {
		issue, ok := line.IssueDateValue()
		// Reopenings may have a different issue date from the earliest public
		// auction. It must still be issued by today and precede this maturity.
		if !ok || issue.After(marketcal.UTCDay(now)) || !issue.Before(cand.Maturity) {
			return "", fmt.Errorf("the broker's issue date %q contradicts an issued bill maturing %s", line.IssueDate, cand.Maturity.Format(time.DateOnly))
		}
	}
	if maturity, ok := line.MaturityDate(); ok {
		if !maturity.Equal(cand.Maturity) {
			return "", fmt.Errorf("the broker's maturity %s differs from the list's %s", line.Maturity, cand.Maturity.Format(time.DateOnly))
		}
		return rpc.CashSweepMaturitySourceBrokerTreasuryDirect, nil
	}
	if strings.TrimSpace(line.Maturity) != "" {
		return "", fmt.Errorf("the broker's maturity %q cannot be checked against the list's %s", line.Maturity, cand.Maturity.Format(time.DateOnly))
	}
	return rpc.CashSweepMaturitySourceTreasuryDirect, nil
}

// billFrom is the resolved bill a row names.
func billFrom(cand BillCandidate, line ibkrlib.BondContractDetails, q rpc.BondQuote, now time.Time) rpc.TradeProposalCashSweepBill {
	conv := bondline.ConventionOf(cand.instrument)
	bill := rpc.TradeProposalCashSweepBill{ResolutionSource: cand.ResolutionSource, Instrument: cand.instrument, Source: cand.source, ConID: line.ConID, SecType: ibkrlib.BillOrBondSecType(line.SecType), Symbol: line.Symbol,
		ISIN: line.ISIN(), CUSIP: line.CUSIP(), Maturity: cand.Maturity.Format(time.DateOnly), DaysToMaturity: cand.Days,
		MaturitySource: nonEmptyString(cand.MaturitySource, rpc.CashSweepMaturitySourceBroker), MaturitySourceAsOf: cand.PublicFetchedAt.UTC(),
		Quote: rpc.CloneBondQuote(&q), QuoteFresh: q.Fresh, QuantityUnit: conv.QuantityUnit, PriceConvention: conv.PriceConvention}
	switch cand.idType {
	case ibkrlib.BondIdentifierISIN:
		bill.ISIN = cand.ID
	case ibkrlib.BondIdentifierCUSIP:
		bill.CUSIP = cand.ID
	}
	if line.Complete {
		bill.MinSize, bill.SizeIncrement = broker.Positive(line.MinSize), broker.Positive(line.SizeIncrement)
	}
	bill.MinTick = broker.Positive(line.MinTick)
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

func BillMaturityDetail(b rpc.TradeProposalCashSweepBill) string {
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

// BillName names a bill by the identifier it was chosen by.
func BillName(b rpc.TradeProposalCashSweepBill) string {
	if b.Source == rpc.CashSweepBillSourceTreasuryDirect && b.CUSIP != "" {
		return "CUSIP " + b.CUSIP
	}
	if b.ISIN != "" {
		return "ISIN " + b.ISIN
	}
	return "CUSIP " + b.CUSIP
}

func FormatBillPrice(v *float64) string {
	if v == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.4f", *v)
}

// investUnits sizes an invest order in the bill's order unit: the
// planned cash amount at the higher of par and the quoted price, in whole
// units, rounded down onto the line's size grid. Pricing at par or above
// keeps both the face value and the cost inside the amount. Zero units come
// with the reason.
func investUnits(amount float64, conv bondline.Convention, rules ibkrlib.BondOrderRules, price float64, ccy string) (int, string) {
	if conv.FacePerUnit <= 0 || !positiveFinite(price) || rules.Validate() != nil {
		return 0, "the bill cannot be sized: its unit, price or size rules are missing"
	}
	perUnit := conv.FacePerUnit * max(price, 100) / 100
	units := int(math.Floor(amount/perUnit + 1e-9))
	if step := rules.Step(); step > 0 {
		units = units / step * step
	}
	if units < rules.Minimum() || units < 1 {
		return 0, fmt.Sprintf("%s buys less than the bill's minimum order of %d × %s (%s of face)",
			money(amount, ccy), rules.Minimum(), conv.QuantityUnit, money(float64(rules.Minimum())*conv.FacePerUnit, ccy))
	}
	return units, ""
}

// redeemUnits rounds a sale up onto the line's size grid within
// limit, the units it may sell (the position, held to max_order_notional);
// when rounding up passes the limit it rounds down instead, and a sale of
// the whole limit must itself sit on the grid. Zero units come with the
// reason.
func redeemUnits(want, limit int, rules ibkrlib.BondOrderRules) (int, string) {
	if limit < 1 {
		return 0, "no whole unit of the bill can be sold"
	}
	step := max(rules.Step(), 1)
	units := max(want, rules.Minimum(), 1)
	if units%step != 0 {
		units = (units/step + 1) * step
	}
	if units > limit {
		units = limit
		if down := limit / step * step; down >= rules.Minimum() && down > 0 {
			units = down
		}
	}
	if err := rules.CheckQuantity(units); err != nil {
		return 0, fmt.Sprintf("a sale of %d (at most %d can be sold) cannot meet the bill's size rules: %v", units, limit, err)
	}
	return units, ""
}

// Bound the selectable sale quantity to both the position/cap and the actual
// broker grid. Fee-aware preview sizing may use this capacity before review.
func SaleLimit(held, capUnits int, rules *ibkrlib.BondOrderRules) int {
	limit := min(held, capUnits)
	if rules == nil {
		return limit
	}
	quantity, _ := redeemUnits(limit, limit, *rules)
	return quantity
}
