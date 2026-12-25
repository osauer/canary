// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyedit

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Cash policy settings: the cash management settings can be changed from
// Desk's Settings as well as in the file, with Save, Cancel and Reset to
// Canary defaults. The protection policy file stays Canary's: policy.cash.get
// reads every key in scope with its value, where the value comes from,
// Canary's written default, its bounds and help; policy.cash.check validates
// a draft with the loader's own rules and writes nothing; policy.cash.apply
// is the only write. The methods are in no catalogue: Desk's console reaches
// them after the owner's device confirms each save; no MCP tool, CLI command
// or agent grant does.
//
// The design's questions are answered; each answer lives in one place:
//  1. a save needs a confirmation reference: the owner's device, or an
//     earlier save the device confirmed in the same Desk console session
//     inside [cash] confirmation_window, which is file-only; a save that
//     lets more reach the broker always needs the device
//     (cashPolicyReliance), and so does writing a number the file had none
//     of (consequencesOf);
//  2. [cash] pre_authorised stays file-only: it is not in settings;
//  3. while the file pre-authorises the sweep, a save may still switch the
//     sweep on or move it to active; the first consequence then says that
//     the daemon sends the sweep's orders itself after the veto window, and
//     the cap in force (daemonSends);
//  4. Reset restores Canary's written numbers and rules only, never a switch,
//     the mode or a per-currency entry (setting.reset);
//  6. bill ISIN lists, the ETF fallback and tax_reviewed_at stay in the file:
//     they are not in settings.

// setting is one setting in scope.
type setting struct {
	section string
	leaf    string
	// perCurrency keys live in [cash.<section>.currency.<CCY>].
	perCurrency bool
	label, help string
	typ, unit   string
	choices     []string
	choiceNames []string
	min, max    *float64
	exclusive   bool
	// absent is the source of a key the file leaves out; builtin is the
	// value that then applies (canary_default keys only).
	absent  string
	builtin any
	// removable keys a change may remove with null.
	removable bool
	// more reports whether moving from → to lets more reach the broker; nil
	// means no direction does.
	more func(from, to any) bool
}

