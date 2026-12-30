// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ruleresult

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// issuerOffenderFor finds the rule 1 offender whose issuer holds sym: the
// issuer itself or one of its grouped lines.
func issuerOffenderFor(r risk.RuleRow, sym string) (risk.RuleOffender, bool) {
	for _, o := range r.Offenders {
		if o.Status != risk.RuleStatusAct && o.Status != risk.RuleStatusWatch {
			continue
		}
		if strings.EqualFold(o.Symbol, sym) || (o.Issuer != nil && slices.ContainsFunc(o.Issuer.Lines, func(line string) bool { return strings.EqualFold(line, sym) })) {
			return o, true
		}
	}
	return risk.RuleOffender{}, false
}

// draftGainsAtWorstPrice reports whether an opening order gains at the
// issuer's worst price, so it lowers rule 1's worst-case loss instead of
// adding to it: a bought put or a sold call when the worst case is a fall, a
// bought call, a sold put or bought stock when it is a rise. A bought put
// counts only when it could be credited as protection (at least
// hedge_min_days to expiry; earnings are checked by the Rulebook itself). An
// unknown worst price never exempts an order.
func draftGainsAtWorstPrice(res *rpc.RulesResult, draft rpc.OrderDraft, x *risk.IssuerExposure) bool {
	if x == nil || x.WorstMovePct == nil || *x.WorstMovePct == 0 {
		return false
	}
	fall := *x.WorstMovePct < 0
	isBuy := strings.EqualFold(draft.Action, "BUY")
	if !strings.EqualFold(draft.Contract.SecType, "OPT") {
		return !fall && isBuy
	}
	switch strings.ToUpper(strings.TrimSpace(draft.Contract.Right)) {
	case "P", "PUT":
		if fall && isBuy {
			return putOutlastsHedgeMinimum(res, draft)
		}
		return !fall && !isBuy
	case "C", "CALL":
		return fall != isBuy
	}
	return false
}

// putOutlastsHedgeMinimum reports whether a drafted put expires at least
// hedge_min_days after the Rulebook's evaluation date.
func putOutlastsHedgeMinimum(res *rpc.RulesResult, draft rpc.OrderDraft) bool {
	minDays := risk.DefaultRulebookPolicy().HedgeMinDays
	if res.Policy != nil {
		minDays = res.Policy.HedgeMinDays
	}
	expiry, err := time.Parse("20060102", strings.ReplaceAll(draft.Contract.Expiry, "-", ""))
	if err != nil {
		return false
	}
	asOf := res.AsOf
	if asOf.IsZero() {
		return false
	}
	days := int(expiry.Sub(time.Date(asOf.Year(), asOf.Month(), asOf.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24)
	return days >= minDays
}

// netExposureSide names the side rule 15 flags, from its contributors' signed
// shares of NLV; a row without one reads long, the side a buy most often adds.
func netExposureSide(r risk.RuleRow) string {
	for _, o := range r.Offenders {
		if o.Observed < 0 {
			return "short"
		}
		if o.Observed > 0 {
			return "long"
		}
	}
	return "long"
}

// draftNetExposureSide is the side an opening or adding order pushes the
// book's net exposure: a stock or call bought
// and a put sold add long, a stock or call sold and a put bought add short.
// A bill or bond never enters rule 15's measure and pushes no side. Close
// and reduce never reach here.
func draftNetExposureSide(draft rpc.OrderDraft) string {
	if ibkrlib.IsBillOrBond(draft.Contract.SecType) {
		return ""
	}
	put := strings.EqualFold(draft.Contract.SecType, "OPT") && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(draft.Contract.Right)), "P")
	if strings.EqualFold(draft.Action, "BUY") != put {
		return "long"
	}
	return "short"
}

// percentText renders a row figure for a preview sentence: "31.2%",
// "at least 31.2%" on a lower bound, "an unmeasured share" without one.
func percentText(v *float64, lowerBound bool) string {
	if v == nil {
		return "an unmeasured share"
	}
	text := bookdelta.TrimFloat(*v) + "%"
	if lowerBound {
		return "at least " + text
	}
	return text
}

