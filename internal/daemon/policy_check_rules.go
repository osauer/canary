// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

// policyCheckHit is one finding a catalogue entry returns; the entry supplies
// its id, severity and category.
type policyCheckHit struct {
	keys       []rpc.PolicyCheckKey
	message    string
	suggestion string
	// screen is the sentence a settings screen shows in place of message and
	// suggestion where those name file keys or cents: the screen's labels,
	// whole units (cashPolicyMoney), what the owner can do there. Empty when
	// the message serves as it is.
	screen string
}

// policyCheckRule is one catalogue entry.
type policyCheckRule struct {
	id       string
	severity string
	category string
	// needsBook skips the entry when no live account is available.
	needsBook bool
	// summary is the one-line description the docs list.
	summary string
	run     func(*policyCheckContext) []policyCheckHit
}

// Plausibility bounds. They are this check's judgement, not limits: nothing
// enforces them.
const (
	// A per-order cap or a cash reserve below this share of NLV is tiny.
	policyCheckTinyShareNLV = 0.02
	// A per-order cap above this share of NLV is huge.
	policyCheckHugeShareNLV = 0.50
	// A planned reduction split into more orders than this is implausible.
	policyCheckMaxSplitOrders = 5
	// A cap within this share of the trading cap, sized in another currency,
	// leaves no room for the gate's own FX conversion.
	policyCheckFXHeadroom = 0.02
	// A dated assumption that ends within this window is reported.
	policyCheckExpiringWithin = 14 * 24 * time.Hour
)

// policyCheckBillAssumption is the economics of one bill currency the check
// assumes, because no policy or config key carries it.
type policyCheckBillAssumption struct {
	yield         float64 // annual, decimal
	minCommission float64 // per order, in the bill's currency
	pctCommission float64 // of face, decimal
	note          string
}

// policyCheckBillAssumptions are deliberately conservative: yields below the
// recent bill rates and the broker's published minimum ticket. Outside USD
// the percentage fee is not modelled, so the cost is understated and a
// warning stands even then.
var policyCheckBillAssumptions = map[string]policyCheckBillAssumption{
	"USD": {yield: 0.035, minCommission: 5, pctCommission: 0.00002, note: "US Treasury bill: assumed yield 3.5% a year; assumed commission 0.002% of face, at least 5 USD per order"},
	"EUR": {yield: 0.0175, minCommission: 5, note: "EUR bill: assumed yield 1.75% a year; assumed commission at least 5 EUR per order (percentage fee not modelled)"},
	"GBP": {yield: 0.035, minCommission: 5, note: "UK Treasury bill: assumed yield 3.5% a year; assumed commission at least 5 GBP per order (percentage fee not modelled)"},
	"CAD": {yield: 0.0225, minCommission: 5, note: "Canadian Treasury bill: assumed yield 2.25% a year; assumed commission at least 5 CAD per order (percentage fee not modelled)"},
}