// settings is every setting the screen edits, in screen order. Keys
// left out stay file-only: [cash] pre_authorised, currency_priority (the
// runtime cash priority overrides it), reserve_cushion_eur, the advisory
// min_net_gain and tax_reviewed_at, and every per-currency key but the
// sweep's keep_cash and leveling's deliberate_carry (instruments, fallback
// ETF, ISIN lists, maturities, the settlement route).
var settings = []setting{
	{section: rpc.CashPolicySectionLeveling, leaf: "enabled", label: "Currency leveling", typ: rpc.CashPolicyTypeBool,
		help:   "Repays a borrowed currency from the currencies whose cash earns least.",
		absent: rpc.CashPolicySourceCanaryDefault, builtin: false, more: turnsOn},
	{section: rpc.CashPolicySectionLeveling, leaf: "trigger_base", label: "Band", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "Loans smaller than this are left alone.", min: new(0.0), exclusive: true,
		absent: rpc.CashPolicySourceNotWritten, more: falls},
	{section: rpc.CashPolicySectionLeveling, leaf: "cushion_base", label: "Cushion", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "A repaid currency ends between zero and this; a currency that pays keeps this much.", min: new(0.0),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionLeveling, leaf: "max_slippage_bp", label: "Limit from the mid", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBP,
		help: "The conversion's limit sits at most this far from the live mid; a wider market is not traded.", min: new(0.0), exclusive: true, max: new(policyfiles.LevelingMaxSlippageBP),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionLeveling, leaf: "payback_days", label: "Pays back within", typ: rpc.CashPolicyTypeInteger, unit: rpc.CashPolicyUnitDays,
		help: "A conversion must save more interest than its worst-case cost within this many days.", min: new(1.0), max: new(float64(policyfiles.LevelingMaxPaybackDays)),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionLeveling, leaf: "deliberate_carry", perCurrency: true, label: "Keep borrowed on purpose", typ: rpc.CashPolicyTypeBool,
		help:   "Leveling never repays this currency and never spends it.",
		absent: rpc.CashPolicySourceCanaryDefault, builtin: false, more: turnsOff},
	{section: rpc.CashPolicySectionSweep, leaf: "enabled", label: "Cash sweep", typ: rpc.CashPolicyTypeBool,
		help:   "Keeps a reserve as cash and buys bills of the same currency with the rest; never converts.",
		absent: rpc.CashPolicySourceCanaryDefault, builtin: false, more: turnsOn},
	{section: rpc.CashPolicySectionSweep, leaf: "mode", label: "Orders", typ: rpc.CashPolicyTypeChoice,
		choices: []string{rpc.CashSweepModeShadow, rpc.CashSweepModeActive}, choiceNames: []string{"Observe only", "Propose orders"},
		help:   "Observe only lists and logs the bills it would buy; Propose orders makes each one a proposal for you to approve.",
		absent: rpc.CashPolicySourceCanaryDefault, builtin: rpc.CashSweepModeShadow,
		more: func(from, to any) bool { return from != rpc.CashSweepModeActive && to == rpc.CashSweepModeActive }},
	{section: rpc.CashPolicySectionSweep, leaf: "reserve_floor_base", label: "Reserve, at least", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "Cash kept uninvested, held in the base currency first.", min: new(0.0),
		absent: rpc.CashPolicySourceNotWritten, more: falls},
	{section: rpc.CashPolicySectionSweep, leaf: "reserve_pct_nlv", label: "Reserve, share of NLV", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitPctNLV,
		help: "The reserve is the larger of this share and the amount above.", min: new(0.0), max: new(100.0),
		absent: rpc.CashPolicySourceNotWritten, more: falls},
	{section: rpc.CashPolicySectionSweep, leaf: "min_order_notional", label: "Smallest buy", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "Below this nothing is bought; a sale that restores cash can be smaller.", min: new(0.0),
		absent: rpc.CashPolicySourceNotWritten, more: falls},
	{section: rpc.CashPolicySectionSweep, leaf: "max_order_notional", label: "Largest order", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "Each sweep order, buy or sell, is capped at this amount or the share of NLV below, whichever is larger. It must also fit the order cap; only bill orders may exceed it, and only while \"Let bill orders exceed the order cap\" is on.", min: new(0.0), exclusive: true,
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionSweep, leaf: "max_order_pct_nlv", label: "Largest order, share of NLV", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitPctNLV,
		help: "Raises the largest order as NLV grows; 0 keeps the fixed amount.", min: new(0.0), max: new(100.0),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionSweep, leaf: "no_buy_while_borrowed", label: "No bill buys while a currency is borrowed", typ: rpc.CashPolicyTypeBool,
		help:   "Holds every bill buy while any currency's cash is negative; sales still go ahead.",
		absent: rpc.CashPolicySourceNotWritten, more: turnsOff},
	{section: rpc.CashPolicySectionSweep, leaf: "bills_exempt_from_trading_max_notional", label: "Let bill orders exceed the order cap", typ: rpc.CashPolicyTypeBool,
		help:   "A bill order in the same currency may exceed the order cap, up to the sweep's largest order.",
		absent: rpc.CashPolicySourceCanaryDefault, builtin: false, more: turnsOn},
	{section: rpc.CashPolicySectionSweep, leaf: "order_step_base", label: "Order step", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "Orders are sized in whole steps, so an approval stays valid while NLV moves; 0 means no steps.", min: new(0.0),
		absent: rpc.CashPolicySourceNotWritten},
	{section: rpc.CashPolicySectionSweep, leaf: "keep_cash", label: "Settlement float", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitOwn,
		help: "Kept as cash in every currency, in that currency's own unit, unless the currency sets its own.", min: new(0.0),
		absent: rpc.CashPolicySourceNotWritten, more: falls},
	{section: rpc.CashPolicySectionSweep, leaf: "keep_cash", perCurrency: true, label: "Settlement float", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitOwn,
		help: "This currency's own float; leave it empty to use the common one.", min: new(0.0),
		absent: rpc.CashPolicySourceCanaryDefault, removable: true, more: falls},
	// The constitution's [order_limits], the second file. Help is
	// risk.ConstitutionOrderLimits's own words; the ceiling, the permissions
	// and the bond maturity stay in the file. A larger cap or count lets more
	// reach the broker; every change, in either direction, needs the owner's
	// device (cash_policy_handlers.go).
	{section: rpc.CashPolicySectionOrderLimits, leaf: risk.OrderLimitMaxOrderFloorBase, label: "Order cap, at least", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitBase,
		help: "The smallest order cap in force: the cap never falls below it however small the book, and it is the cap whenever NLV cannot be read.", min: new(0.0), exclusive: true,
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionOrderLimits, leaf: risk.OrderLimitMaxOrderPctNLV, label: "Order cap, share of NLV", typ: rpc.CashPolicyTypeNumber, unit: rpc.CashPolicyUnitPctNLV,
		help: "The share of net liquidation value that sets the order cap between its floor and the 100,000 ceiling; it binds orders that open, add or flip, not delta-reducing exits.", min: new(0.0), exclusive: true, max: new(100.0),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
	{section: rpc.CashPolicySectionOrderLimits, leaf: risk.OrderLimitMaxOptionContracts, label: "Option contracts per order, at most", typ: rpc.CashPolicyTypeInteger,
		help: "Caps the contracts of every single-leg option order and every leg of a strategy close; a delta-reducing exit passes it.", min: new(1.0),
		absent: rpc.CashPolicySourceNotWritten, more: rises},
}

// state is what the settings read: the protection policy, which
// holds the cash sections, and the risk constitution, which holds the order
// limits; c is nil while no constitution manager runs, and the order limits
// are then out of scope.
type state struct {
	p policyfiles.Protection
	c *risk.Constitution
}

func turnsOn(from, to any) bool  { return from != true && to == true }
func turnsOff(from, to any) bool { return from != false && to == false }

// falls and rises compare two numbers; a number written
// where none was is not a direction (the feature was waiting for it).
func falls(from, to any) bool {
	f, fok := Number(from)
	t, tok := Number(to)
	return fok && tok && t < f
}

func rises(from, to any) bool {
	f, fok := Number(from)
	t, tok := Number(to)
	return fok && tok && t > f
}

func Number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	}
	return 0, false
}

