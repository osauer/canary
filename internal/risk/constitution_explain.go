// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"fmt"
	"strconv"
	"time"
)

// ConstitutionLimit is one row of the generated human view (`canary policy
// show --explain`): a limit key, its effective value, what it means in
// plain English, where the value came from, and its enforcement class.
// Observation and override columns are overlaid by the daemon; this layer
// is pure policy so every surface renders identical meanings.
type ConstitutionLimit struct {
	Key         string `json:"key"`
	Value       string `json:"value"`
	Meaning     string `json:"meaning"`
	Source      string `json:"source"`      // file | default | unapproved
	Enforcement string `json:"enforcement"` // advisory | shadow | hard | structural
}

// ConstitutionLimits renders every material limit and governance field of
// the constitution. A nil policy (no file) yields the same rows with every
// value unapproved, so the view never hides what is missing.
func ConstitutionLimits(c *Constitution) []ConstitutionLimit {
	get := func(key, value, source, meaning, enforcement string) ConstitutionLimit {
		return ConstitutionLimit{Key: key, Value: value, Meaning: meaning, Source: source, Enforcement: enforcement}
	}
	str := func(present bool, render func() string) (string, string) {
		if !present {
			return "unapproved", "unapproved"
		}
		return render(), "file"
	}

	var (
		cur      = ""
		floor    *float64
		declared *float64
		eqAge    *int
		recAge   *int
		warn     *float64
		block    *float64
		enfc     = EnforcementShadow
		enfSrc   = "unapproved"
		release  = DrawdownReleaseManual
		relSrc   = "unapproved"
		ovh      *int
		rTolP    *float64
		rTolM    *float64
		rDateW   *int
		rAge     *int
		rEqDiv   *float64
	)
	if c != nil {
		cur = c.Capital.BaseCurrency
		floor = c.Capital.ProtectedFloor
		declared = c.Capital.DeclaredRiskCapital
		eqAge = c.Capital.MaxEquityAgeMinutes
		recAge = c.Capital.MaxUnreconciledDays
		warn = c.Drawdown.WarnConsumedPct
		block = c.Drawdown.BlockConsumedPct
		enfc = c.EffectiveBlockEnforcement()
		if c.Drawdown.BlockEnforcement == "" {
			enfSrc = "default"
		} else {
			enfSrc = "file"
		}
		release, relSrc = c.EffectiveDrawdownRelease(), "file"
		if c.Drawdown.Release == "" {
			relSrc = "default"
		}
		ovh = c.Override.MaxDurationHours
		rTolP = c.Recon.AmountTolerancePct
		rTolM = c.Recon.AmountToleranceMin
		rDateW = c.Recon.DateWindowBusinessDays
		rAge = c.Recon.MaxReportAgeDays
		rEqDiv = c.Recon.MaxEquityDivergencePct
	}

	money := func(v *float64) (string, string) {
		return str(v != nil, func() string { return fmt.Sprintf("%.2f %s", *v, nonEmpty(cur, "base")) })
	}
	pct := func(v *float64) (string, string) {
		return str(v != nil, func() string { return strconv.FormatFloat(*v, 'f', -1, 64) + "%" })
	}
	num := func(v *int, unit string) (string, string) {
		return str(v != nil, func() string { return strconv.Itoa(*v) + " " + unit })
	}

	curVal, curSrc := str(cur != "", func() string { return cur })
	floorVal, floorSrc := money(floor)
	declVal, declSrc := money(declared)
	eqVal, eqSrc := num(eqAge, "minutes")
	recVal, recSrc := num(recAge, "days")
	warnVal, warnSrc := pct(warn)
	blockVal, blockSrc := pct(block)
	ovhVal, ovhSrc := num(ovh, "hours")

	reconcileMeaning := "How long the declared capital-event ledger may go without a human reconcile attestation before the state counts as unreconciled. Same posture as equity staleness."
	if c != nil && c.Semantics().StatementReconciliation {
		reconcileMeaning = "How many days may pass without reconcile evidence — either an automatic clean-report extension or a human sign-off — before the state counts as unreconciled. Same posture as equity staleness."
	}
	rows := []ConstitutionLimit{
		get("capital.base_currency", curVal, curSrc,
			"Currency every capital number in this policy is stated in; must match the account base currency.", "structural"),
		get("capital.protected_floor", floorVal, floorSrc,
			"Account equity that is never risk capital. A policy boundary inside the account, not a broker segregation: it bounds authorized risk, it cannot stop a gap.", "advisory"),
		get("capital.declared_risk_capital", declVal, declSrc,
			"The money you have deliberately authorized to be at risk. Effective risk capital = min(this, equity − protected floor). Deposits and profits never raise it; only a fingerprinted policy revision does.", "advisory"),
		get("capital.max_equity_age_minutes", eqVal, eqSrc,
			"How old the last equity observation may be before the capital state counts as stale. With an accepted policy, stale capital evidence refuses risk-adding orders through the drawdown brake.", "advisory"),
		get("capital.max_unreconciled_days", recVal, recSrc,
			reconcileMeaning, "advisory"),
		get("drawdown.warn_consumed_pct", warnVal, warnSrc,
			"Advisory tier: when losses from the cash-flow-adjusted peak consume this share of declared risk capital, surfaces warn and risk-increasing previews carry an advisory cause. Self-clearing on recovery.", "advisory"),
		get("drawdown.block_consumed_pct", blockVal, blockSrc,
			"Block tier: at this consumed share the breach latches in daemon state and every risk-adding order is refused until it clears; reductions, closes, cancels and policy-classified hedges stay open. How it clears follows drawdown.release.", enfc),
		get("drawdown.release", release, relSrc,
			"How a latched brake clears. manual (default): only canary policy reset-drawdown, which rebases the peak. automatic: also when fresh, verified drawdown falls below the block threshold, keeping the peak and loss history. Missing or stale evidence never releases it.", "advisory"),
		get("drawdown.block_enforcement", enfc, enfSrc,
			"Enforcement class of the block tier: hard, the only class since 2026-10-09 (an engaged brake is a block). Stale capital evidence refuses risk-adding orders too. The shadow and advisory classes are retired.", "structural"),
		get("override.max_duration_hours", ovhVal, ovhSrc,
			"Longest lifetime of a one-shot override. Overrides are human-only, name one control, require a reason, are journaled with the policy fingerprint, and expire on their own.", "advisory"),
	}
	rows = append(rows, orderLimitRows(c, cur, get, str)...)
	rows = append(rows, portfolioPlanLimits(c)...)
	rows = append(rows, mandateLimits(c, get, pct, money)...)
	if c != nil && c.PositionAdd != nil {
		stock, stockSource := pct(c.PositionAdd.MaxStockPctNLV)
		name, nameSource := pct(c.PositionAdd.MaxUnderlyingStockPctNLV)
		admission, admissionSource := str(c.PositionAdd.AdmissionContract != "", func() string { return c.PositionAdd.AdmissionContract })
		rows = append(rows,
			get("position_add.admission_contract", admission, admissionSource, "Explicit approval of stock-entry-v1: Rulebook rules 1, 12, 15, 16, 17, 18 and 19 become hard admission checks for all long-stock increases, including ordinary orders. A size Canary chooses must leave each in its pass band; an exact quantity you give is held only when one of them cannot be measured, and is warned otherwise. Rule 15 holds only an add that moves net exposure further from zero. Rules 8 and 14 warn and never hold; rule 3, the option premium budget, does not apply to a stock buy. Display modes do not disable them. Allocation values alone do not activate admission.", "hard"),
			get("position_add.max_stock_pct_nlv", stock, stockSource, "Maximum stock market value, including pending purchases, as a share of current account net liquidation. Requires a separately approved admission_contract to activate stock entry checks.", "hard"),
			get("position_add.max_underlying_stock_pct_nlv", name, nameSource, "Maximum stock market value in the selected underlying as a share of current net liquidation. Existing options also consume the separate issuer loss and risk-capital budgets.", "hard"))
	}
	rTolPVal, rTolPSrc := pct(rTolP)
	rTolMVal, rTolMSrc := money(rTolM)
	rDateWVal, rDateWSrc := num(rDateW, "business days")
	rAgeVal, rAgeSrc := num(rAge, "days")
	rows = append(rows,
		get("recon.amount_tolerance_pct", rTolPVal, rTolPSrc,
			"How far a statement flow and a declared event may differ in amount and still match, as a share of the statement amount. Differences beyond max(this, the minimum below) become exceptions.", "advisory"),
		get("recon.amount_tolerance_min", rTolMVal, rTolMSrc,
			"Absolute floor of the amount tolerance, so small flows are not held to sub-cent precision while FX conversion noise stays inside the match.", "advisory"),
		get("recon.date_window_business_days", rDateWVal, rDateWSrc,
			"How many weekdays the statement value date and the declared effective date may sit apart before the pair is a date exception. Guards the late-deposit peak correction against wrong dates.", "advisory"),
		get("recon.max_report_age_days", rAgeVal, rAgeSrc,
			"How old the newest ingested statement may be for a recon report to back a reconcile sign-off. Older data means the sign-off would attest to a week nobody has seen.", "advisory"),
	)
	if c == nil || c.Semantics().StatementReconciliation {
		rEqDivVal, rEqDivSrc := pct(rEqDiv)
		rows = append(rows, get("recon.max_equity_divergence_pct", rEqDivVal, rEqDivSrc,
			"Largest absolute same-day difference allowed between broker statement equity and the runtime observation before a clean report may extend the reconcile clock automatically.", "advisory"))
	}
	for _, a := range []struct {
		key   string
		class string
	}{
		{"cadence.morning", artefactClass(c, func(cc *Constitution) string { return cc.Cadence.Morning.Class })},
		{"cadence.eod", artefactClass(c, func(cc *Constitution) string { return cc.Cadence.EOD.Class })},
		{"cadence.weekly", artefactClass(c, func(cc *Constitution) string { return cc.Cadence.Weekly.Class })},
	} {
		val, src := "undeclared", "unapproved"
		if a.class != "" {
			val, src = a.class, "file"
		}
		rows = append(rows, get(a.key+".class", val, src,
			"Legacy v2 cadence declaration retained for policy-file compatibility. Canary v3 has no manual completion or acknowledgement surface.", "advisory"))
	}
	if c == nil || c.Semantics().ProcessReminders {
		var timezone, monthlyClass, monthlyTime *string
		var warningDays, monthlyDay *int
		if c != nil {
			if c.Cadence.Nudges != nil {
				timezone = c.Cadence.Nudges.Timezone
				warningDays = c.Cadence.Nudges.ReconcileWarningDays
			}
			if c.Cadence.Monthly != nil {
				monthlyClass = c.Cadence.Monthly.Class
				monthlyDay = c.Cadence.Monthly.DayOfMonth
				monthlyTime = c.Cadence.Monthly.NudgeAtLocal
			}
		}
		stringValue := func(value *string) (string, string) {
			return str(value != nil, func() string { return *value })
		}
		timezoneValue, timezoneSource := stringValue(timezone)
		if timezone == nil {
			timezoneValue, timezoneSource = time.Local.String(), "machine"
		}
		warningValue, warningSource := num(warningDays, "days")
		if warningDays == nil {
			warningValue, warningSource = fmt.Sprintf("%d days", DefaultReconcileWarningDays), "default"
		}
		classValue, classSource := stringValue(monthlyClass)
		if monthlyClass == nil {
			classValue, classSource = EnforcementAdvisory, "default"
		}
		dayValue, daySource := num(monthlyDay, "working day of month")
		if monthlyDay == nil {
			dayValue, daySource = fmt.Sprintf("%d working day of month", DefaultMonthlyPulseWorkingDay), "default"
		}
		timeValue, timeSource := stringValue(monthlyTime)
		if monthlyTime == nil {
			timeValue, timeSource = DefaultMonthlyPulseAtLocal, "default"
		}
		signoffValue, signoffSource := "false", "default"
		if c != nil && c.Inventory.RequireSignoff != nil {
			signoffValue, signoffSource = strconv.FormatBool(*c.Inventory.RequireSignoff), "file"
		}
		rows = append(rows,
			get("inventory.require_signoff", signoffValue, signoffSource,
				"Whether a sibling-policy version change (rulebook, protection, stress) blocks governance evidence until the [inventory] pin is updated. Off: pins are informational; a changed sibling is disclosed but neither flags attention nor blocks the monthly pulse. Regulated desks set true to require the explicit pin sign-off.", "advisory"),
			get("cadence.nudges.timezone", timezoneValue, timezoneSource,
				"Clock cadence months and scheduled nudge instants are derived in. The machine's local timezone unless the file authors an override.", "structural"),
			get("cadence.nudges.reconcile_warning_days", warningValue, warningSource,
				"Rolling 24-hour days before the reconciliation deadline when the due-soon advisory begins. Overdue begins only after the deadline. Defaults in code; the file key overrides.", "advisory"),
			get("cadence.monthly.class", classValue, classSource,
				"Enforcement class of the monthly pulse. Policy version 4 accepts advisory only.", "structural"),
			get("cadence.monthly.day_of_month", dayValue, daySource,
				"Nth working day of the month (Monday through Friday, weeks starting Monday) when the monthly pulse becomes due; limited to [1, 20] so the day exists in every month.", "advisory"),
			get("cadence.monthly.nudge_at_local", timeValue, timeSource,
				"Local HH:MM when the monthly pulse becomes due.", "advisory"),
		)
	}
	return rows
}