// policyCheckCatalogue is every plausibility rule, in report order within a
// severity. A new rule is one entry.
var policyCheckCatalogue = []policyCheckRule{
	{id: "file_refused", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryProvenance,
		summary: "Canary's loader refuses a policy file, so the previous policy or Canary's defaults stay in force.", run: checkFileRefused},
	{id: "order_limits_missing", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryProvenance,
		summary: "The risk constitution does not write every [order_limits] key, so the trading gate refuses every order preview.", run: checkOrderLimitsMissing},
	{id: "cap_above_trading_max", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "The cash sweep's per-order cap lets a bill order exceed the order cap in force ([order_limits]), which the gate always refuses unless the bill exemption covers it; the reduction buckets are reported by reduction_cap_above_order_cap instead.", run: checkCapAboveTradingMax},
	{id: "sweep_minimum_above_cap", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A cash sweep currency's smallest buy (min_order_notional, or a retired min_tranche) is above the sweep's cap in force or the trading cap, so no order can satisfy both.", run: checkSweepMinimumAboveCap},
	{id: "watch_act_inverted", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A watch level sits beyond its act level (or a minimum above its maximum), per regime set and in the constitution's drawdown ladder.", run: checkWatchActInverted},
	{id: "regime_loosens_under_stress", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A regime-conditional limit is looser in a worse regime than in a calmer one.", run: checkRegimeLoosens},
	{id: "order_entry_off_for_active_bucket", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A bucket is active or pre-authorised while [trading].mode disables order entry, so its orders can never be placed.", run: checkOrderEntryOff},
	{id: "settlement_route_expired", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A sweep currency's settlement_valid_through has passed, so every bill order in it holds.", run: checkSettlementRouteExpired},
	{id: "mandate_keys_inconsistent", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryContradiction,
		summary: "The constitution's [mandate] keys contradict each other: a volatility target above the maximum loss, a sleeve above the target, or a start date in the future.", run: checkMandateKeys},
	{id: "base_currency_mismatch", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "The constitution's base_currency differs from the account's, so capital math refuses every observation.", run: checkBaseCurrencyMismatch},
	{id: "lot_above_trading_max", severity: rpc.PolicyCheckError, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "One contract of a held option line is worth more than the order cap in force and closing it would not lower, or cannot be shown to lower, its underlying's absolute delta, so no reduction or exit order for it can pass the gate.", run: checkLotAboveTradingMax},
	{id: "cap_without_fx_headroom", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A cap sized in another currency sits within 2% of the order cap in force, so an FX move makes the gate refuse an order sized at the cap.", run: checkCapFXHeadroom},
	{id: "sweep_nothing_to_buy", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryContradiction,
		summary: "The cash sweep is enabled while a currency it would invest in lists no bills and has no usable ETF, so the sweep has nothing to buy there and its cash stays cash.", run: checkSweepNothingToBuy},
	{id: "order_cap_vs_nlv", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "A per-order cap is under 2% or over 50% of NLV.", run: checkOrderCapVsNLV},
	{id: "order_cap_splits_reduction", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "A bucket's per-order cap splits a planned reduction, or the order cap in force splits a whole option-line exit it still binds, into more than 5 orders.", run: checkOrderCapSplits},
	{id: "cash_reserve_vs_nlv", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "The cash the sweep keeps back is under 2% or over 50% of NLV.", run: checkCashReserveVsNLV},
	{id: "protected_floor_vs_equity", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "The protected floor leaves less than the declared risk capital above it, or sits at or above equity.", run: checkProtectedFloor},
	{id: "declared_risk_vs_nlv", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "Declared risk capital is above NLV or under 2% of it.", run: checkDeclaredRisk},
	{id: "index_hedge_unplaceable", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryProvenance,
		summary: "The constitution writes a [mandate] table but no [mandate.index_hedge] max_contracts, so the Reduce hedge is priced but never placed.", run: checkIndexHedgeUnplaceable},
	{id: "mandate_realised_drawdown", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "The risk base has lost half or more of the mandate's maximum loss from its high-water mark, or its capital state cannot be measured.", run: checkMandateRealisedDrawdown},
	{id: "mandate_realised_volatility", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "The risk base's realised volatility over the last 20 or 60 days is above 1.25 times the mandate's volatility target.", run: checkMandateRealisedVolatility},
	{id: "sweep_buys_while_borrowed", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "no_buy_while_borrowed is false while a currency's cash is negative, so the sweep may buy bills while the account pays margin interest.", run: checkSweepBuysWhileBorrowed},
	{id: "leveling_debit_inside_band", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryBook, needsBook: true,
		summary: "A currency is borrowed within currency leveling's trigger_base, so leveling leaves the margin loan in place while no_buy_while_borrowed may hold the sweep's bill buys.", run: checkLevelingDebitInsideBand},
	{id: "sweep_minimum_uneconomic", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryEconomics, needsBook: true,
		summary: "The sweep's minimum bill order earns less over the broker's cash rate to the shortest rung than the commission it pays.", run: checkSweepEconomics},
	{id: "retired_cash_interest_key", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A sweep currency still writes the retired cash_interest_rate_upper or cash_interest_valid_through, which nothing reads: the broker's own rate from the Flex statement decides.", run: checkRetiredCashInterestKeys},
	{id: "retired_trading_gate", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryProvenance,
		summary: "config.toml [trading] still carries a retired order gate whose value differs from [order_limits], which decides.", run: checkRetiredTradingGates},
	{id: "version_not_bumped", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A policy file was edited without a higher policy_version, so the daemon keeps the old policy in force.", run: checkVersionNotBumped},
	{id: "dated_assumption_expired", severity: rpc.PolicyCheckWarn, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A dated assumption has expired: a directional intent's expires_at.", run: checkDatedExpired},
	{id: "dated_assumption_expiring", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A dated assumption ends within 14 days.", run: checkDatedExpiring},
	{id: "file_unreviewed", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A policy file still carries the \"Canary defaults, not yet reviewed\" header.", run: checkFileUnreviewed},
	{id: "compiled_default_in_force", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryProvenance,
		summary: "A sweep sizing number is not written, so the sweep holds.", run: checkCompiledDefaults},
	{id: "sweep_cap_exempt", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryContradiction,
		summary: "bills_exempt_from_trading_max_notional makes a sweep cap above the order cap in force legitimate; reported so the exemption stays visible.", run: checkSweepExempt},
	{id: "reduction_cap_above_order_cap", severity: rpc.PolicyCheckInfo, category: rpc.PolicyCheckCategoryContradiction,
		summary: "A reduction bucket's per-order cap is above the order cap in force; its rows pass the gate only as delta-reducing exits, and a row that does not lower its underlying's absolute delta, or whose delta cannot be measured, is refused at the order cap. Reported so the condition stays visible.", run: checkReductionCapAboveOrderCap},
}

// reductionBucket names the buckets whose every row closes or shrinks a
// held line, so the delta-reducing exit exemption (delta_reduction.go) can
// carry a row above the order cap in force.
func reductionBucket(bucket string) bool {
	return bucket == "risk_reduction" || bucket == "budget_reduction"
}

// capWhere says how a bucket cap in another currency was read in base.
func (c *policyCheckContext) capWhere(cp policyCheckCap) string {
	switch {
	case cp.assumedBase:
		return " (read as base currency: no held line shows the order currency)"
	case cp.ccy != c.base():
		return fmt.Sprintf(" (%s at %s per %s)", policyCheckMoney(cp.native, cp.ccy), policyCheckNumber(cp.fx), cp.ccy)
	}
	return ""
}

// PolicyCheckRuleIDs lists the catalogue's rule ids in order.
func PolicyCheckRuleIDs() []string {
	out := make([]string, 0, len(policyCheckCatalogue))
	for _, r := range policyCheckCatalogue {
		out = append(out, r.id)
	}
	return out
}

func checkFileRefused(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	for _, src := range c.sources() {
		if src.refused == "" {
			continue
		}
		out = append(out, policyCheckHit{
			keys:    []rpc.PolicyCheckKey{{File: src.label, Key: "(whole file)", Value: src.path}},
			message: fmt.Sprintf("Canary refuses %s (%s), so the policy that was in force before, or Canary's defaults, keeps running and none of your edits apply.", src.label, src.refused),
		})
	}
	return out
}

// policyCheckCap is one bucket's per-order cap, in base currency.
type policyCheckCap struct {
	bucket string
	keys   []rpc.PolicyCheckKey
	// native is the written cap and nativeCcy its currency ("" for the
	// contract currency, unknown without a book).
	native    float64
	nativeCcy string
	base      float64
	// fx is base per unit of the currency the order is sized in; ccy names it.
	fx  float64
	ccy string
	// assumedBase is set when the order currency is unknown and the cap was
	// read as base currency.
	assumedBase bool
	// kind is the line kind the bucket sells (stock, option) or bill.
	kind string
}

// worstFX returns the highest base-per-unit rate among held lines of kind,
// the currency it belongs to, and whether a book supplied it.
func (c *policyCheckContext) worstFX(kind string) (float64, string, bool) {
	if c.book == nil || !c.book.PositionsKnown {
		return 1, c.base(), false
	}
	best, ccy, found := 0.0, "", false
	for _, p := range c.book.Positions {
		if p.Kind != kind {
			continue
		}
		if r, ok := c.fx(p.Currency); ok && r > best {
			best, ccy, found = r, p.Currency, true
		}
	}
	if !found {
		return 1, c.base(), false
	}
	return best, ccy, true
}

// bucketCaps lists the per-order caps of every enabled selling or buying
// bucket, converted to base currency.
func (c *policyCheckContext) bucketCaps() []policyCheckCap {
	var out []policyCheckCap
	contract := func(bucket string, v float64, kind string) {
		fx, ccy, known := c.worstFX(kind)
		out = append(out, policyCheckCap{bucket: bucket, native: v, nativeCcy: ccy, base: v * fx, fx: fx, ccy: ccy, assumedBase: !known, kind: kind,
			keys: []rpc.PolicyCheckKey{c.protectionKey("buckets."+bucket, "max_order_notional", policyCheckNumber(v)+" (contract currency)")}})
	}
	if rr := c.protection.Buckets.RiskReduction; rr.Enabled && rr.MaxOrderNotional > 0 {
		contract("risk_reduction", rr.MaxOrderNotional, policyCheckKindStock)
	}
	if b := c.protection.Buckets.BudgetReduction; b.enabled() && b.MaxOrderNotional > 0 {
		contract("budget_reduction", b.MaxOrderNotional, policyCheckKindOption)
	}
	if capBase, keys, ok := c.sweepCapBase(); ok {
		out = append(out, policyCheckCap{bucket: "cash_sweep", keys: keys, native: capBase, nativeCcy: c.base(), base: capBase, fx: 1, ccy: c.base(), kind: "bill"})
	}
	return out
}

func checkCapAboveTradingMax(c *policyCheckContext) []policyCheckHit {
	tradingCap, ok := c.orderCap()
	if !ok {
		return nil
	}
	var out []policyCheckHit
	for _, cp := range c.bucketCaps() {
		// A reduction bucket's rows may pass the cap as delta-reducing exits
		// (owner decision 2026-10-07 08:13 CEST); checkReductionCapAboveOrderCap
		// reports them.
		if (cp.bucket == "cash_sweep" && c.sweepExempt()) || reductionBucket(cp.bucket) {
			continue
		}
		if cp.base <= tradingCap*(1+1e-9) {
			continue
		}
		keys := append(slices.Clone(cp.keys), c.tradingCapKey())
		where := c.capWhere(cp)
		suggest := policyCheckRoundDown(tradingCap / cp.fx)
		suggestion := fmt.Sprintf("Set the cap to %s, the order cap in force in the order's currency rounded down, so every order it sizes can pass the gate; or raise [order_limits] max_order_floor_base or max_order_pct_nlv yourself if larger orders are intended.",
			policyCheckMoney(suggest, cp.nativeCcy))
		if cp.bucket == "cash_sweep" {
			bound := c.sweepCapBound(cp.base)
			suggestion = fmt.Sprintf("Either declare bills_exempt_from_trading_max_notional = true, which lets bill orders pass the order cap in force up to the sweep's own cap, or bring the cap in force (set by %s) down to %s.", bound, policyCheckMoney(suggest, c.base()))
			if bound == "max_order_pct_nlv" && c.book != nil {
				suggestion = fmt.Sprintf("Either declare bills_exempt_from_trading_max_notional = true, which lets bill orders pass the order cap in force up to the sweep's own cap, or lower max_order_pct_nlv to %s and max_order_notional to at most %s.",
					policyCheckNumber(math.Floor(tradingCap/c.book.NetLiquidation*1000)/10), policyCheckMoney(suggest, c.base()))
			}
		}
		out = append(out, policyCheckHit{keys: keys,
			message: fmt.Sprintf("[buckets.%s] lets one order reach %s%s, above the order cap in force of %s: Canary lists such an order as ready and the trading gate refuses it every time.",
				cp.bucket, policyCheckMoney(cp.base, c.base()), where, policyCheckMoney(tradingCap, c.base())),
			suggestion: suggestion})
	}
	return out
}

// checkReductionCapAboveOrderCap reports a risk_reduction or budget_reduction
// cap above the order cap in force. Such a row is not refused outright: the
// gate admits a close or reduction above the order cap when it lowers the
// absolute net delta of its underlying (owner decision 2026-10-07 08:13 CEST,
// delta_reduction.go), and refuses one that does not, or whose delta cannot
// be measured. The owner sees the condition the bucket relies on.
func checkReductionCapAboveOrderCap(c *policyCheckContext) []policyCheckHit {
	tradingCap, ok := c.orderCap()
	if !ok {
		return nil
	}
	var out []policyCheckHit
	for _, cp := range c.bucketCaps() {
		if !reductionBucket(cp.bucket) || cp.base <= tradingCap*(1+1e-9) {
			continue
		}
		out = append(out, policyCheckHit{keys: append(slices.Clone(cp.keys), c.tradingCapKey()),
			message: fmt.Sprintf("[buckets.%s] lets one order reach %s%s, above the order cap in force of %s: the gate admits such an order only when it lowers the absolute delta of its underlying; a row that does not (a hedge leg), or whose delta cannot be measured, is refused at the order cap.",
				cp.bucket, policyCheckMoney(cp.base, c.base()), c.capWhere(cp), policyCheckMoney(tradingCap, c.base())),
			suggestion: fmt.Sprintf("Keep the cap if one order per reduction is intended; set it to %s, the order cap in force in the order's currency rounded down, if every row must pass the gate whatever its delta.",
				policyCheckMoney(policyCheckRoundDown(tradingCap/cp.fx), cp.nativeCcy))})
	}
	return out
}

func checkSweepMinimumAboveCap(c *policyCheckContext) []policyCheckHit {
	if c.sweep() == nil {
		return nil
	}
	capBase, capKeys, capOK := c.sweepCapBase()
	var out []policyCheckHit
	for _, ccy := range c.sweepCurrencies() {
		m, ok := c.sweepMinimum(ccy)
		if !ok {
			continue
		}
		fix := func(limitBase float64) string {
			if m.binding == "min_tranche" {
				return fmt.Sprintf("Delete the retired min_tranche for %s (min_order_notional sets the smallest buy now), or lower it to at most %s.", ccy, policyCheckMoney(policyCheckRoundDown(limitBase/m.fx), ccy))
			}
			return fmt.Sprintf("Lower min_order_notional to at most %s.", policyCheckMoney(policyCheckRoundDown(limitBase), c.base()))
		}
		if capOK && m.base > capBase*(1+1e-9) {
			out = append(out, policyCheckHit{keys: append(slices.Clone(m.keys), capKeys...),
				message: fmt.Sprintf("The smallest %s sweep buy is %s (%s, from %s) but the sweep's cap in force is %s: no %s order can be both, so the sweep holds every buy.",
					ccy, policyCheckMoney(m.native, ccy), policyCheckMoney(m.base, c.base()), m.binding, policyCheckMoney(capBase, c.base()), ccy),
				suggestion: fix(capBase) + fmt.Sprintf(" Or raise the cap above %s.", policyCheckMoney(m.base, c.base()))})
		}
		if tradingCap, ok := c.orderCap(); ok && !c.sweepExempt() && m.base > tradingCap*(1+1e-9) {
			out = append(out, policyCheckHit{keys: append(slices.Clone(m.keys), c.tradingCapKey()),
				message: fmt.Sprintf("The smallest %s sweep buy is %s (%s, from %s), above the order cap in force of %s, and bill orders are not exempt: the gate refuses every %s sweep buy.",
					ccy, policyCheckMoney(m.native, ccy), policyCheckMoney(m.base, c.base()), m.binding, policyCheckMoney(tradingCap, c.base()), ccy),
				suggestion: fix(tradingCap) + " Or declare bills_exempt_from_trading_max_notional = true."})
		}
	}
	return out
}

// policyCheckPair is a watch/act (or min/max) pair. below marks a measure
// that alarms when it falls: its act level must not exceed its watch level.
type policyCheckPair struct {
	low, high   string
	lowV, highV float64
	below       bool
}

func checkWatchActInverted(c *policyCheckContext) []policyCheckHit {
	p := c.rulebook
	pairs := []policyCheckPair{
		{"single_name_watch_pct", "single_name_act_pct", p.SingleNameWatchPct, p.SingleNameActPct, false},
		{"illiquid_watch_pct", "illiquid_act_pct", p.IlliquidWatchPct, p.IlliquidActPct, false},
		{"option_line_watch_pct", "option_line_act_pct", p.OptionLineWatchPct, p.OptionLineActPct, false},
		{"hedge_line_watch_pct", "hedge_line_act_pct", p.HedgeLineWatchPct, p.HedgeLineActPct, false},
		{"exit_watch_loss_pct", "exit_act_loss_pct", p.ExitWatchLossPct, p.ExitActLossPct, false},
		{"margin_headroom_act_pct", "margin_headroom_watch_pct", p.MarginHeadroomActPct, p.MarginHeadroomWatchPct, true},
		{"runway_act_dte", "runway_watch_dte", float64(p.RunwayActDTE), float64(p.RunwayWatchDTE), true},
	}
	for _, set := range rulebookRegimeSets(p) {
		pairs = append(pairs,
			policyCheckPair{set.name + ".premium_budget_watch_pct", set.name + ".premium_budget_act_pct", set.t.PremiumBudgetWatchPct, set.t.PremiumBudgetActPct, false},
			policyCheckPair{set.name + ".extrinsic_watch_pct", set.name + ".extrinsic_act_pct", set.t.ExtrinsicWatchPct, set.t.ExtrinsicActPct, false},
			policyCheckPair{set.name + ".net_exposure_watch_pct", set.name + ".net_exposure_act_pct", set.t.NetExposureWatchPct, set.t.NetExposureActPct, false},
			policyCheckPair{set.name + ".hedge_band_min_pct", set.name + ".hedge_band_max_pct", set.t.HedgeBandMinPct, set.t.HedgeBandMaxPct, false},
		)
	}
	var out []policyCheckHit
	for _, pr := range pairs {
		if pr.lowV <= pr.highV {
			continue
		}
		keys := []rpc.PolicyCheckKey{c.rulebookKey(pr.low, pr.lowV), c.rulebookKey(pr.high, pr.highV)}
		msg := fmt.Sprintf("%s (%s) is above %s (%s): the act level fires before the watch level ever warns, so the warning step is lost.", pr.low, policyCheckNumber(pr.lowV), pr.high, policyCheckNumber(pr.highV))
		if pr.below {
			msg = fmt.Sprintf("%s (%s) is above %s (%s): this measure alarms as it falls, so the act level fires first and the watch level never warns.", pr.low, policyCheckNumber(pr.lowV), pr.high, policyCheckNumber(pr.highV))
		}
		if strings.HasSuffix(pr.low, "_min_pct") {
			msg = fmt.Sprintf("%s (%s) is above %s (%s): no hedge size lies inside the band.", pr.low, policyCheckNumber(pr.lowV), pr.high, policyCheckNumber(pr.highV))
		}
		out = append(out, policyCheckHit{keys: keys, message: msg,
			suggestion: fmt.Sprintf("Swap them: %s = %s and %s = %s; Canary refuses the file until the order is right.", pr.low, policyCheckNumber(pr.highV), pr.high, policyCheckNumber(pr.lowV))})
	}
	if k := c.constitution; k != nil && k.Drawdown.WarnConsumedPct != nil && k.Drawdown.BlockConsumedPct != nil && *k.Drawdown.WarnConsumedPct > *k.Drawdown.BlockConsumedPct {
		w, b := *k.Drawdown.WarnConsumedPct, *k.Drawdown.BlockConsumedPct
		out = append(out, policyCheckHit{
			keys:       []rpc.PolicyCheckKey{c.constitutionKey("drawdown", "warn_consumed_pct", policyCheckNumber(w)), c.constitutionKey("drawdown", "block_consumed_pct", policyCheckNumber(b))},
			message:    fmt.Sprintf("The drawdown warn level (%s%% consumed) is above the block level (%s%%): the brake latches before you are ever warned.", policyCheckNumber(w), policyCheckNumber(b)),
			suggestion: fmt.Sprintf("Swap them: warn_consumed_pct = %s and block_consumed_pct = %s.", policyCheckNumber(b), policyCheckNumber(w))})
	}
	return out
}

// policyCheckRegimeMeasures are the regime-conditional limits. tightens is
// the direction a worse regime must move them: down for budgets, up for the
// protection band.
var policyCheckRegimeMeasures = []struct {
	key   string
	value func(risk.RegimeThresholds) float64
	up    bool
}{
	{"premium_budget_watch_pct", func(t risk.RegimeThresholds) float64 { return t.PremiumBudgetWatchPct }, false},
	{"premium_budget_act_pct", func(t risk.RegimeThresholds) float64 { return t.PremiumBudgetActPct }, false},
	{"extrinsic_watch_pct", func(t risk.RegimeThresholds) float64 { return t.ExtrinsicWatchPct }, false},
	{"extrinsic_act_pct", func(t risk.RegimeThresholds) float64 { return t.ExtrinsicActPct }, false},
	{"net_exposure_watch_pct", func(t risk.RegimeThresholds) float64 { return t.NetExposureWatchPct }, false},
	{"net_exposure_act_pct", func(t risk.RegimeThresholds) float64 { return t.NetExposureActPct }, false},
	{"hedge_band_min_pct", func(t risk.RegimeThresholds) float64 { return t.HedgeBandMinPct }, true},
	{"hedge_band_max_pct", func(t risk.RegimeThresholds) float64 { return t.HedgeBandMaxPct }, true},
}

func checkRegimeLoosens(c *policyCheckContext) []policyCheckHit {
	sets := rulebookRegimeSets(c.rulebook)
	var out []policyCheckHit
	for _, m := range policyCheckRegimeMeasures {
		for i := 1; i < len(sets); i++ {
			calmer, worse := sets[i-1], sets[i]
			a, b := m.value(calmer.t), m.value(worse.t)
			loosens := b > a
			if m.up {
				loosens = b < a
			}
			if !loosens {
				continue
			}
			dir, want := "higher", "at most"
			if m.up {
				dir, want = "lower", "at least"
			}
			out = append(out, policyCheckHit{
				keys: []rpc.PolicyCheckKey{c.rulebookKey(calmer.name+"."+m.key, a), c.rulebookKey(worse.name+"."+m.key, b)},
				message: fmt.Sprintf("%s is %s in [%s] (%s) than in [%s] (%s): the limit loosens as the regime worsens, the opposite of what the regime sets are for.",
					m.key, dir, worse.name, policyCheckNumber(b), calmer.name, policyCheckNumber(a)),
				suggestion: fmt.Sprintf("Set [%s].%s to %s %s, the calmer set's value.", worse.name, m.key, want, policyCheckNumber(a))})
		}
	}
	return out
}

func checkOrderEntryOff(c *policyCheckContext) []policyCheckHit {
	if c.trading.OrderEntryEnabled() {
		return nil
	}
	// what and fixes build the screen's sentence for the cash rows: the
	// orders that can never be placed and what the screen offers against it.
	var active, what, fixes []string
	if s := c.sweep(); s != nil && s.effectiveMode() == rpc.CashSweepModeActive {
		active = append(active, "[cash.sweep].mode = active")
		what, fixes = append(what, "sweep orders"), append(fixes, "set Orders to Observe only")
	}
	if b := c.protection.Buckets.BudgetReduction; b.enabled() && b.effectiveMode() == rpc.BudgetReductionModeActive {
		active = append(active, "[buckets.budget_reduction].mode = active")
	}
	if l := c.protection.Cash.Leveling; l.enabled() {
		active = append(active, "[cash.leveling].enabled = true")
		what, fixes = append(what, "leveling repayments"), append(fixes, "switch Currency leveling off")
	}
	if pre := c.protection.Authority.PreAuthorised; len(pre) > 0 {
		active = append(active, "[authority].pre_authorised = "+strings.Join(pre, ", "))
	}
	if pre := c.protection.Cash.PreAuthorised; len(pre) > 0 {
		active = append(active, "[cash].pre_authorised = "+strings.Join(pre, ", "))
		if !slices.Contains(what, "sweep orders") {
			what = append([]string{"sweep orders"}, what...)
		}
		fixes = append(fixes, "empty pre_authorised in the file")
	}
	if len(active) == 0 {
		return nil
	}
	keys := []rpc.PolicyCheckKey{{File: c.config, Key: "[trading].mode", Value: c.trading.Mode}}
	for _, a := range active {
		k, v, _ := strings.Cut(a, " = ")
		keys = append(keys, rpc.PolicyCheckKey{File: c.protectionSrc.label, Key: k, Value: v})
	}
	screen := ""
	if len(what) > 0 {
		fix := cashPolicyList(fixes)
		screen = "Order entry is off in Canary, so " + cashPolicyList(what) + " can never be placed. " + strings.ToUpper(fix[:1]) + fix[1:] + ", or turn order entry on."
	}
	return []policyCheckHit{{keys: keys,
		message:    fmt.Sprintf("Order entry is %s, yet %s: those rows are listed as ready and can never be placed.", c.trading.Mode, strings.Join(active, " and ")),
		suggestion: "Set the bucket's mode to shadow (and empty pre_authorised) while order entry is off, or turn order entry on yourself.",
		screen:     screen}}
}

func checkSettlementRouteExpired(c *policyCheckContext) []policyCheckHit {
	s := c.sweep()
	if s == nil {
		return nil
	}
	today := c.now.Format(time.DateOnly)
	var out []policyCheckHit
	for _, ccy := range slices.Sorted(maps.Keys(s.Currency)) {
		d := string(s.Currency[ccy].SettlementValidThrough)
		if d == "" || !policyDate(d).valid() || d >= today {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{c.sweepCurrencyKey(ccy, "settlement_valid_through", d)},
			message:    fmt.Sprintf("The %s settlement route ended on %s, so every %s bill order holds until the date is renewed.", ccy, d, ccy),
			suggestion: "Delete settlement_valid_through so Canary's maintained route applies, or write a later date you have checked."})
	}
	return out
}

func checkBaseCurrencyMismatch(c *policyCheckContext) []policyCheckHit {
	k := c.constitution
	if k == nil || strings.TrimSpace(k.Capital.BaseCurrency) == "" || strings.EqualFold(k.Capital.BaseCurrency, c.book.BaseCurrency) {
		return nil
	}
	return []policyCheckHit{{keys: []rpc.PolicyCheckKey{c.constitutionKey("capital", "base_currency", k.Capital.BaseCurrency), {File: "live account", Key: "base currency", Value: c.book.BaseCurrency}},
		message:    fmt.Sprintf("The constitution counts capital in %s but the account reports %s: capital math refuses every equity observation, so the drawdown ladder cannot run.", k.Capital.BaseCurrency, c.book.BaseCurrency),
		suggestion: fmt.Sprintf("Set base_currency = %q and restate protected_floor and declared_risk_capital in %s.", c.book.BaseCurrency, c.book.BaseCurrency)}}
}

func checkLotAboveTradingMax(c *policyCheckContext) []policyCheckHit {
	tradingCap, ok := c.orderCap()
	if !c.book.PositionsKnown || !ok {
		return nil
	}
	var out []policyCheckHit
	for _, p := range c.book.Positions {
		// A protective stop on a long stock line is exempt from the cap.
		if p.Kind == policyCheckKindStock || p.Quantity == 0 {
			continue
		}
		unit := math.Abs(p.MarketValueBase / p.Quantity)
		if unit <= tradingCap {
			continue
		}
		// The gate admits a close that lowers the underlying's absolute delta
		// whatever its size (owner decision 2026-10-07 08:13 CEST); a line
		// whose single-contract close does not, or cannot be measured, stays
		// unexitable through Canary.
		lowers, known, why := c.book.exitLowersAbsoluteDelta(p, 1, c.rulebook)
		if known && lowers {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{c.tradingCapKey(), {File: "live account", Key: "one " + p.Currency + " option contract", Value: policyCheckMoney(unit, c.base())}},
			message:    fmt.Sprintf("One contract of a held %s option line is worth %s, above the order cap in force of %s, and closing one contract does not pass as a delta-reducing exit: %s. No loss exit, budget reduction or close for it can pass the gate, even for a single contract.", p.Currency, policyCheckMoney(unit, c.base()), policyCheckMoney(tradingCap, c.base()), why),
			suggestion: fmt.Sprintf("Raise [order_limits] max_order_floor_base (or max_order_pct_nlv) yourself so the cap in force reaches at least %s if Canary should be able to exit this line, or plan its exit by hand.", policyCheckMoney(policyCheckRoundUp(unit), c.base()))})
	}
	return out
}

func checkCapFXHeadroom(c *policyCheckContext) []policyCheckHit {
	tradingCap, ok := c.orderCap()
	if !ok {
		return nil
	}
	var out []policyCheckHit
	for _, cp := range c.bucketCaps() {
		if cp.bucket == "cash_sweep" && c.sweepExempt() {
			continue
		}
		if cp.base > tradingCap*(1+1e-9) || cp.base < tradingCap*(1-policyCheckFXHeadroom) {
			continue
		}
		// The sweep caps in base and converts to each bill currency at the
		// ledger rate; the other buckets size in the contract currency.
		var foreign []string
		if cp.bucket == "cash_sweep" {
			for _, ccy := range c.sweepCurrencies() {
				if ccy != c.base() {
					foreign = append(foreign, ccy)
				}
			}
		} else if !cp.assumedBase && cp.ccy != c.base() {
			foreign = []string{cp.ccy}
		}
		if len(foreign) == 0 {
			continue
		}
		how := "sizes each order in the contract currency"
		if cp.bucket == "cash_sweep" {
			how = "sizes each " + strings.Join(foreign, " and ") + " order at the ledger rate"
		}
		out = append(out, policyCheckHit{keys: append(slices.Clone(cp.keys), c.tradingCapKey()),
			message: fmt.Sprintf("[buckets.%s] caps one order at %s, within %s of the order cap in force of %s; the bucket %s while the gate converts at the session quote, so an FX move of that size refuses an order sized at the cap.",
				cp.bucket, policyCheckMoney(cp.base, c.base()), policyCheckPct(policyCheckFXHeadroom), policyCheckMoney(tradingCap, c.base()), how),
			suggestion: fmt.Sprintf("Set the cap to %s, at most 97%% of the order cap in force in the order's currency rounded down, which leaves room for a 3%% FX move.", policyCheckMoney(policyCheckRoundDown(tradingCap*0.97/cp.fx), cp.nativeCcy))})
	}
	return out
}

func checkOrderCapVsNLV(c *policyCheckContext) []policyCheckHit {
	nlv, base := c.book.NetLiquidation, c.book.BaseCurrency
	type capRow struct {
		label string
		keys  []rpc.PolicyCheckKey
		base  float64
		fx    float64
		ccy   string
	}
	const orderCapLabel = "The order cap in force ([order_limits])"
	tradingCap, capOK := c.orderCap()
	var rows []capRow
	if capOK {
		rows = append(rows, capRow{label: orderCapLabel, keys: []rpc.PolicyCheckKey{c.tradingCapKey()}, base: tradingCap, fx: 1, ccy: base})
	}
	for _, cp := range c.bucketCaps() {
		rows = append(rows, capRow{label: "[buckets." + cp.bucket + "]", keys: cp.keys, base: cp.base, fx: cp.fx, ccy: cp.nativeCcy})
	}
	var out []policyCheckHit
	for _, r := range rows {
		share := r.base / nlv
		switch {
		case share < policyCheckTinyShareNLV:
			want := policyCheckRoundUp(0.05 * nlv)
			if r.label != orderCapLabel && capOK {
				want = min(want, tradingCap)
			}
			what, tail, fits := "a trim of 10% of the book", "", "a typical trim"
			if r.label == orderCapLabel {
				// A delta-reducing exit passes the order cap whatever its size;
				// an order that opens or adds is held to it.
				what, tail, fits = "opening or adding 10% of the book", "; delta-reducing exits pass whatever the cap", "a typical opening order"
			}
			out = append(out, policyCheckHit{keys: r.keys,
				message: fmt.Sprintf("%s caps one order at %s, %s of NLV (%s): %s takes %d orders, each waiting its own cycle and approval%s.",
					r.label, policyCheckMoney(r.base, base), policyCheckPct(share), policyCheckMoney(nlv, base), what, int(math.Ceil(0.10*nlv/r.base)), tail),
				suggestion: fmt.Sprintf("About %s (5%% of NLV, no more than the trading cap), so %s fits in two orders.", policyCheckMoney(policyCheckRoundDown(want/r.fx), r.ccy), fits)})
		case share > policyCheckHugeShareNLV:
			out = append(out, policyCheckHit{keys: r.keys,
				message: fmt.Sprintf("%s caps one order at %s, %s of NLV (%s): a single order may move more than half the book.",
					r.label, policyCheckMoney(r.base, base), policyCheckPct(share), policyCheckMoney(nlv, base)),
				suggestion: fmt.Sprintf("About %s (a quarter of NLV), which keeps one order material without letting it move half the book.", policyCheckMoney(policyCheckRoundDown(0.25*nlv/r.fx), r.ccy))})
		}
	}
	return out
}

func checkOrderCapSplits(c *policyCheckContext) []policyCheckHit {
	nlv, base := c.book.NetLiquidation, c.book.BaseCurrency
	largest := func(kind string) float64 {
		best := 0.0
		for _, p := range c.book.Positions {
			if p.Kind == kind {
				best = max(best, math.Abs(p.MarketValueBase))
			}
		}
		return best
	}
	var out []policyCheckHit
	report := func(keys []rpc.PolicyCheckKey, label, what string, size, capBase, fx float64, ccy string) {
		if capBase <= 0 || size <= 0 {
			return
		}
		n := int(math.Ceil(size/capBase - 1e-9))
		if n <= policyCheckMaxSplitOrders {
			return
		}
		want := policyCheckRoundUp(size / policyCheckMaxSplitOrders)
		if tradingCap, ok := c.orderCap(); ok {
			want = min(want, tradingCap)
		}
		out = append(out, policyCheckHit{keys: keys,
			message: fmt.Sprintf("%s splits %s of %s into %d orders of at most %s; each waits its own proposal cycle and approval while the rest of the risk stays on.",
				label, what, policyCheckMoney(size, base), n, policyCheckMoney(capBase, base)),
			suggestion: fmt.Sprintf("About %s, so it takes at most %d orders (no more than the trading cap).", policyCheckMoney(policyCheckRoundUp(want/fx), ccy), max(policyCheckMaxSplitOrders, int(math.Ceil(size/want-1e-9))))})
	}
	for _, cp := range c.bucketCaps() {
		switch cp.bucket {
		case "risk_reduction":
			p := c.rulebook
			trim := (p.SingleNameActPct - p.SingleNameWatchPct) / 100 * nlv
			if line := largest(policyCheckKindStock); line > p.SingleNameWatchPct/100*nlv {
				trim = max(trim, line-p.SingleNameWatchPct/100*nlv)
			}
			report(append(slices.Clone(cp.keys), c.rulebookKey("single_name_act_pct", p.SingleNameActPct), c.rulebookKey("single_name_watch_pct", p.SingleNameWatchPct)),
				"[buckets.risk_reduction]", "a trim from the issuer act level back to watch", trim, cp.base, cp.fx, cp.nativeCcy)
		case "budget_reduction":
			b := c.protection.Buckets.BudgetReduction
			if b.basis() != rpc.BudgetBasisRulebook {
				continue
			}
			t := c.rulebook.RegimeCalm
			cut := (t.PremiumBudgetActPct - t.PremiumBudgetWatchPct) / 100 * nlv
			report(append(slices.Clone(cp.keys), c.rulebookKey("regime_calm.premium_budget_act_pct", t.PremiumBudgetActPct), c.rulebookKey("regime_calm.premium_budget_watch_pct", t.PremiumBudgetWatchPct)),
				"[buckets.budget_reduction]", "the cut from the calm premium budget's act level back to watch", cut, cp.base, cp.fx, cp.nativeCcy)
		}
	}
	if tradingCap, ok := c.orderCap(); ok && c.protection.Buckets.TrailingStop.Options.Enabled {
		// A whole-line exit that lowers the underlying's absolute delta passes
		// the order cap whatever its size (owner decision 2026-10-07 08:13
		// CEST); the cap still splits an exit that does not, or whose delta
		// cannot be measured.
		capped, what := 0.0, ""
		for _, p := range c.book.Positions {
			if p.Kind != policyCheckKindOption || p.Quantity == 0 {
				continue
			}
			lowers, known, why := c.book.exitLowersAbsoluteDelta(p, math.Abs(p.Quantity), c.rulebook)
			if known && lowers {
				continue
			}
			if v := math.Abs(p.MarketValueBase); v > capped {
				capped, what = v, fmt.Sprintf("a whole-line exit of the largest option line the cap still binds (%s: %s)", p.Underlying, why)
			}
		}
		report([]rpc.PolicyCheckKey{c.tradingCapKey()}, "The order cap in force ([order_limits])", what, capped, tradingCap, 1, base)
	}
	return out
}

func checkCashReserveVsNLV(c *policyCheckContext) []policyCheckHit {
	s := c.sweep()
	if s == nil {
		return nil
	}
	nlv, base := c.book.NetLiquidation, c.book.BaseCurrency
	var keys []rpc.PolicyCheckKey
	// The reserve design: the largest of reserve_floor_base and
	// reserve_pct_nlv of NLV (planned needs are 0 today), held in the base
	// currency, which keeps the larger of its keep_cash and the reserve;
	// every other currency keeps its own keep_cash.
	design := s.ReserveFloorBase != nil || s.ReservePctNLV != nil
	reserve := 0.0
	if s.ReserveFloorBase != nil {
		reserve = *s.ReserveFloorBase
		keys = append(keys, c.protectionKey("cash.sweep", "reserve_floor_base", policyCheckMoney(*s.ReserveFloorBase, base)))
	}
	if s.ReservePctNLV != nil {
		reserve = max(reserve, *s.ReservePctNLV/100*nlv)
		keys = append(keys, c.protectionKey("cash.sweep", "reserve_pct_nlv", policyCheckNumber(*s.ReservePctNLV)))
	}
	kept, baseSeen := 0.0, false
	for _, ccy := range c.sweepCurrencies() {
		fx, ok := c.fx(ccy)
		kc, written := s.keepCash(ccy)
		if !ok {
			continue
		}
		if written {
			keys = append(keys, c.sweepKeepCashKey(ccy, kc))
		}
		if ccy == base && design {
			kept += max(kc, reserve)
			baseSeen = true
			continue
		}
		kept += kc * fx
	}
	if design && !baseSeen {
		kept += reserve
	}
	if len(keys) == 0 {
		return nil
	}
	how := "keep_cash across the swept currencies keeps back"
	if design {
		how = fmt.Sprintf("the reserve (%s, held in %s) and keep_cash in the other currencies keep back", policyCheckMoney(reserve, base), base)
	}
	share := kept / nlv
	switch {
	case share < policyCheckTinyShareNLV:
		suggestion := fmt.Sprintf("Keep at least %s (2%% of NLV, rounded up) as cash across the currencies you trade.", policyCheckMoney(policyCheckRoundUp(policyCheckTinyShareNLV*nlv), base))
		if design {
			suggestion = fmt.Sprintf("Set reserve_pct_nlv to at least 2 (%s at today's NLV), so the reserve follows the book instead of a fixed amount.", policyCheckMoney(policyCheckRoundUp(policyCheckTinyShareNLV*nlv), base))
		}
		return []policyCheckHit{{keys: keys,
			message:    fmt.Sprintf("Together %s %s, %s of NLV (%s): a margin call, an assignment or a settling buy can need more cash than that before a bill matures.", how, policyCheckMoney(kept, base), policyCheckPct(share), policyCheckMoney(nlv, base)),
			suggestion: suggestion}}
	case share > policyCheckHugeShareNLV:
		return []policyCheckHit{{keys: keys,
			message:    fmt.Sprintf("Together %s %s, %s of NLV (%s): the sweep can hardly put any idle cash to work.", how, policyCheckMoney(kept, base), policyCheckPct(share), policyCheckMoney(nlv, base)),
			suggestion: fmt.Sprintf("About %s (10%% of NLV) is a common working reserve; reserve_pct_nlv = 10 keeps it in step with the book.", policyCheckMoney(policyCheckRoundUp(0.10*nlv), base))}}
	}
	return nil
}

// sweepKeepCashKey names the keep_cash a currency uses: its own table's, or
// the bucket's.
func (c *policyCheckContext) sweepKeepCashKey(ccy string, v float64) rpc.PolicyCheckKey {
	if s := c.sweep(); s != nil {
		if t, ok := s.Currency[ccy]; ok && t.KeepCash != nil {
			return c.sweepCurrencyKey(ccy, "keep_cash", policyCheckMoney(v, ccy))
		}
	}
	return c.protectionKey("cash.sweep", "keep_cash", policyCheckMoney(v, ccy)+" (in "+ccy+")")
}

// constitutionNumbers returns the floor and declared risk capital when the
// constitution writes them in the account's base currency.
func (c *policyCheckContext) constitutionNumbers() (floor, declared *float64, ok bool) {
	k := c.constitution
	if k == nil || (k.Capital.BaseCurrency != "" && !strings.EqualFold(k.Capital.BaseCurrency, c.book.BaseCurrency)) {
		return nil, nil, false
	}
	return k.Capital.ProtectedFloor, k.Capital.DeclaredRiskCapital, true
}

func checkProtectedFloor(c *policyCheckContext) []policyCheckHit {
	floor, declared, ok := c.constitutionNumbers()
	if !ok || floor == nil {
		return nil
	}
	equity, base := c.book.NetLiquidation, c.book.BaseCurrency
	keys := []rpc.PolicyCheckKey{c.constitutionKey("capital", "protected_floor", policyCheckMoney(*floor, base)), {File: "live account", Key: "equity (NLV)", Value: policyCheckMoney(equity, base)}}
	above := equity - *floor
	if above <= 0 {
		suggest := "a floor below current equity"
		if declared != nil && *declared > 0 {
			suggest = policyCheckMoney(policyCheckRoundDown(equity-*declared), base) + " (equity less the declared risk capital)"
		}
		return []policyCheckHit{{keys: keys,
			message:    fmt.Sprintf("The protected floor %s is at or above current equity %s: effective risk capital is zero, so the drawdown ladder reads the whole budget as consumed.", policyCheckMoney(*floor, base), policyCheckMoney(equity, base)),
			suggestion: "Set protected_floor to " + suggest + "."}}
	}
	if declared == nil || *declared <= above {
		return nil
	}
	keys = append(keys, c.constitutionKey("capital", "declared_risk_capital", policyCheckMoney(*declared, base)))
	return []policyCheckHit{{keys: keys,
		message: fmt.Sprintf("Only %s of the declared risk capital %s sits above the protected floor, so every loss limit measures against the smaller figure: the drawdown ladder trips after a loss %s smaller than the declaration suggests.",
			policyCheckMoney(above, base), policyCheckMoney(*declared, base), policyCheckPct(1 - above / *declared)),
		suggestion: fmt.Sprintf("Set declared_risk_capital to %s (equity less the floor), or lower protected_floor to %s.", policyCheckMoney(policyCheckRoundDown(above), base), policyCheckMoney(policyCheckRoundDown(equity-*declared), base))}}
}

func checkDeclaredRisk(c *policyCheckContext) []policyCheckHit {
	_, declared, ok := c.constitutionNumbers()
	if !ok || declared == nil {
		return nil
	}
	nlv, base := c.book.NetLiquidation, c.book.BaseCurrency
	keys := []rpc.PolicyCheckKey{c.constitutionKey("capital", "declared_risk_capital", policyCheckMoney(*declared, base)), {File: "live account", Key: "NLV", Value: policyCheckMoney(nlv, base)}}
	switch share := *declared / nlv; {
	case share > 1:
		return []policyCheckHit{{keys: keys,
			message:    fmt.Sprintf("Declared risk capital %s is above NLV %s: you would be authorising the loss of more than the account holds, so the loss ladder can never reach its levels.", policyCheckMoney(*declared, base), policyCheckMoney(nlv, base)),
			suggestion: fmt.Sprintf("At most %s (a quarter of NLV) unless you mean to risk more.", policyCheckMoney(policyCheckRoundDown(0.25*nlv), base))}}
	case share < policyCheckTinyShareNLV:
		return []policyCheckHit{{keys: keys,
			message:    fmt.Sprintf("Declared risk capital %s is %s of NLV: ordinary daily moves consume the budget, so the drawdown warning and brake trip on noise.", policyCheckMoney(*declared, base), policyCheckPct(share)),
			suggestion: fmt.Sprintf("At least %s (5%% of NLV).", policyCheckMoney(policyCheckRoundUp(0.05*nlv), base))}}
	}
	return nil
}

func checkSweepEconomics(c *policyCheckContext) []policyCheckHit {
	s := c.sweep()
	if s == nil {
		return nil
	}
	var out []policyCheckHit
	for _, ccy := range c.sweepCurrencies() {
		cfg := s.currency(ccy)
		if !slices.ContainsFunc(cfg.Instruments, func(i string) bool { return cashSweepBillCurrency[i] == ccy }) {
			continue
		}
		a, ok := policyCheckBillAssumptions[ccy]
		if !ok {
			c.skip(fmt.Sprintf("the %s sweep economics: Canary has no bill assumption for %s", ccy, ccy))
			continue
		}
		c.assume(a.note)
		m, ok := c.sweepMinimum(ccy)
		if !ok {
			continue
		}
		fx, minNative := m.fx, m.native
		keys := append(slices.Clone(m.keys), c.sweepCurrencyKey(ccy, "min_maturity_days", fmt.Sprint(cfg.MinMaturityDays)))
		// The cash rate is the broker's own, read with the account; without
		// it the check makes no claim and assumes nothing.
		side := c.book.CashInterest[ccy]
		rate, rateReason := cashInterestRate(side, ccy)
		if rate == nil {
			c.skip(fmt.Sprintf("the %s sweep economics: rate unavailable (%s)", ccy, rateReason))
			continue
		}
		cashRate := *rate
		keys = append(keys, rpc.PolicyCheckKey{File: "broker statements (Flex Interest Details (Tiers))", Key: ccy + " cash rate, value date " + side.ValueDate, Value: policyCheckPct(cashRate) + " a year"})
		net := a.yield - cashRate
		days := float64(cfg.MinMaturityDays)
		threshold := a.minCommission
		if s.MinNetGain > 0 {
			threshold += s.MinNetGain / fx
			keys = append(keys, c.protectionKey("cash.sweep", "min_net_gain", policyCheckMoney(s.MinNetGain, c.base())))
		}
		commission := max(a.minCommission, a.pctCommission*minNative)
		interest := minNative * net * days / 365
		if interest >= commission+(threshold-a.minCommission) {
			continue
		}
		perUnit := net*days/365 - a.pctCommission
		suggestion := fmt.Sprintf("Bills do not out-earn %s cash at %d days on these assumptions; lengthen min_maturity_days or leave %s as cash.", ccy, cfg.MinMaturityDays, ccy)
		if perUnit > 0 {
			breakeven := threshold / perUnit
			want := policyCheckRoundUp(2 * breakeven)
			suggestion = fmt.Sprintf("Set min_order_notional to at least %s (%s), twice the breakeven of %s, so the commission takes at most half the interest to a %d-day bill",
				policyCheckMoney(policyCheckRoundUp(want*fx), c.base()), policyCheckMoney(want, ccy), policyCheckMoney(breakeven, ccy), cfg.MinMaturityDays)
			if m.binding == "min_tranche" {
				suggestion = fmt.Sprintf("The retired min_tranche sets the %s minimum; delete it and set min_order_notional to at least %s (%s), twice the breakeven of %s, so the commission takes at most half the interest to a %d-day bill",
					ccy, policyCheckMoney(policyCheckRoundUp(want*fx), c.base()), policyCheckMoney(want, ccy), policyCheckMoney(breakeven, ccy), cfg.MinMaturityDays)
			}
			if longer := 91.0; days < longer {
				suggestion += fmt.Sprintf("; or raise min_maturity_days: at %d days the breakeven falls to %s", int(longer), policyCheckMoney(threshold/(net*longer/365-a.pctCommission), ccy))
			}
			suggestion += "."
		}
		out = append(out, policyCheckHit{keys: keys,
			message: fmt.Sprintf("The smallest %s sweep buy, %s (%s, from %s) in a %d-day bill, earns about %s over cash: an assumed bill yield of %s a year less the broker's %s cash rate of %s (value date %s), less than the assumed %s commission: the smallest bill buy the sweep places loses money.",
				ccy, policyCheckMoney(minNative, ccy), policyCheckMoney(m.base, c.base()), m.binding, cfg.MinMaturityDays, policyCheckMoney(interest, ccy), policyCheckPct(a.yield), ccy, policyCheckPct(cashRate), side.ValueDate, policyCheckMoney(commission, ccy)),
			suggestion: suggestion})
	}
	return out
}

func checkVersionNotBumped(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	for _, src := range c.sources() {
		if c.fileStatus[src.policy] != "drift" {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{{File: src.label, Key: "policy_version", Value: "unchanged since the last edit"}},
			message:    fmt.Sprintf("%s changed on disk but its policy_version did not rise, so the daemon keeps the previous policy in force and your edit does nothing yet.", src.label),
			suggestion: "Raise policy_version by one."})
	}
	return out
}

// policyCheckDated is one dated assumption.
type policyCheckDated struct {
	key  rpc.PolicyCheckKey
	at   time.Time
	what string
}

func (c *policyCheckContext) datedAssumptions() []policyCheckDated {
	var out []policyCheckDated
	for i, intent := range c.protection.Buckets.TrailingStop.Options.DirectionalIntents {
		if intent.ExpiresAt.IsZero() {
			continue
		}
		out = append(out, policyCheckDated{key: c.protectionKey("buckets.trailing_stop.options", fmt.Sprintf("directional_intents[%d].expires_at", i), intent.ExpiresAt.UTC().Format(time.RFC3339)), at: intent.ExpiresAt,
			what: fmt.Sprintf("directional intent %d (contract %d); an expired declaration still overrides the standing defaults for that contract, so its exits stop", i, intent.ConID)})
	}
	return out
}

func checkDatedExpired(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	for _, d := range c.datedAssumptions() {
		if d.at.After(c.now) {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{d.key},
			message:    fmt.Sprintf("This date has passed and with it %s.", d.what),
			suggestion: "Review the assumption and write a new date, or delete the entry."})
	}
	return out
}

func checkDatedExpiring(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	for _, d := range c.datedAssumptions() {
		if !d.at.After(c.now) || d.at.Sub(c.now) > policyCheckExpiringWithin {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{d.key},
			message: fmt.Sprintf("This date ends in %d days, and with it %s.", int(math.Ceil(d.at.Sub(c.now).Hours()/24)), d.what)})
	}
	return out
}

func checkFileUnreviewed(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	for _, src := range c.sources() {
		if src.review != rpc.PolicyReviewUnreviewed {
			continue
		}
		msg := fmt.Sprintf("%s still says \"Canary defaults, not yet reviewed\": every surface reports its limits as Canary's, not yours.", src.label)
		if src.policy == PolicyFileRulebook {
			changed := rulebookValuesChanged(c.rulebook)
			if len(changed) > 0 {
				verb := "differ"
				if len(changed) == 1 {
					verb = "differs"
				}
				msg = fmt.Sprintf("%s still says \"Canary defaults, not yet reviewed\", yet %d of its limits %s from Canary's defaults (%s): it reads as unreviewed although you have edited it.",
					src.label, len(changed), verb, strings.Join(changed, ", "))
			} else {
				msg = fmt.Sprintf("%s still says \"Canary defaults, not yet reviewed\" and every limit equals Canary's compiled default: none of these numbers has been chosen for this book.", src.label)
			}
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{{File: src.label, Key: "header", Value: "Canary defaults, not yet reviewed"}}, message: msg,
			suggestion: "Review the limits against your book (this check's warnings are a start), then delete the header line."})
	}
	return out
}

// rulebookValuesChanged lists the Rulebook keys whose value differs from
// Canary's compiled default.
func rulebookValuesChanged(p risk.RulebookPolicy) []string {
	got, def := rulebookPolicyValues(p), rulebookPolicyValues(risk.DefaultRulebookPolicy())
	var out []string
	for _, k := range slices.Sorted(maps.Keys(got)) {
		switch k {
		case "kind", "schema_version", "policy_id", "policy_version", "earnings_stale_days", "issuer_groups", "clusters", "modes", "hedge_symbols":
			continue
		}
		if fmt.Sprint(got[k]) != fmt.Sprint(def[k]) {
			out = append(out, k)
		}
	}
	return out
}

func checkCompiledDefaults(c *policyCheckContext) []policyCheckHit {
	var out []policyCheckHit
	s := c.sweep()
	if s == nil {
		return out
	}
	// Since the reserve design (2026-10-05) a sweep number missing from the
	// file holds the sweep; the ensure step at daemon start writes it.
	if missing := s.missingNumbers(); len(missing) > 0 {
		var keys []rpc.PolicyCheckKey
		for _, key := range missing {
			keys = append(keys, c.protectionKey("cash.sweep", key, "not written"))
		}
		out = append(out, policyCheckHit{keys: keys,
			message:    "The cash sweep holds until these numbers are written in the policy file; Canary reads them from the file only.",
			suggestion: "Run canary restart: at start the daemon writes each absent number at Canary's default after a backup. A number written as 0 counts as missing; write your own value with a higher policy_version."})
	}
	return out
}

func checkSweepExempt(c *policyCheckContext) []policyCheckHit {
	if c.sweep() == nil || !c.sweepExempt() {
		return nil
	}
	capBase, keys, ok := c.sweepCapBase()
	exempt := c.protectionKey("cash.sweep", "bills_exempt_from_trading_max_notional", "true")
	tradingCap, capOK := c.orderCap()
	if !capOK {
		return nil
	}
	if !ok || capBase <= tradingCap {
		return []policyCheckHit{{keys: []rpc.PolicyCheckKey{exempt},
			message: "Bill orders are declared exempt from the order cap in force, but the sweep's cap in force is within it, so the exemption is not used.",
			screen:  "The sweep's largest order is within the order cap now, so this switch changes nothing."}}
	}
	return []policyCheckHit{{keys: append(append(keys, exempt), c.tradingCapKey()),
		// Whole units, as the cash settings facts show the same two caps. A
		// delta-reducing stock or ETF sale passes the order cap too, so only
		// orders that open or add keep it (delta_reduction.go).
		message: fmt.Sprintf("The sweep's cap in force of %s is above the order cap in force of %s. That is intended: bills may pass the order cap up to the sweep's cap, while orders that open or add, the fallback ETF buy and conversions keep it.", policyCheckMoney(math.Round(capBase), c.base()), policyCheckMoney(math.Round(tradingCap), c.base())),
		screen:  fmt.Sprintf("Bill orders may go up to %s; all other sweep and leveling orders stay within the %s order cap.", cashPolicyMoney(capBase, c.base()), cashPolicyMoney(tradingCap, c.base()))}}
}

// checkSweepNothingToBuy reports an enabled sweep with a currency that has
// nothing to buy under the planner's own rules: the first instrument it can
// plan with (cashSweepPlanInvest) is a bill other than US Treasury bills and
// no isins are listed, which cashSweepResolveCurrency reads as
// universe_unavailable before any search; the ETF fallback follows a
// completed search of the listed bills, so it never applies to an empty
// list. A currency declared none is kept as cash on purpose, and USD bills
// come from TreasuryDirect's list.
func checkSweepNothingToBuy(c *policyCheckContext) []policyCheckHit {
	s := c.sweep()
	if s == nil {
		return nil
	}
	keys := []rpc.PolicyCheckKey{c.protectionKey("cash.sweep", "enabled", "true")}
	var gaps, tables []string
	etf := false
	for _, ccy := range c.sweepCurrencies() {
		cfg := s.currency(ccy)
		plannable := cashSweepPlannable(cfg)
		if len(plannable) == 0 || !cashSweepIsBill(plannable[0]) || plannable[0] == cashSweepInstrumentUSTBill || len(cfg.ISINs) > 0 {
			continue
		}
		gaps, tables = append(gaps, ccy), append(tables, "[cash.sweep.currency."+ccy+"]")
		keys = append(keys, c.sweepCurrencyKey(ccy, "isins", "none listed"))
		etf = etf || slices.ContainsFunc(plannable, func(i string) bool { return !cashSweepIsBill(i) }) || (cfg.Fallback == cashSweepInstrumentETF && len(cfg.missingNumbers()) == 0)
	}
	if len(gaps) == 0 {
		return nil
	}
	has, them, they, stay := "have", "them", "they", "stay"
	if len(gaps) == 1 {
		has, them, they, stay = "has", "it", "it", "stays"
	}
	// With a usable ETF declared the words say why it does not help.
	noETF, screenETF, screenWhy := " and no ETF with its symbol and exchange is declared", " or fallback ETF", ""
	if etf {
		noETF, screenETF, screenWhy = "; an ETF is bought only after a search of the listed bills finds none", "", ", and an ETF is bought only after a search of the listed bills finds none"
	}
	return []policyCheckHit{{keys: keys,
		message: fmt.Sprintf("[cash.sweep] is enabled, but %s %s nothing to buy: no isins are listed in %s%s, so the sweep reads universe_unavailable there and the cash above the float stays cash.",
			cashPolicyList(gaps), has, cashPolicyJoin(tables, "or"), noETF),
		suggestion: "List the bills the sweep may buy in isins (DE… de_bubill and FR… fr_btf for EUR, GB… uk_tbill for GBP, CA… ca_tbill for CAD), or set instruments = [\"none\"] for a currency you keep as cash on purpose.",
		screen:     fmt.Sprintf("Nothing to buy in %s: the policy file lists no bills%s for %s%s, so %s %s in cash.", cashPolicyJoin(gaps, "or"), screenETF, them, screenWhy, they, stay)}}
}

// checkSweepBuysWhileBorrowed reports a sweep allowed to buy bills while a
// currency is borrowed (owner decision 2026-10-05 21:24 CEST): margin
// interest on the debit usually costs more than the bill earns.
func checkSweepBuysWhileBorrowed(c *policyCheckContext) []policyCheckHit {
	s := c.sweep()
	if s == nil || s.NoBuyWhileBorrowed == nil || *s.NoBuyWhileBorrowed || c.book == nil {
		return nil
	}
	var borrowed []string
	for _, ccy := range slices.Sorted(maps.Keys(c.book.Cash)) {
		if cash := c.book.Cash[ccy]; finiteProtectionOptionPolicyValue(cash) && cash < -rpc.CashSweepBorrowedToleranceUnits {
			borrowed = append(borrowed, cashSweepSignedMoney(cash, ccy))
		}
	}
	if len(borrowed) == 0 {
		return nil
	}
	return []policyCheckHit{{keys: []rpc.PolicyCheckKey{c.protectionKey("cash.sweep", "no_buy_while_borrowed", "false")},
		message:    fmt.Sprintf("The account is borrowing (%s), and no_buy_while_borrowed = false lets the sweep buy bills meanwhile; margin interest on the debit usually costs more than a bill earns.", strings.Join(borrowed, ", ")),
		suggestion: "Set no_buy_while_borrowed = true in [cash.sweep] and raise policy_version; repay the debit by converting or depositing (the sweep never converts)."}}
}

// policyCheckDeref reads an optional policy number; an unwritten key reads 0.
func policyCheckDeref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// checkOrderLimitsMissing reports an [order_limits] table the trading gate
// cannot use: a key not written, or no constitution at all.
func checkOrderLimitsMissing(c *policyCheckContext) []policyCheckHit {
	l := c.orderLimits
	if l.Complete && l.BondMaturityUnset && l.Unavailable == "" {
		return []policyCheckHit{{keys: []rpc.PolicyCheckKey{{File: c.constitutionSrc.label, Key: "[order_limits]." + risk.OrderLimitMaxBondMaturityYears, Value: "not written"}},
			message:    "risk-policy.toml [order_limits] does not write max_bond_maturity_years, so the trading gate refuses every bond buy; other orders are judged as usual.",
			suggestion: "Run canary restart: at start the daemon writes the owner's 30-year limit after a backup. Or write the key with a higher policy_version."}}
	}
	if l.Complete {
		return nil
	}
	var keys []rpc.PolicyCheckKey
	for _, k := range l.Missing {
		keys = append(keys, rpc.PolicyCheckKey{File: c.constitutionSrc.label, Key: "[order_limits]." + strings.TrimPrefix(k, risk.OrderLimitsTable+"."), Value: "not written"})
	}
	why := l.Unavailable
	if why == "" {
		why = "risk-policy.toml [order_limits] does not write " + strings.Join(l.Missing, ", ")
	}
	return []policyCheckHit{{keys: keys,
		message:    strings.ToUpper(why[:1]) + why[1:] + ", so the trading gate refuses every order preview.",
		suggestion: "Run canary restart: at start the daemon writes today's effective gates from config.toml and the scaled cap after a backup. Or write the keys with a higher policy_version."}}
}

// checkRetiredTradingGates warns while config.toml [trading] still carries a
// retired order gate whose value differs from [order_limits], which decides.
func checkRetiredTradingGates(c *policyCheckContext) []policyCheckHit {
	var o risk.ConstitutionOrderLimits
	if c.constitution != nil && c.constitution.OrderLimits != nil {
		o = *c.constitution.OrderLimits
	}
	t := c.trading
	type gate struct {
		config, policy   string
		configV, policyV string
		differs          bool
	}
	var gates []gate
	if t.MaxNotional != nil && o.MaxOrderFloorBase != nil {
		gates = append(gates, gate{"max_notional", "max_order_floor_base", policyCheckMoney(*t.MaxNotional, c.base()), policyCheckMoney(*o.MaxOrderFloorBase, c.base()), *t.MaxNotional != *o.MaxOrderFloorBase})
	}
	if t.MaxOptionContracts != nil && o.MaxOptionContracts != nil {
		gates = append(gates, gate{"max_option_contracts", "max_option_contracts", strconv.Itoa(*t.MaxOptionContracts), strconv.Itoa(*o.MaxOptionContracts), *t.MaxOptionContracts != *o.MaxOptionContracts})
	}
	if t.AllowStockShort != nil && o.AllowStockShort != nil {
		gates = append(gates, gate{"allow_stock_short", "allow_stock_short", strconv.FormatBool(*t.AllowStockShort), strconv.FormatBool(*o.AllowStockShort), *t.AllowStockShort != *o.AllowStockShort})
	}
	if t.AllowOptionSellToOpen != nil && o.AllowOptionSellToOpen != nil {
		gates = append(gates, gate{"allow_option_sell_to_open", "allow_option_sell_to_open", strconv.FormatBool(*t.AllowOptionSellToOpen), strconv.FormatBool(*o.AllowOptionSellToOpen), *t.AllowOptionSellToOpen != *o.AllowOptionSellToOpen})
	}
	var out []policyCheckHit
	for _, g := range gates {
		if !g.differs {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{{File: c.config, Key: "[trading]." + g.config, Value: g.configV}, {File: c.constitutionSrc.label, Key: "[order_limits]." + g.policy, Value: g.policyV}},
			message:    fmt.Sprintf("[trading].%s = %s is retired and no longer read; [order_limits].%s = %s decides. A reader of config.toml sees a limit that is not in force.", g.config, g.configV, g.policy, g.policyV),
			suggestion: fmt.Sprintf("Delete %s from [trading] in %s; the order limits live in the risk constitution only.", g.config, c.config)})
	}
	return out
}

// checkRetiredCashInterestKeys warns while a sweep currency table still
// writes cash_interest_rate_upper or cash_interest_valid_through. Both are
// retired (owner decision 2026-10-11 14:07 CEST: the cash rate is the
// broker's own, from the Flex statement's Interest Details (Tiers) section)
// and nothing reads them, so a reader of the file sees a rate that is not
// in force.
func checkRetiredCashInterestKeys(c *policyCheckContext) []policyCheckHit {
	s := c.protection.Cash.Sweep
	if s == nil {
		return nil
	}
	var out []policyCheckHit
	for _, ccy := range slices.Sorted(maps.Keys(s.Currency)) {
		cfg := s.Currency[ccy]
		var keys []rpc.PolicyCheckKey
		if cashSweepCurrencyDefined(c.protectionMD, ccy, "cash_interest_rate_upper") {
			keys = append(keys, c.sweepCurrencyKey(ccy, "cash_interest_rate_upper", policyCheckNumber(policyCheckDeref(cfg.CashInterestRateUpper))))
		}
		if cashSweepCurrencyDefined(c.protectionMD, ccy, "cash_interest_valid_through") {
			keys = append(keys, c.sweepCurrencyKey(ccy, "cash_interest_valid_through", string(cfg.CashInterestValidThrough)))
		}
		if len(keys) == 0 {
			continue
		}
		out = append(out, policyCheckHit{keys: keys,
			message: fmt.Sprintf("[cash.sweep.currency.%s] still writes %s, retired and no longer read: the %s cash rate the sweep's economics and this check use is the broker's own, from the Flex statement's Interest Details (Tiers) section. A reader of the file sees a rate that is not in force.",
				ccy, policyCheckKeyNames(keys), ccy),
			suggestion: fmt.Sprintf("Delete %s from [cash.sweep.currency.%s].", policyCheckKeyNames(keys), ccy)})
	}
	return out
}

// policyCheckKeyNames lists the bare key names of hits in one table.
func policyCheckKeyNames(keys []rpc.PolicyCheckKey) string {
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		names = append(names, k.Key[strings.LastIndex(k.Key, ".")+1:])
	}
	return strings.Join(names, " and ")
}

// checkLevelingDebitInsideBand reports a margin loan leveling leaves alone
// because it sits inside the band: it keeps paying debit interest, and while
// no_buy_while_borrowed holds the sweep's bill buys for any debit beyond one
// unit, nothing is proposed to clear it.
func checkLevelingDebitInsideBand(c *policyCheckContext) []policyCheckHit {
	l := c.protection.Cash.Leveling
	if !l.enabled() || l.TriggerBase == nil || c.book == nil {
		return nil
	}
	sweepHolds := ""
	if s := c.sweep(); s.enabled() && s.noBuyWhileBorrowed() {
		sweepHolds = " Meanwhile no_buy_while_borrowed holds the sweep's bill buys."
	}
	var out []policyCheckHit
	for _, ccy := range slices.Sorted(maps.Keys(c.book.Cash)) {
		cash := c.book.Cash[ccy]
		rate, ok := c.fx(ccy)
		if !ok || l.deliberateCarry(ccy) || !finiteProtectionOptionPolicyValue(cash) || cash >= -rpc.CashSweepBorrowedToleranceUnits {
			continue
		}
		debit := -cash * rate
		if debit > *l.TriggerBase {
			continue
		}
		out = append(out, policyCheckHit{keys: []rpc.PolicyCheckKey{c.protectionKey("cash.leveling", "trigger_base", policyCheckNumber(*l.TriggerBase))},
			message: fmt.Sprintf("%s cash is %s (%s), inside the %s band: leveling does not convert it, so it stays a margin loan and pays debit interest.%s",
				ccy, policyCheckMoney(cash, ccy), policyCheckMoney(-debit, c.base()), policyCheckMoney(*l.TriggerBase, c.base()), sweepHolds),
			suggestion: fmt.Sprintf("Convert it yourself, lower trigger_base below %s, or set deliberate_carry = true for %s if you keep it borrowed on purpose.", policyCheckMoney(policyCheckRoundDown(debit), c.base()), ccy)})
	}
	return out
}

// checkMandateKeys reads the [mandate] table against itself.
func checkMandateKeys(c *policyCheckContext) []policyCheckHit {
	k := c.constitution
	if k == nil || k.Mandate == nil {
		return nil
	}
	m := k.Mandate
	var hits []policyCheckHit
	if m.MaxLossPct != nil && m.VolTargetPct != nil && *m.VolTargetPct > *m.MaxLossPct {
		hits = append(hits, policyCheckHit{keys: []rpc.PolicyCheckKey{c.constitutionKey("mandate", "vol_target_pct", policyCheckPct(*m.VolTargetPct/100)), c.constitutionKey("mandate", "max_loss_pct", policyCheckPct(*m.MaxLossPct/100))},
			message:    fmt.Sprintf("The volatility target %s a year is above the maximum loss %s: one ordinary year of the budgeted volatility can lose more than the mandate tolerates.", policyCheckPct(*m.VolTargetPct/100), policyCheckPct(*m.MaxLossPct/100)),
			suggestion: fmt.Sprintf("Set vol_target_pct to %s (half the maximum loss, the owner's rule of 2026-10-14).", policyCheckPct(*m.MaxLossPct/200))})
	}
	if m.Sleeves != nil && m.VolTargetPct != nil {
		for _, sl := range []struct {
			key string
			v   *float64
		}{{"owner_vol_pct", m.Sleeves.OwnerVolPct}, {"core_vol_pct", m.Sleeves.CoreVolPct}, {"overlay_vol_pct", m.Sleeves.OverlayVolPct}} {
			if sl.v != nil && *sl.v > *m.VolTargetPct {
				hits = append(hits, policyCheckHit{keys: []rpc.PolicyCheckKey{c.constitutionKey("mandate.sleeves", sl.key, policyCheckPct(*sl.v/100)), c.constitutionKey("mandate", "vol_target_pct", policyCheckPct(*m.VolTargetPct/100))},
					message:    fmt.Sprintf("The sleeve share %s = %s is above the whole book's volatility target %s, so that sleeve alone could use more than the budget.", sl.key, policyCheckPct(*sl.v/100), policyCheckPct(*m.VolTargetPct/100)),
					suggestion: "Set the sleeve at or below vol_target_pct."})
			}
		}
	}
	if start, ok := m.MandateStart(); ok && start.After(c.now) {
		hits = append(hits, policyCheckHit{keys: []rpc.PolicyCheckKey{c.constitutionKey("mandate", "started_at", m.StartedAt)},
			message:    fmt.Sprintf("The mandate starts on %s, after today: no observation seeds the high-water mark until then, so the verdict reads unknown and every risk-adding order is refused.", m.StartedAt),
			suggestion: "Set started_at to today or an earlier date."})
	}
	return hits
}

// checkIndexHedgeUnplaceable says, while the mandate is written, that the
// index hedge cannot be placed until [mandate.index_hedge] max_contracts is
// (owner decision 2026-10-28 20:07 CET: the table's presence is the
// permission). The plan still prices it.
func checkIndexHedgeUnplaceable(c *policyCheckContext) []policyCheckHit {
	k := c.constitution
	if k == nil || k.Mandate == nil {
		return nil
	}
	if _, why := k.Mandate.IndexHedgeMaxContracts(); why != "" {
		return []policyCheckHit{{keys: []rpc.PolicyCheckKey{c.constitutionKey("mandate.index_hedge", "max_contracts", "unwritten")},
			message:    "Placing the Reduce index hedge is refused: " + why + ". The plan (`canary proposals reduce --portfolio --mode hedge --plan`) still prices it.",
			suggestion: "Write [mandate.index_hedge] max_contracts, the most Micro S&P contracts one hedge may hold (a hard stop, never the target), with a higher policy_version, when you want the hedge placeable."}}
	}
	return nil
}

// checkMandateRealisedDrawdown reads the risk base's drawdown from its
// high-water mark against the maximum loss.
func checkMandateRealisedDrawdown(c *policyCheckContext) []policyCheckHit {
	k := c.constitution
	if k == nil || k.Mandate == nil || k.Mandate.MaxLossPct == nil || c.mandate == nil {
		return nil
	}
	maxLoss := *k.Mandate.MaxLossPct
	keys := []rpc.PolicyCheckKey{c.constitutionKey("mandate", "max_loss_pct", policyCheckPct(maxLoss/100))}
	if !c.mandate.Known {
		return []policyCheckHit{{keys: keys,
			message:    "The mandate's capital state cannot be measured: " + nonEmptyString(c.mandate.Reason, "no reason given") + ". While it cannot, the verdict reads unknown and every risk-adding order is refused.",
			suggestion: "Read `canary mandate` for the missing evidence; a fresh account reading or the written keys usually settle it."}}
	}
	if c.mandate.DrawdownPct < maxLoss/2 {
		return nil
	}
	keys = append(keys, rpc.PolicyCheckKey{File: "daemon state", Key: "mandate drawdown", Value: policyCheckPct(c.mandate.DrawdownPct / 100)})
	return []policyCheckHit{{keys: keys,
		message: fmt.Sprintf("The risk base is %s below its high-water mark, %s of the mandate's maximum loss %s: the room left is %s, so the volatility budget is %s of its full size.",
			policyCheckPct(c.mandate.DrawdownPct/100), policyCheckPct(c.mandate.DrawdownPct/maxLoss), policyCheckPct(maxLoss/100), policyCheckPct(c.mandate.Room), policyCheckPct(c.mandate.Room)),
		suggestion: "No key to change: the budget shrinks with the room by design. Reduce exposure, or decide a new start if the loss has been accepted."}}
}

// checkMandateRealisedVolatility reads the risk base's realised volatility
// against the target: above 1.25 times the target the verdict would read
// reduce on the realised figure alone.
func checkMandateRealisedVolatility(c *policyCheckContext) []policyCheckHit {
	k := c.constitution
	if k == nil || k.Mandate == nil || k.Mandate.VolTargetPct == nil || c.mandate == nil {
		return nil
	}
	target := *k.Mandate.VolTargetPct
	limit := target * 1.25
	var over []string
	var keys []rpc.PolicyCheckKey
	for _, w := range []struct {
		days int
		v    *float64
	}{{20, c.mandate.Vol20Pct}, {60, c.mandate.Vol60Pct}} {
		if w.v == nil {
			continue
		}
		keys = append(keys, rpc.PolicyCheckKey{File: "daemon state", Key: fmt.Sprintf("realised volatility (%d days)", w.days), Value: policyCheckPct(*w.v / 100)})
		if *w.v > limit {
			over = append(over, fmt.Sprintf("%s over %d days", policyCheckPct(*w.v/100), w.days))
		}
	}
	if len(over) == 0 {
		return nil
	}
	keys = append(keys, c.constitutionKey("mandate", "vol_target_pct", policyCheckPct(target/100)))
	return []policyCheckHit{{keys: keys,
		message:    fmt.Sprintf("The risk base's realised volatility (%s, annualised) is above 1.25 times the target %s: the book has been moving more than the budget allows for, whatever the ex-ante measure says.", strings.Join(over, ", "), policyCheckPct(target/100)),
		suggestion: "Reduce exposure until the realised figure is inside the target, or revise the target with a higher policy_version."}}
}