// writtenDefaults is the value Canary writes for each key: policy
// ensure's written defaults (policyfiles.LevelingWrittenDefaults,
// policyfiles.SweepWrittenDefaults), read once from their TOML literals.
var writtenDefaults = func() map[string]any {
	out := map[string]any{}
	for prefix, list := range map[string][]policyfiles.WrittenDefault{"cash.leveling.": policyfiles.LevelingWrittenDefaults, "cash.sweep.": policyfiles.SweepWrittenDefaults} {
		for _, d := range list {
			var probe struct{ V any }
			if _, err := toml.Decode("V = "+d.Value, &probe); err != nil {
				panic("cash policy written default " + d.Key + ": " + err.Error())
			}
			if n, ok := probe.V.(int64); ok {
				probe.V = int(n)
			}
			out[prefix+d.Key] = probe.V
		}
	}
	return out
}()

// key names the setting, with ccy for a per-currency one.
func (sp setting) key(ccy string) string {
	if sp.section == rpc.CashPolicySectionOrderLimits {
		return risk.OrderLimitsTable + "." + sp.leaf
	}
	if sp.perCurrency {
		return "cash." + sp.section + ".currency." + ccy + "." + sp.leaf
	}
	return "cash." + sp.section + "." + sp.leaf
}

// canary is the value Canary writes for the key: its written default, else
// the built-in value that applies when the key is left out.
func (sp setting) canary() any {
	if sp.section == rpc.CashPolicySectionOrderLimits {
		p, _ := presetByID(rpc.CashPolicyPresetBalanced)
		return p.values[sp.key("")]
	}
	if v, ok := writtenDefaults[sp.key("")]; ok && !sp.perCurrency {
		return v
	}
	return sp.builtin
}

// reset reports whether a section's Reset to Canary defaults restores the
// key: the numbers and rules Canary writes, never a switch, the sweep's mode
// or a per-currency entry.
func (sp setting) reset() bool {
	if sp.section == rpc.CashPolicySectionOrderLimits {
		return true
	}
	_, written := writtenDefaults[sp.key("")]
	return written && !sp.perCurrency && sp.leaf != "enabled"
}

// get reads the key from a parsed policy: its value, and whether the policy
// carries one (a table that is present, a pointer that is set).
func (sp setting) get(st state, ccy string) (any, bool) {
	p := st.p
	if sp.section == rpc.CashPolicySectionOrderLimits {
		if st.c == nil || st.c.OrderLimits == nil {
			return nil, false
		}
		o := st.c.OrderLimits
		switch sp.leaf {
		case risk.OrderLimitMaxOrderFloorBase:
			return optional(o.MaxOrderFloorBase)
		case risk.OrderLimitMaxOrderPctNLV:
			return optional(o.MaxOrderPctNLV)
		case risk.OrderLimitMaxOptionContracts:
			if o.MaxOptionContracts == nil {
				return nil, false
			}
			return *o.MaxOptionContracts, true
		}
		return nil, false
	}
	if sp.section == rpc.CashPolicySectionLeveling {
		l := p.Cash.Leveling
		if l == nil {
			return nil, false
		}
		switch sp.leaf {
		case "enabled":
			return l.Enabled, true
		case "trigger_base":
			return optional(l.TriggerBase)
		case "cushion_base":
			return optional(l.CushionBase)
		case "max_slippage_bp":
			return optional(l.MaxSlippageBP)
		case "payback_days":
			if l.PaybackDays == nil {
				return nil, false
			}
			return *l.PaybackDays, true
		case "deliberate_carry":
			c, ok := l.Currency[ccy]
			return c.DeliberateCarry, ok
		}
		return nil, false
	}
	s := p.Cash.Sweep
	if s == nil {
		return nil, false
	}
	switch sp.leaf {
	case "enabled":
		return s.Enabled, true
	case "mode":
		if strings.TrimSpace(s.Mode) == "" {
			return nil, false
		}
		return s.EffectiveMode(), true
	case "reserve_floor_base":
		return optional(s.ReserveFloorBase)
	case "reserve_pct_nlv":
		return optional(s.ReservePctNLV)
	case "min_order_notional":
		return optional(s.MinOrderNotional)
	case "max_order_notional":
		if s.MaxOrderNotional == 0 {
			return nil, false
		}
		return s.MaxOrderNotional, true
	case "max_order_pct_nlv":
		return optional(s.MaxOrderPctNLV)
	case "no_buy_while_borrowed":
		if s.NoBuyWhileBorrowed == nil {
			return nil, false
		}
		return *s.NoBuyWhileBorrowed, true
	case "bills_exempt_from_trading_max_notional":
		if s.BillsExemptFromTradingMaxNotional == nil {
			return nil, false
		}
		return *s.BillsExemptFromTradingMaxNotional, true
	case "order_step_base":
		return optional(s.OrderStepBase)
	case "keep_cash":
		if sp.perCurrency {
			c, ok := s.Currency[ccy]
			if !ok {
				return nil, false
			}
			return optional(c.KeepCash)
		}
		return optional(s.KeepCash)
	}
	return nil, false
}

