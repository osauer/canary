// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Synthetic policy files and a synthetic book: every number below is made
// up for the test, none is an account's.

const pcRulebookHead = `kind = "canary.rulebook_policy"
schema_version = 1
policy_id = "rulebook-test"
policy_version = 1
`

const pcProtectionHead = `kind = "canary.protection_policy"
schema_version = 1
policy_id = "protection-test"
policy_version = 1

[authority]
close_reduce_only = true
auto_submit = false
`

const pcConstitutionHead = `kind = "canary.risk_policy"
schema_version = 1
policy_id = "constitution-test"
policy_version = 1
`

// pcSweep is an enabled, active cash sweep on the reserve design: every
// sizing number written, a cap in force of 9,000 EUR (max_order_notional
// beats 1% of 200,000), economic and NLV-proportionate against pcBook, with
// one synthetic EUR bill listed so the sweep has something to buy.
const pcSweep = `
[cash.sweep]
enabled = true
mode = "active"
reserve_floor_base = 10000.0
reserve_pct_nlv = 5.0
min_order_notional = 3000.0
max_order_pct_nlv = 1.0
max_order_notional = 9000.0
keep_cash = 4000.0
order_step_base = 1000.0
no_buy_while_borrowed = true

[cash.sweep.currency.EUR]
instruments = ["de_bubill"]
fallback = "none"
isins = ["` + synthDEBill + `"]
keep_cash = 6000.0
min_maturity_days = 91

[cash.sweep.currency.USD]
min_maturity_days = 91
`

// pcLeveling is enabled currency leveling at the written defaults.
const pcLeveling = `
[cash.leveling]
enabled = true
trigger_base = 10000.0
cushion_base = 250.0
max_slippage_bp = 2.0
`

// pcConstitution carries complete [order_limits]: against pcBook's 200,000
// NLV the cap in force is 10,000 EUR (5% of NLV meets the floor).
const pcConstitution = pcConstitutionHead + `
[capital]
base_currency = "EUR"
protected_floor = 120000.0
declared_risk_capital = 40000.0

[order_limits]
max_order_floor_base = 10000.0
max_order_pct_nlv = 5.0
max_order_ceiling_base = 100000.0
max_option_contracts = 5
allow_stock_short = false
allow_option_sell_to_open = false
max_bond_maturity_years = 30
`

type pcFiles struct {
	rulebook, protection, constitution, opportunity string
}