func artefactClass(c *Constitution, pick func(*Constitution) string) string {
	if c == nil {
		return ""
	}
	return pick(c)
}

// stagedUnwritten says what an unwritten staging cap refuses: staging only.
func stagedUnwritten(source string) string {
	if source == "unapproved" {
		return " Not written: no order is staged until it is."
	}
	return ""
}

// orderLimitRows renders [order_limits]. A key the file does not write reads
// unapproved, and every order preview is refused until it is written.
func orderLimitRows(c *Constitution, cur string, get func(key, value, source, meaning, enforcement string) ConstitutionLimit, str func(bool, func() string) (string, string)) []ConstitutionLimit {
	var o ConstitutionOrderLimits
	if c != nil && c.OrderLimits != nil {
		o = *c.OrderLimits
	}
	money := func(v *float64) (string, string) {
		return str(v != nil, func() string { return FormatOrderMoney(*v, nonEmpty(cur, "base")) })
	}
	floorVal, floorSrc := money(o.MaxOrderFloorBase)
	pctVal, pctSrc := str(o.MaxOrderPctNLV != nil, func() string { return strconv.FormatFloat(*o.MaxOrderPctNLV, 'f', -1, 64) + "% of NLV" })
	ceilVal, ceilSrc := money(o.MaxOrderCeilingBase)
	optVal, optSrc := str(o.MaxOptionContracts != nil, func() string { return strconv.Itoa(*o.MaxOptionContracts) + " contracts" })
	shortVal, shortSrc := str(o.AllowStockShort != nil, func() string { return strconv.FormatBool(*o.AllowStockShort) })
	stoVal, stoSrc := str(o.AllowOptionSellToOpen != nil, func() string { return strconv.FormatBool(*o.AllowOptionSellToOpen) })
	bondVal, bondSrc := str(o.MaxBondMaturityYears != nil, func() string { return strconv.Itoa(*o.MaxBondMaturityYears) + " years" })
	pct := func(v *float64) (string, string) {
		return str(v != nil, func() string { return strconv.FormatFloat(*v, 'f', -1, 64) + "%" })
	}
	reduceVal, reduceSrc := pct(o.ReduceAllowancePct)
	reduceOptVal, reduceOptSrc := pct(o.ReduceOptionAllowancePct)
	stagedWaitVal, stagedWaitSrc := str(o.MaxStagedWaiting != nil, func() string { return strconv.Itoa(*o.MaxStagedWaiting) + " orders" })
	stagedDayVal, stagedDaySrc := str(o.MaxStagedPerDay != nil, func() string { return strconv.Itoa(*o.MaxStagedPerDay) + " orders" })
	row := func(key, value, source, meaning string) ConstitutionLimit {
		if source == "unapproved" {
			meaning += " Not written: every order preview is refused until it is."
		}
		return get(key, value, source, meaning, EnforcementHard)
	}
	return []ConstitutionLimit{
		row(OrderLimitFloorOverrideControl, floorVal, floorSrc,
			"Smallest per-order cap in base currency. The cap in force is min(ceiling, max(this, max_order_pct_nlv of NLV)); it is the cap whenever NLV cannot be read. A one-shot override of this key (canary policy override --control order_limits.max_order_floor_base) lifts it to the ceiling until it expires."),
		row(OrderLimitsTable+"."+OrderLimitMaxOrderPctNLV, pctVal, pctSrc,
			"Share of net liquidation value that sets the per-order cap between the floor and the ceiling, so the cap follows the size of the book."),
		row(OrderLimitsTable+"."+OrderLimitMaxOrderCeilingBase, ceilVal, ceilSrc,
			"Largest per-order cap in base currency, however large the book. Protective stock stops that sell at most the long position, sweep bills within the sweep's own cap when bills_exempt_from_trading_max_notional is true, and exits that lower both their underlying's and the book's absolute delta without leaving a short option uncovered pass the cap."),
		row(OrderLimitsTable+"."+OrderLimitMaxOptionContracts, optVal, optSrc,
			"Most contracts in one single-leg option order and in each leg of a strategy close. An exit that lowers both its underlying's and the book's absolute delta without leaving a short option uncovered is not held to it."),
		row(OrderLimitsTable+"."+OrderLimitAllowStockShort, shortVal, shortSrc,
			"Whether a stock or ETF order may open or flip a short. An apparent sell exit counts as opening a short, except an exempt protective stop."),
		row(OrderLimitsTable+"."+OrderLimitAllowOptionSellToOpen, stoVal, stoSrc,
			"Whether an option order may sell to open."),
		row(OrderLimitsTable+"."+OrderLimitMaxBondMaturityYears, bondVal, bondSrc,
			"Longest time to maturity, in whole years from today, a bond or bill buy may have; a buy maturing later is refused. Sells are never limited by it."),
		row(OrderLimitsTable+"."+OrderLimitReduceAllowancePct, reduceVal, reduceSrc,
			"How far beyond the touch a percent reduction of a stock or ETF may trade: a sale's limit sits this far below the bid, a purchase's this far above the ask. The limit is the worst price; the broker fills at the best price available."),
		row(OrderLimitsTable+"."+OrderLimitReduceOptionAllowance, reduceOptVal, reduceOptSrc,
			"The same for an option, and at least one tick beyond the touch."),
		get(OrderLimitsTable+"."+OrderLimitMaxStagedWaiting, stagedWaitVal, stagedWaitSrc,
			"Most orders staged in TWS within 24 hours that have not yet been transmitted there. A staged order does nothing until a person transmits it in TWS."+stagedUnwritten(stagedWaitSrc), EnforcementHard),
		get(OrderLimitsTable+"."+OrderLimitMaxStagedPerDay, stagedDayVal, stagedDaySrc,
			"Most orders Canary stages in TWS within 24 hours."+stagedUnwritten(stagedDaySrc), EnforcementHard),
	}
}
