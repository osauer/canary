// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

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

func pcWrite(t *testing.T, f pcFiles) policyfiles.FileSet {
	t.Helper()
	dir := t.TempDir()
	set := policyfiles.FileSet{}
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
func pcBook() *policyfiles.CheckBook {
	return &policyfiles.CheckBook{BaseCurrency: "EUR", NetLiquidation: 200000, AsOf: pcNow,
		Cash:     map[string]float64{"EUR": 20000, "USD": 5000},
		FXToBase: map[string]float64{"EUR": 1, "USD": 0.9},
		// The broker's USD credit rate on the Friday before pcNow.
		CashInterest: map[string]*rpc.CashInterestSide{"USD": {State: rpc.CashInterestStateAvailable, Rate: new(0.01), Tier: "1", ValueDate: "2026-10-02"}},
		Positions: []policyfiles.CheckPosition{
			{Kind: "stock", Currency: "USD", Quantity: 100, MarketValueBase: 30000},
			{Kind: "option", Currency: "USD", Quantity: 10, MarketValueBase: 20000},
		},
		PositionsKnown: true}
}

var pcNow = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)

func pcClean() pcFiles {
	return pcFiles{rulebook: pcRulebookHead, protection: pcProtectionHead + `
[buckets.risk_reduction]
enabled = true
max_order_notional = 9000.0
` + pcSweep + pcLeveling, constitution: pcConstitution}
}

func pcInput(t *testing.T, f pcFiles) policyfiles.CheckInput {
	t.Helper()
	tr := config.Trading{Mode: config.TradingModeLive}.WithDefaults()
	return policyfiles.CheckInput{Now: pcNow, Files: pcWrite(t, f), ConfigPath: "/x/config.toml", Trading: tr,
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

func templateFor(name, release string) []byte {
	switch name {
	case "rulebook":
		return policyfiles.RulebookTemplate(release)
	case "protection":
		return policyfiles.ProtectionTemplate(release)
	case "opportunity":
		return policyfiles.OpportunityTemplate(release)
	default:
		return policyfiles.ConstitutionTemplate(release)
	}
}

// policyTestSet places every policy file under one temporary directory.
func policyTestSet(t *testing.T) policyfiles.FileSet {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "policies")
	return policyfiles.FileSet{
		Rulebook:     filepath.Join(dir, "rulebook-policy.toml"),
		Protection:   filepath.Join(dir, "protection-policy.toml"),
		Opportunity:  filepath.Join(dir, "opportunity-policy.toml"),
		Constitution: filepath.Join(dir, "risk-policy.toml"),
	}
}

func writePolicyTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRulebookTestFile(t, path, body)
}

func ensureActions(actions []policyfiles.FileAction) map[string]policyfiles.FileAction {
	out := map[string]policyfiles.FileAction{}
	for _, a := range actions {
		out[a.Policy] = a
	}
	return out
}

func readPolicyTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func applyReviewedTestConversions(t *testing.T, set policyfiles.FileSet, opts policyfiles.EnsureOptions) []policyfiles.FileAction {
	t.Helper()
	previewOpts := opts
	previewOpts.DryRun = true
	opts.Approved = map[string]policyfiles.MigrationApproval{}
	for _, a := range policyfiles.EnsureFiles(set, previewOpts) {
		if a.Action == policyfiles.ActionFailed {
			t.Fatalf("preview failed: %+v", a)
		}
		if a.Action == policyfiles.ActionWouldMigrate {
			opts.Approved[a.Policy] = policyfiles.MigrationApproval{Path: a.Path, BeforeSHA256: a.BeforeSHA256, AfterSHA256: a.AfterSHA256}
		}
	}
	if len(opts.Approved) == 0 {
		t.Fatal("fixture has no conversion")
	}
	return policyfiles.EnsureFiles(set, opts)
}

// mandateDefaultsBase is a complete current constitution with an active
// [mandate] and neither hedge nor fallback table.
func mandateDefaultsBase() string {
	return strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + testOrderLimitsTOML + mandateTableTOML
}

// legacyCashFile is a synthetic owner file in the old layout: the sweep under
// [buckets.cash_sweep] with a currency table and comments, its
// pre-authorisation in [authority].
const legacyCashFile = pcProtectionHead + `pre_authorised = ["trailing_stop", "cash_sweep"]
veto_window = "45m"

[buckets.trailing_stop]
enabled = true

[buckets.cash_sweep]  # my sweep
enabled = true
mode = "shadow"
max_order_notional = 12000.0
max_order_pct_nlv = 10.0
min_order_notional = 20000.0
reserve_floor_base = 10000.0
reserve_pct_nlv = 10.0
order_step_base = 1000.0
keep_cash = 5000.0  # float per currency
bills_exempt_from_trading_max_notional = true
no_buy_while_borrowed = true

[buckets.cash_sweep.currency.EUR]
fallback = "none"
keep_cash = 6000.0

[cash.leveling]
enabled = false
trigger_base = 10000.0
cushion_base = 250.0
max_slippage_bp = 2.0
payback_days = 30
`

const cashSweepPolicyHead = `
kind = "canary.protection_policy"
schema_version = 1
policy_id = "protection-mvp"
policy_version = 7
[authority]
close_reduce_only = true
auto_submit = false
`

func setSweepCcy(b *policyfiles.CashSweep, ccy string, change func(*policyfiles.SweepCurrency)) {
	c := b.ForCurrency(ccy)
	change(&c)
	if b.Currency == nil {
		b.Currency = map[string]policyfiles.SweepCurrency{}
	}
	b.Currency[ccy] = c
}
