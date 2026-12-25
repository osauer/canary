// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The daemon may be allowed to submit a closed list of protection buckets.
// The cash sweep has its own authority under [cash], and a core or strategy
// rebalance is never pre-authorisable.
func TestPreAuthorisableProtectionBucketsAreClosed(t *testing.T) {
	for bucket, want := range map[string]bool{
		rpc.PreAuthorisedBucketMandateReduction:  true,
		"mandate_reductions":                     false,
		rpc.PreAuthorisedBucketCashSweep:         false,
		rpc.TradeProposalBucketCoreRebalance:     false,
		rpc.TradeProposalBucketStrategyRebalance: false,
	} {
		if got := validPreAuthorisedBucket(bucket); got != want {
			t.Errorf("%s pre-authorisable = %v, want %v", bucket, got, want)
		}
	}
}

func TestValidateOptionExitPolicyRequiresExactSortedIntentAndDAY(t *testing.T) {
	pol := enabledOptionExitPolicy()
	if err := ValidateProtection(pol); err != nil {
		t.Fatalf("approved policy: %v", err)
	}

	pol.Buckets.TrailingStop.Options.DirectionalIntents = []DirectionalIntent{
		{ConID: 42, Reason: "first", ApprovedAt: optionExitTestTime().Add(-time.Hour), ExpiresAt: optionExitTestTime().Add(time.Hour)},
		{ConID: 41, Reason: "second", ApprovedAt: optionExitTestTime().Add(-time.Hour), ExpiresAt: optionExitTestTime().Add(time.Hour)},
	}
	if err := ValidateProtection(pol); err == nil {
		t.Fatal("expected unsorted exact-contract intent to fail")
	}

	pol = enabledOptionExitPolicy()
	pol.Buckets.TrailingStop.Options.TIF = rpc.OrderTIFGTC
	if err := ValidateProtection(pol); err == nil {
		t.Fatal("expected option GTC trail to fail")
	}

	pol = enabledOptionExitPolicy()
	pol.Buckets.TrailingStop.Options.OrderType = rpc.OrderTypeTRAIL
	if err := ValidateProtection(pol); err == nil {
		t.Fatal("expected option TRAIL market trigger to fail")
	}
}

func TestValidateOptionExitPolicyRefusesImplicitLimitOffsetOnActivation(t *testing.T) {
	pol := enabledOptionExitPolicy()
	pol.Buckets.TrailingStop.Options.limitOffsetExplicit = false
	if err := ValidateProtection(pol); err == nil {
		t.Fatal("enabled option exits inherited an unapproved dormant limit offset")
	}
}

func TestValidateOptionExitPolicyRejectsTOMLNonFiniteValues(t *testing.T) {
	for _, raw := range []string{"value = nan", "value = +inf", "value = -inf"} {
		var fixture struct {
			Value float64 `toml:"value"`
		}
		if _, err := toml.Decode(raw, &fixture); err != nil {
			t.Fatalf("decode %q: %v", raw, err)
		}
		if !math.IsNaN(fixture.Value) && !math.IsInf(fixture.Value, 0) {
			t.Fatalf("fixture %q did not produce non-finite value", raw)
		}
		pol := enabledOptionExitPolicy()
		pol.Buckets.TrailingStop.Options.ProfitArmGainPct = fixture.Value
		if err := ValidateProtection(pol); err == nil {
			t.Fatalf("policy accepted %q", raw)
		}
	}
}

func TestCurrencyLevelingPolicyValidation(t *testing.T) {
	for name, edit := range map[string]func(*CurrencyLeveling){
		"zero band":       func(p *CurrencyLeveling) { p.TriggerBase = new(0.0) },
		"negative":        func(p *CurrencyLeveling) { p.CushionBase = new(-1.0) },
		"zero slippage":   func(p *CurrencyLeveling) { p.MaxSlippageBP = new(0.0) },
		"wide slippage":   func(p *CurrencyLeveling) { p.MaxSlippageBP = new(500.0) },
		"zero payback":    func(p *CurrencyLeveling) { p.PaybackDays = new(0) },
		"payback a year+": func(p *CurrencyLeveling) { p.PaybackDays = new(400) },
		"lowercase table": func(p *CurrencyLeveling) {
			p.Currency = map[string]LevelingCurrency{"usd": {}}
		},
	} {
		p := levelingPolicy()
		edit(p)
		if err := validateCurrencyLevelingPolicy("currency_leveling", p); err == nil {
			t.Errorf("%s: accepted %+v", name, p)
		}
	}
	if err := validateCurrencyLevelingPolicy("currency_leveling", levelingPolicy()); err != nil {
		t.Fatal(err)
	}
	// A key the table no longer has is refused, so a stale file says so.
	if _, _, err := ParseProtection([]byte(pcProtectionHead + "\n[cash.leveling]\nenabled = true\nmode = \"active\"\n")); err == nil {
		t.Fatal("a removed key was accepted")
	}
}

// policy ensure writes payback_days into a table that lacks it, leaving every
// value the owner wrote as it was.
func TestCurrencyLevelingEnsureWritesPaybackDays(t *testing.T) {
	file := pcProtectionHead + "\n[cash.leveling]\nenabled = true\ntrigger_base = 12000.0\ncushion_base = 250.0\nmax_slippage_bp = 2.0\n"
	before, _, err := ParseProtection([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if missing := before.Cash.Leveling.MissingNumbers(); strings.Join(missing, ",") != "payback_days" {
		t.Fatalf("missing = %v, want payback_days", missing)
	}
	out, changes, _, err := migrateProtectionPolicyFile([]byte(file), "v9.9.9")
	if err != nil || !slices.Contains(changes, "added cash.leveling.payback_days = 30") {
		t.Fatalf("changes = %v, %v", changes, err)
	}
	after, _, err := ParseProtection(out)
	l := after.Cash.Leveling
	if err != nil || l == nil || l.PaybackDays == nil || *l.PaybackDays != 30 || *l.TriggerBase != 12000 || !l.Enabled || len(l.MissingNumbers()) != 0 {
		t.Fatalf("after ensure = %+v, %v", l, err)
	}
	if !currencyLevelingMaterialisationPreserves(before.Cash.Leveling, l) {
		t.Fatal("ensure changed a value the owner wrote")
	}
	changed := *l
	changed.PaybackDays = new(31)
	if currencyLevelingMaterialisationPreserves(before.Cash.Leveling, &changed) {
		t.Fatal("a payback_days other than the written default passed as materialisation")
	}
}