func pcWrite(t *testing.T, f pcFiles) PolicyFileSet {
	t.Helper()
	dir := t.TempDir()
	set := PolicyFileSet{}
	for _, w := range []struct {
		name, body string
		dst        *string
	}{
		{"rulebook-policy.toml", f.rulebook, &set.Rulebook},
		{"protection-policy.toml", f.protection, &set.Protection},
		{"risk-policy.toml", f.constitution, &set.Constitution},
		{"opportunity-policy.toml", f.opportunity, &set.Opportunity},
	} {
		path := filepath.Join(dir, w.name)
		*w.dst = path
		if w.body == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(w.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return set
}

// pcBook is a synthetic EUR book of 200,000 with USD at 0.90.
func pcBook() *PolicyCheckBook {
	return &PolicyCheckBook{BaseCurrency: "EUR", NetLiquidation: 200000, AsOf: pcNow,
		Cash:     map[string]float64{"EUR": 20000, "USD": 5000},
		FXToBase: map[string]float64{"EUR": 1, "USD": 0.9},
		// The broker's USD credit rate on the Friday before pcNow.
		CashInterest: map[string]*rpc.CashInterestSide{"USD": {State: rpc.CashInterestStateAvailable, Rate: new(0.01), Tier: "1", ValueDate: "2026-10-02"}},
		Positions: []PolicyCheckPosition{
			{Kind: policyCheckKindStock, Currency: "USD", Quantity: 100, MarketValueBase: 30000},
			{Kind: policyCheckKindOption, Currency: "USD", Quantity: 10, MarketValueBase: 20000},
		},
		PositionsKnown: true}
}

var pcNow = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

// pcDeltaPositions is a measured SYNA book: 100 shares long (delta +30,000
// EUR) and one option contract worth 12,000 EUR, above the 10,000 EUR cap in
// force, carrying optionDelta: +9,000 for a long call whose close lowers the
// absolute delta, −9,000 for a long put whose close raises it.
func pcDeltaPositions(optionDelta float64) []PolicyCheckPosition {
	return []PolicyCheckPosition{
		{Kind: policyCheckKindStock, Currency: "USD", Quantity: 100, MarketValueBase: 30000, ConID: 5001, Underlying: "SYNA", DollarDeltaBase: new(30000.0)},
		{Kind: policyCheckKindOption, Currency: "USD", Quantity: 1, MarketValueBase: 12000, ConID: 5101, Underlying: "SYNA", DollarDeltaBase: new(optionDelta)},
	}
}

func pcClean() pcFiles {
	return pcFiles{rulebook: pcRulebookHead, protection: pcProtectionHead + `
[buckets.risk_reduction]
enabled = true
max_order_notional = 9000.0
` + pcSweep + pcLeveling, constitution: pcConstitution}
}

func pcInput(t *testing.T, f pcFiles) PolicyCheckInput {
	t.Helper()
	tr := config.Trading{Mode: config.TradingModeLive}.WithDefaults()
	return PolicyCheckInput{Now: pcNow, Files: pcWrite(t, f), ConfigPath: "/x/config.toml", Trading: tr,
		Book: pcBook(), FileStatus: map[string]string{}}
}

func pcRules(r rpc.PolicyCheckReport) []string {
	var out []string
	for _, f := range r.Findings {
		out = append(out, f.Rule)
	}
	return out
}

func pcFinding(r rpc.PolicyCheckReport, rule string) (rpc.PolicyCheckFinding, bool) {
	for _, f := range r.Findings {
		if f.Rule == rule {
			return f, true
		}
	}
	return rpc.PolicyCheckFinding{}, false
}

// The sweep economics read the broker's cash rate from the book; without
// one the rule says "rate unavailable" and assumes nothing.
func TestPolicyCheckSweepEconomicsNeedTheBrokersRate(t *testing.T) {
	uneconomic := func(f *pcFiles) {
		f.protection = strings.Replace(f.protection, "min_order_notional = 3000.0", "min_order_notional = 900.0", 1)
		f.protection = strings.Replace(f.protection, "[cash.sweep.currency.USD]\nmin_maturity_days = 91", "[cash.sweep.currency.USD]\nmin_maturity_days = 28", 1)
	}
	for name, side := range map[string]*rpc.CashInterestSide{
		"no rates read":    nil,
		"rate unavailable": {State: rpc.CashInterestStateUnavailable, Reason: "the latest USD credit row is dated 2026-09-25, 6 business days ago, so the live rate is unknown", LastValueDate: "2026-09-25"},
		"rate not finite":  {State: rpc.CashInterestStateAvailable, Rate: new(math.NaN())},
		"negative rate":    {State: rpc.CashInterestStateAvailable, Rate: new(-0.002), ValueDate: "2026-10-02"},
	} {
		t.Run(name, func(t *testing.T) {
			files := pcClean()
			uneconomic(&files)
			in := pcInput(t, files)
			in.Book.CashInterest = map[string]*rpc.CashInterestSide{}
			if side != nil {
				in.Book.CashInterest["USD"] = side
			}
			r := CheckPolicy(in)
			if _, ok := pcFinding(r, "sweep_minimum_uneconomic"); ok {
				t.Fatalf("economics judged without the broker's rate: %+v", r.Findings)
			}
			if !slices.ContainsFunc(r.Skipped, func(s string) bool { return strings.HasPrefix(s, "the USD sweep economics: rate unavailable (") }) {
				t.Fatalf("no skip named the missing rate: %v", r.Skipped)
			}
			for _, a := range r.Assumptions {
				if strings.Contains(a, "cash") && strings.Contains(a, "interest") {
					t.Fatalf("a cash rate was assumed: %q", a)
				}
			}
		})
	}
	files := pcClean()
	uneconomic(&files)
	r := CheckPolicy(pcInput(t, files))
	if f, ok := pcFinding(r, "sweep_minimum_uneconomic"); !ok || !strings.Contains(f.Message, "the broker's USD cash rate of 1% (value date 2026-10-02)") || len(f.Keys) == 0 || !strings.Contains(f.Keys[len(f.Keys)-1].File, "Flex Interest Details (Tiers)") {
		t.Fatalf("economics with the broker's rate: %+v", f)
	}
}

func TestPolicyCheckCleanPolicyHasNoFindings(t *testing.T) {
	r := CheckPolicy(pcInput(t, pcClean()))
	if len(r.Findings) != 0 {
		for _, f := range r.Findings {
			t.Errorf("%s: %s", f.Rule, f.Message)
		}
	}
	if r.Status != "ok" || r.Book == nil || r.Book.NetLiquidation != 200000 {
		t.Fatalf("status %q book %+v", r.Status, r.Book)
	}
}

// TestPolicyCheckCatalogue drives every rule with synthetic files and a
// synthetic book: each case must produce its rule at its severity, and every
// catalogue entry must have a case.
func TestPolicyCheckCatalogue(t *testing.T) {
	clean := pcClean()
	replace := func(body, old, new string) string {
		if !strings.Contains(body, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(body, old, new, 1)
	}
	cases := []struct {
		name     string
		rule     string
		severity string
		edit     func(*pcFiles, *PolicyCheckInput)
		// absent lists rules that must not fire.
		absent []string
		// contains is a fragment the finding's message must carry.
		contains string
	}{
		{name: "file refused for an unknown key", rule: "file_refused", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) { f.protection += "\n[buckets.theta_hygiene]\nmax_dtee = 3\n" }, contains: "refuses protection-policy.toml"},
		{name: "sweep cap above the trading cap", rule: "cap_above_trading_max", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "max_order_notional = 9000.0\nkeep_cash", "max_order_notional = 15000.0\nkeep_cash")
			}, contains: "15,000 EUR"},
		{name: "reduction cap above the trading cap relies on delta-reducing exits", rule: "reduction_cap_above_order_cap", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "[buckets.risk_reduction]\nenabled = true\nmax_order_notional = 9000.0", "[buckets.risk_reduction]\nenabled = true\nmax_order_notional = 12000.0")
			}, absent: []string{"cap_above_trading_max"}, contains: "10,800 EUR (12,000 USD at 0.9 per USD), above the order cap in force of 10,000 EUR: the gate admits such an order only when it lowers the absolute delta"},
		{name: "an option line above the cap whose close lowers the delta is exitable", rule: "reduction_cap_above_order_cap", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.protection = replace(f.protection, "max_order_notional = 9000.0\n"+pcSweep, "max_order_notional = 12000.0\n"+pcSweep)
				in.Book.Positions = pcDeltaPositions(9000)
			}, absent: []string{"lot_above_trading_max"}, contains: "10,800 EUR"},
		{name: "an option line above the cap that hedges the stock stays unexitable", rule: "lot_above_trading_max", severity: rpc.PolicyCheckError,
			edit:     func(_ *pcFiles, in *PolicyCheckInput) { in.Book.Positions = pcDeltaPositions(-9000) },
			contains: "and closing one contract does not pass as a delta-reducing exit: the exit does not lower the absolute delta of SYNA (21,000 EUR before, 30,000 EUR after). No loss exit, budget reduction or close for it can pass the gate"},
		{name: "sweep minimum above the sweep cap", rule: "sweep_minimum_above_cap", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "min_order_notional = 3000.0", "min_order_notional = 9500.0")
			}, contains: "no EUR order can be both"},
		{name: "legacy min_tranche above the sweep cap", rule: "sweep_minimum_above_cap", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "[cash.sweep.currency.USD]\n", "[cash.sweep.currency.USD]\nmin_tranche = 12000.0\n")
			}, contains: "from min_tranche"},
		{name: "percent-of-NLV cap above the trading cap", rule: "cap_above_trading_max", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "max_order_pct_nlv = 1.0", "max_order_pct_nlv = 6.0")
			}, contains: "12,000 EUR"},
		{name: "watch above act", rule: "watch_act_inverted", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.rulebook += "single_name_watch_pct = 45.0\nsingle_name_act_pct = 40.0\n"
			}, contains: "single_name_watch_pct (45) is above single_name_act_pct (40)"},
		{name: "margin headroom act above watch reads the wrong way round", rule: "watch_act_inverted", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.rulebook += "margin_headroom_watch_pct = 10.0\nmargin_headroom_act_pct = 20.0\n"
			}, contains: "alarms as it falls"},
		{name: "drawdown warn above block", rule: "watch_act_inverted", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution += "\n[drawdown]\nwarn_consumed_pct = 40.0\nblock_consumed_pct = 30.0\n"
			}, contains: "brake latches before you are ever warned"},
		{name: "premium budget loosens under stress", rule: "regime_loosens_under_stress", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.rulebook += "\n[regime_confirmed]\npremium_budget_watch_pct = 30.0\n"
			}, contains: "loosens as the regime worsens"},
		{name: "hedge band shrinks under stress", rule: "regime_loosens_under_stress", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.rulebook += "\n[regime_early_warning]\nhedge_band_min_pct = 20.0\n"
			}, contains: "hedge_band_min_pct is lower in [regime_early_warning]"},
		{name: "active sweep with order entry off", rule: "order_entry_off_for_active_bucket", severity: rpc.PolicyCheckError,
			edit: func(_ *pcFiles, in *PolicyCheckInput) { in.Trading.Mode = config.TradingModeDisabled }, contains: "can never be placed"},
		{name: "active currency leveling with order entry off", rule: "order_entry_off_for_active_bucket", severity: rpc.PolicyCheckError,
			edit: func(_ *pcFiles, in *PolicyCheckInput) { in.Trading.Mode = config.TradingModeDisabled }, contains: "[cash.leveling].enabled = true"},
		{name: "a debit inside the leveling band", rule: "leveling_debit_inside_band", severity: rpc.PolicyCheckWarn,
			edit: func(_ *pcFiles, in *PolicyCheckInput) { in.Book.Cash["USD"] = -3000 }, contains: "inside the 10,000 EUR band"},
		{name: "settlement route ended", rule: "settlement_route_expired", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "[cash.sweep.currency.USD]\n", "[cash.sweep.currency.USD]\nsettlement_valid_through = 2026-09-01\n")
			}, contains: "ended on 2026-09-01"},
		{name: "reserve percentage out of range", rule: "file_refused", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "reserve_pct_nlv = 5.0", "reserve_pct_nlv = 150.0")
			}, contains: "reserve_pct_nlv must be a percentage"},
		{name: "constitution base differs from the account's", rule: "base_currency_mismatch", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, `base_currency = "EUR"`, `base_currency = "USD"`)
			}, contains: "counts capital in USD"},
		{name: "one option contract above the trading cap", rule: "lot_above_trading_max", severity: rpc.PolicyCheckError,
			edit: func(_ *pcFiles, in *PolicyCheckInput) {
				in.Book.Positions = append(in.Book.Positions, PolicyCheckPosition{Kind: policyCheckKindOption, Currency: "USD", Quantity: 1, MarketValueBase: 12000})
			}, contains: "12,000 EUR"},
		{name: "sweep cap at the trading cap with a USD leg", rule: "cap_without_fx_headroom", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "max_order_notional = 9000.0\nkeep_cash", "max_order_notional = 10000.0\nkeep_cash")
			}, absent: []string{"cap_above_trading_max"}, contains: "sizes each USD order at the ledger rate"},
		{name: "trading cap tiny against NLV", rule: "order_cap_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "max_order_floor_base = 10000.0\nmax_order_pct_nlv = 5.0", "max_order_floor_base = 3000.0\nmax_order_pct_nlv = 1.0")
			}, contains: "1.5% of NLV (200,000 EUR): opening or adding 10% of the book takes 7 orders, each waiting its own cycle and approval; delta-reducing exits pass whatever the cap"},
		{name: "trading cap huge against NLV", rule: "order_cap_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "max_order_floor_base = 10000.0", "max_order_floor_base = 150000.0")
				f.constitution = replace(f.constitution, "max_order_ceiling_base = 100000.0", "max_order_ceiling_base = 200000.0")
			}, contains: "more than half the book"},
		{name: "risk-reduction cap splits a trim", rule: "order_cap_splits_reduction", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "[buckets.risk_reduction]\nenabled = true\nmax_order_notional = 9000.0", "[buckets.risk_reduction]\nenabled = true\nmax_order_notional = 4000.0")
			}, contains: "into 6 orders"},
		{name: "the order cap splits only an option-line exit it still binds", rule: "order_cap_splits_reduction", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.protection += "\n[buckets.trailing_stop.options]\nenabled = true\nlimit_offset_abs = 0.05\n"
				// SYNA: 1,000 shares (+100,000) hedged by 6 puts (−54,000);
				// closing the puts raises the absolute delta, so the cap splits
				// that 72,000 EUR line into 8 orders. SYNB: 1,000 shares
				// (+100,000) and 10 long calls (+60,000); closing the calls
				// lowers it, so the larger 90,000 EUR line passes the cap
				// whole and is not counted.
				in.Book.Positions = []PolicyCheckPosition{
					{Kind: policyCheckKindStock, Currency: "USD", Quantity: 1000, MarketValueBase: 100000, ConID: 5001, Underlying: "SYNA", DollarDeltaBase: new(100000.0)},
					{Kind: policyCheckKindOption, Currency: "USD", Quantity: 6, MarketValueBase: 72000, ConID: 5101, Underlying: "SYNA", DollarDeltaBase: new(-54000.0)},
					{Kind: policyCheckKindStock, Currency: "USD", Quantity: 1000, MarketValueBase: 100000, ConID: 5002, Underlying: "SYNB", DollarDeltaBase: new(100000.0)},
					{Kind: policyCheckKindOption, Currency: "USD", Quantity: 10, MarketValueBase: 90000, ConID: 5102, Underlying: "SYNB", DollarDeltaBase: new(60000.0)},
				}
			}, contains: "the cap still binds (SYNA: the exit does not lower the absolute delta of SYNA (46,000 EUR before, 100,000 EUR after)) of 72,000 EUR into 8 orders"},
		{name: "keep_cash under 2% of NLV without the reserve design", rule: "cash_reserve_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "reserve_floor_base = 10000.0\nreserve_pct_nlv = 5.0\n", "")
				f.protection = replace(f.protection, "keep_cash = 6000.0", "keep_cash = 1000.0")
				f.protection = replace(f.protection, "keep_cash = 4000.0", "keep_cash = 0.0")
			}, contains: "keep_cash across the swept currencies keeps back 1,000 EUR, 0.5% of NLV"},
		{name: "reserve design under 2% of NLV", rule: "cash_reserve_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "reserve_floor_base = 10000.0\nreserve_pct_nlv = 5.0", "reserve_floor_base = 1000.0\nreserve_pct_nlv = 1.0")
				f.protection = replace(f.protection, "keep_cash = 6000.0", "keep_cash = 500.0")
				f.protection = replace(f.protection, "keep_cash = 4000.0", "keep_cash = 0.0")
			}, contains: "the reserve (2,000 EUR, held in EUR) and keep_cash in the other currencies keep back 2,000 EUR, 1% of NLV"},
		{name: "declared risk not all above the floor", rule: "protected_floor_vs_equity", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "protected_floor = 120000.0", "protected_floor = 180000.0")
			}, contains: "Only 20,000 EUR"},
		{name: "floor above equity", rule: "protected_floor_vs_equity", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "protected_floor = 120000.0", "protected_floor = 250000.0")
			}, contains: "effective risk capital is zero"},
		{name: "declared risk capital above NLV", rule: "declared_risk_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "protected_floor = 120000.0\ndeclared_risk_capital = 40000.0", "declared_risk_capital = 300000.0")
			}, contains: "above NLV"},
		{name: "declared risk capital tiny", rule: "declared_risk_vs_nlv", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "declared_risk_capital = 40000.0", "declared_risk_capital = 2000.0")
			}, contains: "trip on noise"},
		{name: "sweep minimum below the commission", rule: "sweep_minimum_uneconomic", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "min_order_notional = 3000.0", "min_order_notional = 900.0")
				f.protection = replace(f.protection, "[cash.sweep.currency.USD]\nmin_maturity_days = 91", "[cash.sweep.currency.USD]\nmin_maturity_days = 28")
			}, contains: "1,000 USD (900 EUR, from min_order_notional) in a 28-day bill, earns about 1.92 USD over cash: an assumed bill yield of 3.5% a year less the broker's USD cash rate of 1% (value date 2026-10-02)"},
		{name: "edited without a version bump", rule: "version_not_bumped", severity: rpc.PolicyCheckWarn,
			edit: func(_ *pcFiles, in *PolicyCheckInput) { in.FileStatus[PolicyFileRulebook] = "drift" }, contains: "did not rise"},
		{name: "retired cash interest keys still written", rule: "retired_cash_interest_key", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "[cash.sweep.currency.USD]\n", "[cash.sweep.currency.USD]\ncash_interest_rate_upper = 0.01\ncash_interest_valid_through = 2026-09-30\n")
			}, absent: []string{"dated_assumption_expired", "file_refused"}, contains: "cash_interest_rate_upper and cash_interest_valid_through, retired and no longer read"},
		{name: "directional intent expired", rule: "dated_assumption_expired", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection += "\n[buckets.trailing_stop.options]\ndirectional_intents = [{ con_id = 1, reason = \"test\", approved_at = 2026-09-01T00:00:00Z, expires_at = 2026-10-01T00:00:00Z }]\n"
			}, contains: "overrides the standing defaults"},
		{name: "directional intent ending soon", rule: "dated_assumption_expiring", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection += "\n[buckets.trailing_stop.options]\ndirectional_intents = [{ con_id = 1, reason = \"test\", approved_at = 2026-09-01T00:00:00Z, expires_at = 2026-10-10T00:00:00Z }]\n"
			}, contains: "ends in 5 days"},
		{name: "edited file still marked unreviewed", rule: "file_unreviewed", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.rulebook = PolicyUnreviewedMarker + "\n" + f.rulebook + "option_line_act_pct = 15.0\n"
			}, contains: "1 of its limits differs from Canary's defaults (option_line_act_pct)"},
		{name: "an order limit not written", rule: "order_limits_missing", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "max_order_pct_nlv = 5.0\n", "")
			}, absent: []string{"cap_above_trading_max", "order_cap_vs_nlv"}, contains: "does not write order_limits.max_order_pct_nlv, so the trading gate refuses every order preview"},
		{name: "no order limits at all", rule: "order_limits_missing", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) { f.constitution = pcConstitutionHead }, contains: "order_limits.max_order_floor_base, order_limits.max_order_pct_nlv"},
		{name: "retired trading gate differs", rule: "retired_trading_gate", severity: rpc.PolicyCheckWarn,
			edit:     func(_ *pcFiles, in *PolicyCheckInput) { in.Trading.MaxNotional = new(12000.0) },
			contains: "[trading].max_notional = 12,000 EUR is retired and no longer read; [order_limits].max_order_floor_base = 10,000 EUR decides"},
		{name: "sweep numbers not written", rule: "compiled_default_in_force", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "reserve_floor_base = 10000.0\n", "")
			}, contains: "holds until these numbers are written"},
		{name: "sweep may buy while a currency is borrowed", rule: "sweep_buys_while_borrowed", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.protection = replace(f.protection, "no_buy_while_borrowed = true", "no_buy_while_borrowed = false")
				in.Book.Cash["USD"] = -20000
			}, contains: "The account is borrowing (−20,000 USD)"},
		{name: "exempt sweep cap above the trading cap", rule: "sweep_cap_exempt", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "max_order_notional = 9000.0\nkeep_cash", "max_order_notional = 15000.0\nbills_exempt_from_trading_max_notional = true\nkeep_cash")
			}, absent: []string{"cap_above_trading_max", "cap_without_fx_headroom"}, contains: "That is intended: bills may pass the order cap up to the sweep's cap, while orders that open or add, the fallback ETF buy and conversions keep it."},
		{name: "mandate target above the maximum loss", rule: "mandate_keys_inconsistent", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 40.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
			}, absent: []string{"file_refused"}, contains: "The volatility target 40% a year is above the maximum loss 30%"},
		{name: "mandate sleeve above the target and a future start", rule: "mandate_keys_inconsistent", severity: rpc.PolicyCheckError,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2030-01-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n[mandate.sleeves]\nowner_vol_pct = 20.0\n"
			}, absent: []string{"file_refused"}, contains: "The sleeve share owner_vol_pct = 20% is above"},
		{name: "mandate written without the index hedge table", rule: "index_hedge_unplaceable", severity: rpc.PolicyCheckInfo,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
			}, absent: []string{"mandate_keys_inconsistent", "file_refused"}, contains: "Placing the Reduce index hedge is refused: the risk constitution carries no [mandate.index_hedge] table"},
		{name: "mandate risk base half the maximum loss below its high", rule: "mandate_realised_drawdown", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
				in.Mandate = &PolicyCheckMandate{Known: true, DrawdownPct: 18, Room: 0.4, Samples: 10, BaseCurrency: "EUR"}
			}, absent: []string{"mandate_keys_inconsistent", "mandate_realised_volatility"}, contains: "The risk base is 18% below its high-water mark, 60% of the mandate's maximum loss 30%"},
		{name: "mandate capital state unknown", rule: "mandate_realised_drawdown", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
				in.Mandate = &PolicyCheckMandate{Reason: "no usable equity observation"}
			}, contains: "cannot be measured: no usable equity observation"},
		{name: "mandate realised volatility above the target", rule: "mandate_realised_volatility", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, in *PolicyCheckInput) {
				f.constitution = replace(f.constitution, "schema_version = 1", "schema_version = 2") + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
				in.Mandate = &PolicyCheckMandate{Known: true, DrawdownPct: 2, Room: 0.93, Samples: 70, Vol20Pct: new(24.0), Vol60Pct: new(16.0), BaseCurrency: "EUR"}
			}, absent: []string{"mandate_realised_drawdown"}, contains: "realised volatility (24% over 20 days, annualised) is above 1.25 times the target 15%"},
		{name: "a sweep currency with no bills listed and no usable ETF", rule: "sweep_nothing_to_buy", severity: rpc.PolicyCheckWarn,
			edit: func(f *pcFiles, _ *PolicyCheckInput) {
				f.protection = replace(f.protection, "isins = [\""+synthDEBill+"\"]\n", "")
			}, contains: "EUR has nothing to buy"},
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := clean
			in := pcInput(t, f)
			tc.edit(&f, &in)
			in.Files = pcWrite(t, f)
			r := CheckPolicy(in)
			got, ok := pcFinding(r, tc.rule)
			if !ok {
				t.Fatalf("rule %s did not fire; got %v", tc.rule, pcRules(r))
			}
			// The Settings screen reads a cash key as [table].leaf; any
			// other spelling of a cash key is dropped there unseen.
			for _, f := range r.Findings {
				for _, k := range f.Keys {
					if strings.HasPrefix(k.Key, "[cash") && !strings.Contains(k.Key, "].") {
						t.Errorf("rule %s names a cash key the Settings screen cannot read: %q", f.Rule, k.Key)
					}
				}
			}
			for _, f := range r.Findings {
				if f.Rule == tc.rule && strings.Contains(f.Message, tc.contains) {
					got = f
				}
			}
			if got.Severity != tc.severity {
				t.Fatalf("severity %s, want %s", got.Severity, tc.severity)
			}
			if tc.contains != "" && !strings.Contains(got.Message, tc.contains) {
				t.Fatalf("message %q lacks %q", got.Message, tc.contains)
			}
			if len(got.Keys) == 0 {
				t.Fatal("finding names no key")
			}
			for _, rule := range tc.absent {
				if _, bad := pcFinding(r, rule); bad {
					t.Fatalf("rule %s fired too: %v", rule, pcRules(r))
				}
			}
			if (r.Errors > 0) != (r.Status == "errors") {
				t.Fatalf("status %s with %d errors", r.Status, r.Errors)
			}
		})
		covered[tc.rule] = true
	}
	for _, id := range PolicyCheckRuleIDs() {
		if !covered[id] {
			t.Errorf("catalogue rule %s has no test case", id)
		}
	}
}