func optional(v *float64) (any, bool) {
	if v == nil {
		return nil, false
	}
	return *v, true
}

// effective is what applies for the key: the policy's value when it carries
// one, else the built-in value (nil for a key the feature waits for).
func (sp setting) effective(st state, ccy string) any {
	if v, ok := sp.get(st, ccy); ok {
		return v
	}
	return sp.builtin
}

// valueText is a value in the review's words: On or Off, a choice's label,
// a number with its unit; nil is a per-currency float's common value, or
// the key left out of the file.
func (sp setting) valueText(v any, base, ccy string) string {
	switch x := v.(type) {
	case nil:
		if sp.removable {
			return "the common float"
		}
		return "not in the file"
	case bool:
		if x {
			return "On"
		}
		return "Off"
	case string:
		if i := slices.Index(sp.choices, x); i >= 0 && i < len(sp.choiceNames) {
			return sp.choiceNames[i]
		}
		return x
	}
	n, _ := Number(v)
	text := riskcapital.FormatNumber(n)
	switch sp.unit {
	case rpc.CashPolicyUnitBase:
		return text + " " + nonEmpty(base, "in base currency")
	case rpc.CashPolicyUnitOwn:
		if ccy != "" {
			return text + " " + ccy
		}
		return text + " in each currency's own unit"
	case rpc.CashPolicyUnitPctNLV:
		return text + "% of NLV"
	case rpc.CashPolicyUnitBP:
		return text + " bp"
	case rpc.CashPolicyUnitDays:
		return text + " days"
	}
	return text
}

// fromText is the value before a change: as written, or what applies while
// the file leaves the key out.
func (sp setting) fromText(v any, source, base, ccy string) string {
	if source == rpc.CashPolicySourceFile || v == nil {
		return sp.valueText(v, base, ccy)
	}
	return sp.valueText(v, base, ccy) + " (not in the file)"
}

// settingFor parses a dotted key in scope: its spec and currency.
func settingFor(key string) (setting, string, bool) {
	if leaf, ok := strings.CutPrefix(key, risk.OrderLimitsTable+"."); ok {
		for _, sp := range settings {
			if sp.section == rpc.CashPolicySectionOrderLimits && sp.leaf == leaf {
				return sp, "", true
			}
		}
		return setting{}, "", false
	}
	for _, section := range []string{rpc.CashPolicySectionLeveling, rpc.CashPolicySectionSweep} {
		rest, ok := strings.CutPrefix(key, "cash."+section+".")
		if !ok {
			continue
		}
		ccy, leaf := "", rest
		if after, ok := strings.CutPrefix(rest, "currency."); ok {
			code, l, ok := strings.Cut(after, ".")
			if !ok || !currencyCode(code) {
				return setting{}, "", false
			}
			ccy, leaf = code, l
		}
		for _, sp := range settings {
			if sp.section == section && sp.leaf == leaf && sp.perCurrency == (ccy != "") {
				return sp, ccy, true
			}
		}
	}
	return setting{}, "", false
}

// currencyCode accepts a table name the loader accepts: three
// capital letters.
func currencyCode(ccy string) bool {
	return len(ccy) == 3 && strings.IndexFunc(ccy, func(r rune) bool { return r < 'A' || r > 'Z' }) < 0
}

// Book is what the facts are worked out from: the account's base
// currency, net liquidation value and per-currency cash (the trade-date cash
// of each observed ledger row), the cash part of the sweep planner's input
// (sweep: the ledger as the sweep reads it and the classified cash
// equivalents, from cashplan.ReadCash), the order cap in force, the interest
// rates from the broker's statements and, while leveling is on, its planned
// repayments. Each *Reason says why an input is unavailable.
type Book struct {
	At             time.Time
	Base           string
	NLV            float64
	Cash, FX       map[string]float64
	Sweep          cashplan.Input
	LedgerReason   string
	OrderCap       float64
	OrderCapReason string
	// RatesThrough is the day currency leveling's own measured rates reach
	// (currency_leveling_rates.go). The rates themselves are never shown.
	RatesThrough string
	RatesReason  string
	// Tiers are the broker's own rates (cashinterest.TiersFrom), as the
	// account read carries them; the currency rows show these.
	Tiers       []cashinterest.TierRow
	TiersSeen   bool
	TiersReason string
	TiersReadAt time.Time
	Leveling    *rpc.TradeProposalCurrencyLevelingStatus
	Check       *policyfiles.CheckBook
}