func levelWord(status string) string {
	if status == risk.RuleStatusAct {
		return "act level"
	}
	return "watch level"
}

// PreviewWarnings maps currently breached rules to advisory
// DataWarnings on an order preview — only when the draft would WORSEN the
// breached metric. Reduce/close intents never warn; submit eligibility is
// never touched (advisory-only, internal-docs/design/trading-rulebook.md).
func PreviewWarnings(res *rpc.RulesResult, draft rpc.OrderDraft, position rpc.OrderPositionImpact) []rpc.DataWarning {
	if res == nil || !res.Enabled {
		return nil
	}
	var out []rpc.DataWarning
	if res.Status != "ok" {
		out = append(out, rpc.DataWarning{
			Code:     "rulebook_unavailable",
			Scope:    "rulebook",
			Severity: "warning",
			Message:  "The canonical Rulebook evaluation is unavailable or incomplete for this broker scope.",
			Impact:   "Rulebook causes may be missing from this advisory preview; submit eligibility is unaffected.",
			Action:   "Resolve the reported account, portfolio, earnings, regime, or tape input gap and preview again.",
		})
	}
	if len(res.Rules) == 0 {
		return out
	}
	switch position.Effect {
	case "close", "reduce":
		return out
	}
	if draft.Roll != nil {
		// A roll warns as the purchase of the option it moves into.
		draft.Contract = draft.Roll.Buy.Contract
	}
	sym := strings.ToUpper(draft.Contract.Symbol)
	isBuy := strings.EqualFold(draft.Action, "BUY")
	isOption := strings.EqualFold(draft.Contract.SecType, "OPT")
	rows := map[string]risk.RuleRow{}
	for _, r := range res.Rules {
		rows[r.ID] = r
	}
	breached := func(id string) (risk.RuleRow, bool) {
		r, found := rows[id]
		return r, found && (r.Status == risk.RuleStatusWatch || r.Status == risk.RuleStatusAct)
	}
	offends := func(r risk.RuleRow) bool {
		for _, o := range r.Offenders {
			if strings.EqualFold(o.Symbol, sym) {
				return true
			}
		}
		return false
	}
	warn := func(r risk.RuleRow, msg string) rpc.DataWarning {
		return rpc.DataWarning{
			Code:     "rule_" + r.ID,
			Scope:    "rulebook",
			Severity: r.Status,
			Message:  msg,
			Impact:   fmt.Sprintf("Advisory rulebook cause (rule %d, as of %s); submit eligibility is unaffected.", r.Number, res.AsOf.Format(time.RFC3339)),
			Action:   "Run `canary rules` for the full checklist.",
		}
	}
	if r, ok := breached(risk.RuleSingleNameExposure); ok {
		if o, found := issuerOffenderFor(r, sym); found && !draftGainsAtWorstPrice(res, draft, o.Issuer) {
			level, part := "watch level", ""
			if o.Status == risk.RuleStatusAct {
				level = "cap"
			}
			if !strings.EqualFold(o.Symbol, sym) {
				part = " (part of " + o.Symbol + ")"
			}
			w := warn(r, fmt.Sprintf("%s%s is already at or above its rule 1 %s on worst-case loss; this order loses more at the issuer's worst price.", sym, part, level))
			if o.Status != "" {
				w.Severity = o.Status
			}
			out = append(out, w)
		}
	}
	if r, ok := breached(risk.RuleOptionLinePremium); ok && isBuy && isOption && offends(r) {
		out = append(out, warn(r, fmt.Sprintf("%s already holds an option line over the premium cap; this adds premium.", sym)))
	}
	// Rules 3 and 15 hold the orders that work against them. Rule 3 warns a buy
	// that adds option premium; rule 15 warns an opening or adding order,
	// bought or sold, that pushes the side it flags.
	if r, ok := breached(risk.RuleCashSellOnly); ok && isBuy && isOption {
		out = append(out, warn(r, fmt.Sprintf("Option premium at risk is %s of NLV, at or above the premium budget's %s %s; this option buy adds premium.",
			percentText(r.Observed, r.ObservedIsLowerBound), percentText(r.Threshold, false), levelWord(r.Status))))
	}
	if r, ok := breached(risk.RuleNetExposure); ok && draftNetExposureSide(draft) == netExposureSide(r) {
		out = append(out, warn(r, fmt.Sprintf("The book is net %s %s of NLV, at or above the net-exposure %s %s; this order adds to the net %s.",
			netExposureSide(r), percentText(r.Observed, r.ObservedIsLowerBound), percentText(r.Threshold, false), levelWord(r.Status), netExposureSide(r))))
	}
	if r, ok := breached(risk.RuleExtrinsicBudget); ok && isBuy && isOption {
		out = append(out, warn(r, "Portfolio extrinsic already exceeds its budget; buying options adds nightly decay."))
	}
	if r, ok := breached(risk.RuleEarningsSizeFreeze); ok && offends(r) {
		where := "inside its pre-earnings freeze window"
		if r.Status == risk.RuleStatusWatch {
			where = "and may be inside its pre-earnings freeze window; the date is expected, not published"
		}
		out = append(out, warn(r, fmt.Sprintf("%s is oversized %s; adding is the opposite of at-size.", sym, where)))
	}
	if r, ok := breached(risk.RuleEarningsPremiumFreeze); ok && isBuy && isOption && offends(r) {
		out = append(out, warn(r, fmt.Sprintf("%s carries option premium at risk inside the pre-earnings window or without a current earnings date; this buy adds premium into the print.", sym)))
	}
	// Averaging down is the one behavior that resets rule 13's loss fence —
	// warn when the drafted option leg matches a line already past it. Rule
	// 14 (fx_exposure) deliberately has no preview cause: at structurally
	// high non-base exposure it would fire on every ordinary order, and a
	// warning with a 100% base rate trains the operator to ignore rule_*
	// causes entirely.
	if r, ok := breached(risk.RuleExitDiscipline); ok && isBuy && isOption {
		draftDesc := fmt.Sprintf("%s %s %s %s", sym,
			strings.ReplaceAll(draft.Contract.Expiry, "-", ""), strings.ToUpper(draft.Contract.Right), bookdelta.TrimFloat(draft.Contract.Strike))
		for _, o := range r.Offenders {
			if strings.EqualFold(o.Leg, draftDesc) {
				out = append(out, warn(r, fmt.Sprintf("%s is already past the exit-discipline loss fence; averaging down resets the basis and hides the loss.", draftDesc)))
				break
			}
		}
	}
	// Rule 19 reads downward (amendment 19): while margin headroom is at
	// watch or act, every buy warns, because a buy consumes margin, and so
	// does a sale that opens or adds to a short stock or option position
	// (R4). A sale that closes or reduces returned above.
	if r, ok := breached(risk.RuleMarginHeadroom); ok {
		consumes := ""
		switch {
		case isBuy:
			consumes = "a buy consumes margin"
		case draftSellsShortOnMargin(draft, position):
			consumes = "a sale that opens or adds to a short position consumes margin"
		}
		if consumes != "" {
			out = append(out, warn(r, fmt.Sprintf("Excess liquidity is %s of NLV, below the margin-headroom %s %s; %s, so this order shrinks the headroom further.",
				percentText(r.Observed, false), percentText(r.Threshold, false), levelWord(r.Status), consumes)))
		}
	}
	return out
}

// draftSellsShortOnMargin reports whether a SELL opens or increases a short
// stock or option position, on the preview's own position-effect
// classification: open_short, flip (through zero to short) or increase (a
// larger short). A close or reduce, an unclassified effect and any other
// security type do not count.
func draftSellsShortOnMargin(draft rpc.OrderDraft, position rpc.OrderPositionImpact) bool {
	if !strings.EqualFold(draft.Action, rpc.OrderActionSell) ||
		!(bookdelta.IsStockType(draft.Contract.SecType) || strings.EqualFold(draft.Contract.SecType, "OPT")) {
		return false
	}
	switch position.Effect {
	case rpc.OrderPositionEffectOpenShort, rpc.OrderPositionEffectFlip, rpc.OrderPositionEffectIncrease:
		return true
	default:
		return false
	}
}