func TestPolicyCheckWithoutBookSkipsBookChecks(t *testing.T) {
	f := pcClean()
	f.constitution = strings.Replace(f.constitution, `base_currency = "EUR"`, `base_currency = "USD"`, 1)
	in := pcInput(t, f)
	in.Book, in.BookSkipped, in.FileStatus = nil, "no daemon", nil
	r := CheckPolicy(in)
	if r.Book != nil {
		t.Fatal("book reported without a book")
	}
	if _, ok := pcFinding(r, "base_currency_mismatch"); ok {
		t.Fatal("a book check ran without a book")
	}
	joined := strings.Join(r.Skipped, "\n")
	for _, want := range []string{"every check against the live book: no daemon", "version-bump drift"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("skipped %q lacks %q", joined, want)
		}
	}
}

func TestPolicyCheckEconomicsNamesItsAssumptions(t *testing.T) {
	r := CheckPolicy(pcInput(t, pcClean()))
	if !slices.ContainsFunc(r.Assumptions, func(a string) bool { return strings.Contains(a, "US Treasury bill: assumed yield") }) {
		t.Fatalf("assumptions %v lack the USD bill assumption", r.Assumptions)
	}
}

func TestPolicyCheckAbsentFilesRunDefaults(t *testing.T) {
	in := pcInput(t, pcFiles{})
	r := CheckPolicy(in)
	for _, f := range r.Files {
		if f.State != policyCheckFileAbsent {
			t.Fatalf("%s state %s", f.Policy, f.State)
		}
	}
	// Without a constitution there are no order limits, so the trading gate
	// refuses every order preview: that is the one error the defaults carry.
	if r.Errors != 1 || !slices.Equal(pcRules(r), []string{"order_limits_missing"}) {
		t.Fatalf("defaults produced errors: %v", pcRules(r))
	}
}