// borrowed lists the currencies whose trade-date cash is negative by more
// than one unit, most borrowed (in base) first: what the leveling facts read,
// as the band reads trade-date cash. The sweep's rule has its own test
// (borrowedFact).
func (b Book) borrowed() []string {
	var out []string
	for ccy, cash := range b.Cash {
		if cash < -rpc.CashSweepBorrowedToleranceUnits {
			out = append(out, ccy)
		}
	}
	slices.SortFunc(out, func(a, c string) int {
		return int(math.Copysign(1, b.base0(a)-b.base0(c)))
	})
	return out
}

// base0 is ccy's cash in base, or 0 when its rate is unknown.
func (b Book) base0(ccy string) float64 {
	if r, ok := b.FX[ccy]; ok {
		return b.Cash[ccy] * r
	}
	return 0
}

// currencies lists the rows: every ledger currency and every currency with a
// table in the file, base currency first. Without a ledger, Canary's display
// currencies stand in so deliberate_carry stays reachable.
func (b Book) currencies(p policyfiles.Protection) []string {
	set := map[string]bool{}
	for ccy := range b.Cash {
		set[ccy] = true
	}
	if l := p.Cash.Leveling; l != nil {
		for ccy := range l.Currency {
			set[ccy] = true
		}
	}
	if s := p.Cash.Sweep; s != nil {
		for ccy := range s.Currency {
			set[ccy] = true
		}
	}
	if len(b.Cash) == 0 {
		for _, ccy := range policyfiles.LevelingDisplayCurrencies {
			set[ccy] = true
		}
	}
	if b.Base != "" {
		set[b.Base] = true
	}
	out := slices.Sorted(maps.Keys(set))
	if i := slices.Index(out, b.Base); i > 0 {
		out = append([]string{b.Base}, slices.Delete(out, i, i+1)...)
	}
	return out
}

// settingRows lists every key in scope for p. defined reports
// whether the file (or, for a read-only view, the policy in force) writes a
// key.
func settingRows(st state, defined func(key string) bool, currencies []string, facts map[string]string) []rpc.CashPolicySetting {
	var out []rpc.CashPolicySetting
	for _, sp := range settings {
		if sp.section == rpc.CashPolicySectionOrderLimits && st.c == nil {
			// No constitution manager runs: the order caps are not in scope.
			continue
		}
		ccys := []string{""}
		if sp.perCurrency {
			ccys = currencies
		}
		for _, ccy := range ccys {
			key := sp.key(ccy)
			row := rpc.CashPolicySetting{Key: key, Section: sp.section, Currency: ccy, Label: sp.label, Help: sp.help, Type: sp.typ,
				Choices: sp.choices, ChoiceLabels: sp.choiceNames, Unit: sp.unit, Min: sp.min, MinExclusive: sp.exclusive, Max: sp.max,
				Default: sp.canary(), Reset: sp.reset(), Removable: sp.removable, Fact: facts[key], Source: sp.absent, Value: sp.builtin}
			if defined(key) {
				if v, ok := sp.get(st, ccy); ok {
					row.Value, row.Source = v, rpc.CashPolicySourceFile
				}
			}
			out = append(out, row)
		}
	}
	return out
}

// definedIn reports what a parsed policy carries, for a view of
// the policy in force (drift, refused, missing), whose file metadata is not
// the one Canary runs.
func definedIn(st state) func(string) bool {
	return func(key string) bool {
		sp, ccy, ok := settingFor(key)
		if !ok {
			return false
		}
		_, set := sp.get(st, ccy)
		return set
	}
}