func TestPolicyCheckBookFromAccount(t *testing.T) {
	mv := 9000.0
	acct := &rpc.AccountResult{BaseCurrency: "EUR", NetLiquidation: 100000,
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 7000, CashObserved: true},
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "USD", CashCcy: 2000, CashObserved: true, ExchangeRate: 0.9}}}
	spot := 90.0
	delta := 0.5
	rate := 0.9
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "syna", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 10, Mark: 90, MarketValueBase: &mv, FXRate: &rate}},
		Options: []rpc.PositionView{
			{Symbol: "SYNA", SecType: "OPTION", ConID: 2, Currency: "USD", Quantity: 1, MarketValue: 1000, Delta: &delta, Underlying: &spot, FXRate: &rate},
			{Symbol: "SYNA", SecType: "OPTION", ConID: 3, Currency: "USD", Quantity: 2, MarketValue: 1000, FXRate: &rate},
			{Symbol: "SYNA", SecType: "OPTION", ConID: 4, Currency: "USD", Quantity: 1, MarketValue: 1000, Delta: &delta, Underlying: &spot},
		}}
	b := PolicyCheckBookFrom(acct, pos)
	if b == nil || b.Cash["EUR"] != 7000 || b.Cash["USD"] != 2000 || b.FXToBase["USD"] != 0.9 {
		t.Fatalf("book %+v", b)
	}
	if len(b.Positions) != 4 || b.Positions[1].MarketValueBase != 900 {
		t.Fatalf("positions %+v", b.Positions)
	}
	// The deltas the trading gate measures (bookdelta.LegBase), in base at each
	// row's own rate: 10 shares × 90 × 0.9, and 0.5 × 1 contract × 100 × 90
	// × 0.9. A row without a delta stays unmeasured, and so does a row
	// without its own FX rate: the account's rate is no fallback, because
	// the gate has none.
	if p := b.Positions[0]; p.Underlying != "SYNA" || p.ConID != 1 || p.DollarDeltaBase == nil || *p.DollarDeltaBase != 810 {
		t.Fatalf("stock delta %+v", p)
	}
	if p := b.Positions[1]; p.Underlying != "SYNA" || p.DollarDeltaBase == nil || *p.DollarDeltaBase != 4050 {
		t.Fatalf("option delta %+v", p)
	}
	if p := b.Positions[2]; p.DollarDeltaBase != nil {
		t.Fatalf("an option without a delta was measured: %+v", p)
	}
	if p := b.Positions[3]; p.DollarDeltaBase != nil {
		t.Fatalf("an option without its FX rate was measured from the account's rate: %+v", p)
	}
	if lowers, known, why := b.exitLowersAbsoluteDelta(b.Positions[1], 1, risk.RulebookPolicy{}); known || lowers || why != "its delta, or that of another line in the book, cannot be measured" {
		t.Fatalf("an underlying with an unmeasured line must read unknown: %v %v %q", lowers, known, why)
	}
	b.Positions = b.Positions[:2]
	if lowers, known, why := b.exitLowersAbsoluteDelta(b.Positions[1], 1, risk.RulebookPolicy{}); !known || !lowers || why != "" {
		t.Fatalf("closing the long call on a net-long underlying must lower its absolute delta: %v %v %q", lowers, known, why)
	}
	// A futures row carries delta the gate does not measure: the book names
	// it and no exit can be judged, as the gate fails closed on it.
	pos.Stocks = append(pos.Stocks, rpc.PositionView{Symbol: "SYNF", SecType: rpc.SecTypeFuture, ConID: 9, Currency: "USD", Quantity: -1, Multiplier: 50, Mark: 4000, MarketValue: -200000})
	withFuture := PolicyCheckBookFrom(acct, pos)
	if len(withFuture.UnmeasuredLines) != 1 || withFuture.UnmeasuredLines[0] != "the SYNF FUTURE line is not a stock, ETF or option, so Canary has no delta for it" {
		t.Fatalf("unmeasured lines = %v", withFuture.UnmeasuredLines)
	}
	withFuture.Positions = withFuture.Positions[:2]
	if _, known, why := withFuture.exitLowersAbsoluteDelta(withFuture.Positions[1], 1, risk.RulebookPolicy{}); known || !strings.Contains(why, "SYNF FUTURE line") {
		t.Fatalf("a futures row must keep every exit unknown and be named: %v %q", known, why)
	}
	// The check's verdict is the gate's: the same evidence and arithmetic.
	ev := bookdelta.Evidence{Current: true, Underlying: "SYNA", BaseCurrency: "EUR", NetBefore: 810 + 4050, BookBefore: 810 + 4050,
		Legs: map[int]bookdelta.Leg{2: {Quantity: 1, UnitBase: 4050}}}
	if ok, why := deltaReducingExit(rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: 1, Contract: rpc.ContractParams{ConID: 2, Symbol: "SYNA", SecType: "OPT"}},
		rpc.OrderPositionImpact{Before: 1, After: 0, Effect: rpc.OrderPositionEffectClose}, ev, protectiveExitInventory{Current: true}); !ok || why != "" {
		t.Fatalf("gate verdict %v %q disagrees with the check", ok, why)
	}
	if PolicyCheckBookFrom(&rpc.AccountResult{BaseCurrency: "EUR"}, nil) != nil {
		t.Fatal("a zero-NLV account made a book")
	}
}