// factsOf works out the line beside each setting and each section's
// header lines from p (the file, or a draft) and the book. A missing input
// gives Canary's sentence saying why.
func factsOf(p policyfiles.Protection, b Book) (map[string]string, rpc.CashPolicySections) {
	facts := map[string]string{}
	var sections rpc.CashPolicySections
	money := func(v float64) string { return policyfiles.WholeMoney(v, b.Base) }

	lev := sections.Leveling
	switch {
	case b.RatesThrough != "":
		lev.Fact = "Leveling measures its own rates from the broker's statements, to " + dayText(b.RatesThrough) + "; the rates shown are the broker's."
	case b.RatesReason != "":
		lev.Fact = policyfiles.Sentence(b.RatesReason) + ", so leveling would wait."
	}
	lev.Authority = "You approve each repayment; it is never sent on its own."
	if b.OrderCapReason == "" && b.OrderCap > 0 {
		lev.Cap = "One repayment at most " + money(b.OrderCap) + ": the order cap in force."
	} else {
		lev.Cap = "The order cap in force cannot be read now, so leveling would wait."
	}
	sections.Leveling = lev

	l := p.Cash.Leveling
	if l == nil {
		l = &policyfiles.CurrencyLeveling{}
	}
	shown := b.levelingShown()
	if l.TriggerBase != nil {
		facts["cash.leveling.trigger_base"] = bandFact(*l.TriggerBase, b, shown, l)
	}
	if l.CushionBase != nil && len(shown) > 0 {
		facts["cash.leveling.cushion_base"] = "About " + approx(*l.CushionBase/b.FX[shown[0]]) + " " + shown[0] + "."
	}
	if l.Enabled && b.Leveling != nil && len(b.Leveling.Bundles) > 0 {
		// The running plan; a draft does not move it, so it is today's.
		var parts []string
		for _, bundle := range b.Leveling.Bundles {
			parts = append(parts, fmt.Sprintf("%s saves about %s within %d days, costs at most %s", bundle.Currency, money(bundle.SavingBase), bundle.PaybackDays, money(math.Ceil(bundle.CostBase))))
		}
		facts["cash.leveling.payback_days"] = "Today's plan: " + strings.Join(parts, "; ") + "."
	}

	sweep := sections.Sweep
	if p.PreAuthorises(rpc.PreAuthorisedBucketCashSweep) {
		sweep.PreAuthorised = true
		sweep.Authority = "The daemon sends sweep orders itself " + Duration(p.Authority.VetoDuration()) + " after announcing them, because Canary's protection policy file pre-authorises the sweep. You can change this there (pre_authorised in [cash])."
	} else {
		sweep.Authority = "You approve each sweep order."
	}
	sections.Sweep = sweep

	s := p.Cash.Sweep
	if s == nil {
		s = &policyfiles.CashSweep{}
	}
	if reserve := reserveFact(s, b); reserve != "" {
		facts["cash.sweep.reserve_floor_base"], facts["cash.sweep.reserve_pct_nlv"] = reserve, reserve
	}
	if orders := orderFact(s, b); orders != "" {
		for _, k := range []string{"min_order_notional", "max_order_notional", "max_order_pct_nlv"} {
			facts["cash.sweep."+k] = orders
		}
	}
	facts["cash.sweep.no_buy_while_borrowed"] = borrowedFact(s, b)
	if b.OrderCapReason == "" && b.OrderCap > 0 {
		facts["cash.sweep.bills_exempt_from_trading_max_notional"] = "Order cap now: " + money(b.OrderCap) + "."
	} else {
		facts["cash.sweep.bills_exempt_from_trading_max_notional"] = "The order cap can't be read now."
	}
	return facts, sections
}

// borrowedFact states what the sweep's borrowing rule does now,
// from the rule's own test over the planner's own input: cashplan.BorrowingFor
// over the currencies cashplan.Currencies lists from the book's sweep input
// (ledger rows and classified equivalents, as cashplan.ReadCash assembles
// them for the planner), so the lower of trade-date and settled cash counts
// and a currency whose cash cannot be read, or that holds an equivalent
// without a ledger row, holds the buys too. An unavailable ledger and the
// rule switched off keep their own sentences.
func borrowedFact(s *policyfiles.CashSweep, b Book) string {
	if b.LedgerReason != "" {
		return "Whether a currency is borrowed is unknown now: " + b.LedgerReason + "."
	}
	in := b.Sweep
	borrowing := cashplan.BorrowingFor(s, in, cashplan.Currencies(s, in))
	off := s.NoBuyWhileBorrowed != nil && !*s.NoBuyWhileBorrowed
	var ccys, settled []string
	for _, c := range borrowing.Borrowed {
		if c.SettledOnly && !off {
			settled = append(settled, c.Currency)
			continue
		}
		ccys = append(ccys, c.Currency)
	}
	switch borrowing.State {
	case rpc.CashSweepBorrowingBorrowed:
		if off {
			return policyfiles.JoinAnd(ccys) + isAre(ccys) + " borrowed now; bill buys go ahead."
		}
		var parts []string
		if len(ccys) > 0 {
			parts = append(parts, policyfiles.JoinAnd(ccys)+isAre(ccys)+" borrowed")
		}
		if len(settled) > 0 {
			parts = append(parts, policyfiles.JoinAnd(settled)+isAre(settled)+" borrowed on settled cash")
		}
		return "Bill buys paused: " + strings.Join(parts, "; ") + "."
	case rpc.CashSweepBorrowingUnknown:
		for _, c := range borrowing.Unknown {
			ccys = append(ccys, c.Currency)
		}
		if off {
			return policyfiles.JoinAnd(ccys) + " cash can't be read; bill buys go ahead."
		}
		return "Bill buys paused: " + policyfiles.JoinAnd(ccys) + " cash can't be read."
	}
	return "No currency is borrowed now."
}