func TestPolicyCheckNumberFormatting(t *testing.T) {
	for v, want := range map[float64]string{0: "0", 1000: "1,000", 1234567.5: "1,234,567.5", 2.676: "2.68", -9500: "-9,500", 0.999: "1"} {
		if got := riskcapital.FormatNumber(v); got != want {
			t.Errorf("policyCheckNumber(%v) = %q, want %q", v, got, want)
		}
	}
}

// Where a rule's CLI text names file keys and cents, the finding carries the
// sentence the Settings screen shows instead (Screen): the screen's labels,
// whole units in the screen's money format, and what the owner can do there.
// The CLI message keeps its words, and cashPolicyFindings prefers the
// sentence.
func TestPolicyCheckScreenSentencesReachTheSettingsScreen(t *testing.T) {
	exempt := func(f *pcFiles) {
		f.protection = strings.Replace(f.protection, "max_order_notional = 9000.0\nkeep_cash", "max_order_notional = 15000.0\nbills_exempt_from_trading_max_notional = true\nkeep_cash", 1)
	}
	for _, tc := range []struct {
		name, rule string
		edit       func(*pcFiles, *PolicyCheckInput)
		screen     string
		// cli is a fragment the CLI message keeps.
		cli string
	}{
		{"exemption used, whole units", "sweep_cap_exempt", func(f *pcFiles, in *PolicyCheckInput) { exempt(f); in.Book.NetLiquidation = 255559 },
			"Bill orders may go up to 15,000 EUR; all other sweep and leveling orders stay within the 12,778 EUR order cap.", "That is intended: bills may pass the order cap"},
		{"exemption not used", "sweep_cap_exempt", func(f *pcFiles, _ *PolicyCheckInput) {
			f.protection = strings.Replace(f.protection, "no_buy_while_borrowed = true\n", "no_buy_while_borrowed = true\nbills_exempt_from_trading_max_notional = true\n", 1)
		}, "The sweep's largest order is within the order cap now, so this switch changes nothing.", "the exemption is not used"},
		{"order entry off for the sweep and leveling", "order_entry_off_for_active_bucket", func(_ *pcFiles, in *PolicyCheckInput) { in.Trading.Mode = config.TradingModeDisabled },
			"Order entry is off in Canary, so sweep orders and leveling repayments can never be placed. Set Orders to Observe only and switch Currency leveling off, or turn order entry on.", "can never be placed"},
		{"order entry off for the sweep alone", "order_entry_off_for_active_bucket", func(f *pcFiles, in *PolicyCheckInput) {
			in.Trading.Mode = config.TradingModeDisabled
			f.protection = strings.Replace(f.protection, pcLeveling, "", 1)
		}, "Order entry is off in Canary, so sweep orders can never be placed. Set Orders to Observe only, or turn order entry on.", "[cash.sweep].mode = active"},
		// A currency kept as cash on purpose is no gap.
		{"nothing to buy in one currency", "sweep_nothing_to_buy", func(f *pcFiles, _ *PolicyCheckInput) {
			f.protection = strings.Replace(f.protection, "isins = [\""+synthDEBill+"\"]\n", "", 1) + "\n[cash.sweep.currency.GBP]\ninstruments = [\"none\"]\n"
		}, "Nothing to buy in EUR: the policy file lists no bills or fallback ETF for it, so it stays in cash.", "no isins are listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pcClean()
			in := pcInput(t, f)
			tc.edit(&f, &in)
			in.Files = pcWrite(t, f)
			r := CheckPolicy(in)
			got, ok := pcFinding(r, tc.rule)
			if !ok {
				t.Fatalf("rule %s did not fire; got %v", tc.rule, pcRules(r))
			}
			if got.Screen != tc.screen {
				t.Fatalf("screen sentence %q, want %q", got.Screen, tc.screen)
			}
			if !strings.Contains(got.Message, tc.cli) {
				t.Fatalf("CLI message %q lost %q", got.Message, tc.cli)
			}
			shown := cashPolicyFindings(r)
			i := slices.IndexFunc(shown, func(x rpc.CashPolicyFinding) bool { return x.Rule == tc.rule })
			if i < 0 || shown[i].Text != tc.screen {
				t.Fatalf("the settings screen reads %+v, want %q", shown, tc.screen)
			}
		})
	}
}

func TestPolicyCheckDocsListEveryRule(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "docs", "understand", "policy.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range PolicyCheckRuleIDs() {
		if !strings.Contains(string(data), "`"+id+"`") {
			t.Errorf("docs/docs/understand/policy.md does not list rule %s", id)
		}
	}
}

// The realised mandate checks read figures only the daemon measures. When
// a daemon answered the files but reported none (a daemon older than the
// CLI) the skip says so; without a daemon it says that.
func TestPolicyCheckSaysWhyTheMandateFiguresAreMissing(t *testing.T) {
	f := pcClean()
	f.constitution = strings.Replace(f.constitution, "schema_version = 1", "schema_version = 2", 1) + "\n[mandate]\nmax_loss_pct = 30.0\nvol_target_pct = 15.0\ntax_reserve_base = 70000.0\nstarted_at = \"2026-10-01\"\ngap_shock_pct = 25.0\ngap_room_pct = 33.3\n"
	in := pcInput(t, f)
	in.FileStatus, in.Mandate = map[string]string{}, nil
	joined := strings.Join(CheckPolicy(in).Skipped, "\n")
	if !strings.Contains(joined, "the mandate's realised drawdown and volatility: the daemon reported no mandate figures (a daemon older than this CLI), so the risk base's history is unknown") {
		t.Fatalf("skipped %q", joined)
	}
	in.FileStatus = nil
	if joined = strings.Join(CheckPolicy(in).Skipped, "\n"); !strings.Contains(joined, "the mandate's realised drawdown and volatility: no daemon answered, so the risk base's history is unknown") {
		t.Fatalf("skipped %q", joined)
	}
	in.FileStatus, in.Mandate = map[string]string{}, &PolicyCheckMandate{Reason: "no usable equity observation"}
	r := CheckPolicy(in)
	if joined = strings.Join(r.Skipped, "\n"); strings.Contains(joined, "realised drawdown and volatility") {
		t.Fatalf("skipped with the figures given: %q", joined)
	}
	if _, ok := pcFinding(r, "mandate_realised_drawdown"); !ok {
		t.Fatalf("the realised check did not run: %+v", r.Findings)
	}
	// The view round-trips to the CLI's input, nil for nil.
	if PolicyCheckMandateFromView(nil) != nil || (*PolicyCheckMandate)(nil).View() != nil {
		t.Fatal("nil does not round-trip to nil")
	}
	m := &PolicyCheckMandate{Known: true, DrawdownPct: 2, Room: 0.93, Samples: 70, Vol20Pct: new(24.0), Vol60Pct: new(16.0), BaseCurrency: "EUR"}
	if got := PolicyCheckMandateFromView(m.View()); got.Known != m.Known || got.DrawdownPct != m.DrawdownPct || got.Room != m.Room || got.Samples != m.Samples || *got.Vol20Pct != 24 || *got.Vol60Pct != 16 || got.BaseCurrency != "EUR" {
		t.Fatalf("round trip %+v", got)
	}
}