// levelingShown is the currencies the band is shown in: those borrowed now
// other than the base currency, else the first other ledger currency (USD
// first), each with a known rate.
func (b Book) levelingShown() []string {
	var out []string
	for _, ccy := range b.borrowed() {
		if ccy != b.Base && b.FX[ccy] > 0 {
			out = append(out, ccy)
		}
	}
	if len(out) > 0 {
		return out[:min(len(out), 2)]
	}
	others := slices.Sorted(maps.Keys(b.FX))
	slices.SortStableFunc(others, func(a, c string) int {
		switch {
		case a == "USD":
			return -1
		case c == "USD":
			return 1
		}
		return 0
	})
	for _, ccy := range others {
		if ccy != b.Base && b.FX[ccy] > 0 {
			return []string{ccy}
		}
	}
	return nil
}

// bandFact states the band in the currencies shown and which loans
// are beyond it now.
func bandFact(band float64, b Book, shown []string, l *policyfiles.CurrencyLeveling) string {
	var parts []string
	for _, ccy := range shown {
		parts = append(parts, approx(band/b.FX[ccy])+" "+ccy)
	}
	text := ""
	if len(parts) > 0 {
		text = "About " + strings.Join(parts, ", ") + "."
	}
	if b.LedgerReason != "" {
		return strings.TrimSpace(text)
	}
	var beyond, inside []string
	for _, ccy := range b.borrowed() {
		if l.CarriesDeliberately(ccy) {
			continue
		}
		owed := -b.base0(ccy)
		switch {
		case b.FX[ccy] <= 0:
		case owed > band:
			beyond = append(beyond, ccy)
		default:
			inside = append(inside, policyfiles.WholeMoney(-b.Cash[ccy], ccy))
		}
	}
	switch {
	case len(beyond) > 0:
		text += " " + policyfiles.JoinAnd(beyond) + isAre(beyond) + " borrowed beyond it now."
	case len(inside) > 0:
		text += " Borrowed inside the band now: " + strings.Join(inside, ", ") + "; leveling leaves it."
	default:
		text += " No currency is borrowed beyond it now."
	}
	return strings.TrimSpace(text)
}

// reserveFact states the reserve at today's NLV.
func reserveFact(s *policyfiles.CashSweep, b Book) string {
	if s.ReserveFloorBase == nil && s.ReservePctNLV == nil {
		return ""
	}
	floor, pct := riskcapital.ValueOrZero(s.ReserveFloorBase), riskcapital.ValueOrZero(s.ReservePctNLV)
	if b.NLV <= 0 {
		return "At least " + policyfiles.WholeMoney(floor, b.Base) + "; NLV is unknown now."
	}
	share := pct / 100 * b.NLV
	if share > floor {
		return "Now " + policyfiles.WholeMoney(share, b.Base) + ": " + riskcapital.FormatNumber(pct) + "% of NLV."
	}
	return "Now " + policyfiles.WholeMoney(floor, b.Base) + ": the amount above, more than " + riskcapital.FormatNumber(pct) + "% of NLV."
}

// orderFact states the order range at today's NLV.
func orderFact(s *policyfiles.CashSweep, b Book) string {
	if s.MaxOrderNotional <= 0 {
		return ""
	}
	top := s.MaxOrderNotional
	if pct := riskcapital.ValueOrZero(s.MaxOrderPctNLV); pct > 0 {
		if b.NLV <= 0 {
			return "At most " + policyfiles.WholeMoney(top, b.Base) + " per order, more as NLV grows; NLV is unknown now."
		}
		top = max(top, pct/100*b.NLV)
	}
	if s.MinOrderNotional == nil {
		return "Now at most " + policyfiles.WholeMoney(top, b.Base) + " per order."
	}
	return "Now " + riskcapital.FormatNumber(math.Round(*s.MinOrderNotional)) + " to " + policyfiles.WholeMoney(top, b.Base) + " per order."
}

// currencyRows lists each currency's cash, pair, the broker's own
// rates on it and what the sweep buys in it. through is the latest value
// date among the rates shown.
func currencyRows(p policyfiles.Protection, b Book, currencies []string) (rows []rpc.CashPolicyCurrency, through string) {
	rows = make([]rpc.CashPolicyCurrency, 0, len(currencies))
	for _, ccy := range currencies {
		row := rpc.CashPolicyCurrency{Currency: ccy, Buys: buysText(p.Cash.Sweep.ForCurrency(ccy))}
		row.Pair = fxrates.IsMajor(ccy)
		if cash, ok := b.Cash[ccy]; ok {
			row.Cash = new(cash)
		}
		rates := cashinterest.RatesFor(b.Tiers, b.TiersSeen, b.TiersReason, ccy, row.Cash, b.TiersReadAt, b.At)
		row.LoanRate, row.LoanRateThrough, row.LoanRateReason, row.LoanRateLastValueDate = rateSide(rates.Debit)
		row.CashRate, row.CashRateThrough, row.CashRateReason, row.CashRateLastValueDate = rateSide(rates.Credit)
		through = max(through, row.LoanRateThrough, row.CashRateThrough)
		rows = append(rows, row)
	}
	return rows, through
}

// rateSide is one side as the row shows it: the live rate with its
// value date, or nothing with the reason and the last value date seen.
func rateSide(side rpc.CashInterestSide) (rate *float64, through, reason, lastValueDate string) {
	if side.State == rpc.CashInterestStateAvailable && side.Rate != nil {
		return cloneFloat64Ptr(side.Rate), side.ValueDate, "", ""
	}
	return nil, "", side.Reason, side.LastValueDate
}

// buysText summarises what the sweep may buy in a currency.
func buysText(c policyfiles.SweepCurrency) string {
	if len(c.Instruments) == 0 || slices.Equal(c.Instruments, []string{policyfiles.SweepNone}) {
		return "Kept as cash"
	}
	names := map[string]string{policyfiles.SweepUSTBill: "US Treasury bills", policyfiles.SweepDEBubill: "Bubills", policyfiles.SweepFRBTF: "BTFs",
		policyfiles.SweepUKTBill: "UK Treasury bills", policyfiles.SweepCATBill: "Canadian Treasury bills"}
	var parts []string
	listed := false
	for _, instrument := range c.Instruments {
		if instrument == policyfiles.SweepETF {
			parts = append(parts, "the ETF "+nonEmpty(c.ETFSymbol, "(no symbol in the file)"))
			continue
		}
		parts = append(parts, names[instrument])
		listed = listed || instrument != policyfiles.SweepUSTBill
	}
	text := policyfiles.JoinAnd(parts)
	if listed {
		switch n := len(c.ISINs); n {
		case 0:
			text += " · No bills listed: add ISINs in the file"
		case 1:
			text += " · 1 bill listed"
		default:
			text += " · " + strconv.Itoa(n) + " bills listed"
		}
	}
	if c.Fallback == policyfiles.SweepETF {
		text += " · ETF fallback " + nonEmpty(c.ETFSymbol, "(no symbol in the file)")
	}
	return text
}

// findingRules are the `canary policy check` rules the screen
// shows, each for the cash keys it names.
var findingRules = []string{"sweep_minimum_above_cap", "cap_above_trading_max", "cash_reserve_vs_nlv", "order_cap_vs_nlv",
	"sweep_buys_while_borrowed", "leveling_debit_inside_band", "sweep_minimum_uneconomic", "order_entry_off_for_active_bucket", "sweep_cap_exempt",
	"sweep_nothing_to_buy",
	// The order cap's own rules, since the caps joined the settings (design
	// §5.2): what the cap in force binds and splits reaches the review.
	"lot_above_trading_max", "order_cap_splits_reduction", "order_limits_missing", "reduction_cap_above_order_cap"}

// Findings keeps the report's findings of those rules that name a
// cash key or an [order_limits] key, with the keys as dotted names. A
// finding's text is the sentence its rule wrote for the screen (Screen),
// else the CLI text.
func Findings(report rpc.PolicyCheckReport) []rpc.CashPolicyFinding {
	out := []rpc.CashPolicyFinding{}
	for _, f := range report.Findings {
		if !slices.Contains(findingRules, f.Rule) {
			continue
		}
		var keys []string
		for _, k := range f.Keys {
			table, leaf, ok := strings.Cut(strings.TrimPrefix(k.Key, "["), "].")
			inScope := table == "cash" || strings.HasPrefix(table, "cash.") || table == risk.OrderLimitsTable
			if ok && inScope && !slices.Contains(keys, table+"."+leaf) {
				keys = append(keys, table+"."+leaf)
			}
		}
		if len(keys) == 0 {
			continue
		}
		text := strings.TrimSpace(f.Message + " " + f.Suggestion)
		if f.Screen != "" {
			text = f.Screen
		}
		out = append(out, rpc.CashPolicyFinding{Rule: f.Rule, Severity: f.Severity, Keys: keys, Text: text})
	}
	return out
}

// approx rounds an amount converted at the ledger rate: to tens
// below 1,000, to hundreds above.
func approx(v float64) string {
	step := 100.0
	if math.Abs(v) < 1000 {
		step = 10
	}
	return riskcapital.FormatNumber(math.Round(v/step) * step)
}

// dayText renders a statement day, 2026-10-03, as 3 Oct 2026.
func dayText(day string) string {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return day
	}
	return t.Format("2 Jan 2006")
}

// Duration renders a veto window or a confirmation window in words.
func Duration(d time.Duration) string {
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + one + "s"
	}
	switch {
	case d%time.Hour == 0 && d >= time.Hour:
		return unit(int(d/time.Hour), "hour")
	case d < time.Minute:
		return unit(int(math.Round(d.Seconds())), "second")
	case d%time.Minute == 0:
		return unit(int(d/time.Minute), "minute")
	default:
		return policyfiles.DurationText(d)
	}
}

func isAre(names []string) string {
	if len(names) == 1 {
		return " is"
	}
	return " are"
}
