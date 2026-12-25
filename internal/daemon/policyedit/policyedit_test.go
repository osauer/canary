// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyedit

import (
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// sweepPolicy is a sweep with every sizing number written.
func sweepPolicy(mode string) policyfiles.Protection {
	p := policyfiles.DefaultProtection()
	p.PolicyVersion = 9
	p.Cash.Sweep = &policyfiles.CashSweep{Enabled: true, Mode: mode, MaxOrderNotional: 1e6, Currency: map[string]policyfiles.SweepCurrency{},
		MinOrderNotional: new(0.0), MaxOrderPctNLV: new(0.0), ReserveFloorBase: new(0.0), ReservePctNLV: new(0.0), OrderStepBase: new(0.0), NoBuyWhileBorrowed: new(true)}
	return p
}

// Owner question 4: Reset restores Canary's written numbers and rules only.
func TestCashPolicyResetCoversNumbersAndRulesOnly(t *testing.T) {
	var got []string
	for _, sp := range settings {
		if sp.reset() {
			got = append(got, sp.key(""))
		}
	}
	want := []string{"cash.leveling.trigger_base", "cash.leveling.cushion_base", "cash.leveling.max_slippage_bp", "cash.leveling.payback_days",
		"cash.sweep.reserve_floor_base", "cash.sweep.reserve_pct_nlv", "cash.sweep.min_order_notional", "cash.sweep.max_order_notional",
		"cash.sweep.max_order_pct_nlv", "cash.sweep.no_buy_while_borrowed", "cash.sweep.bills_exempt_from_trading_max_notional",
		"cash.sweep.order_step_base", "cash.sweep.keep_cash",
		"order_limits.max_order_floor_base", "order_limits.max_order_pct_nlv", "order_limits.max_option_contracts"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("reset covers %v, want %v", got, want)
	}
}

// A switched-on feature that still lacks numbers says it waits and for which;
// a sweep already on names its rows' next state. A setting the daemon's own
// sending already covers adds no sentence of its own.
func TestCashPolicyConsequencesNameWhatAFeatureWaitsFor(t *testing.T) {
	one := func(section, leaf string, from, to any) []edit {
		for _, sp := range settings {
			if sp.section == section && sp.leaf == leaf && !sp.perCurrency {
				return []edit{{key: sp.key(""), spec: sp, from: from, to: to}}
			}
		}
		t.Fatalf("no key %s.%s", section, leaf)
		return nil
	}
	policy := func(mode string, enabled bool) policyfiles.Protection {
		p := sweepPolicy(mode)
		p.Cash.Sweep.Enabled, p.Cash.Sweep.KeepCash = enabled, new(5000.0)
		p.Cash.Leveling = &policyfiles.CurrencyLeveling{Enabled: true}
		return p
	}
	sweepWaits := policy(rpc.CashSweepModeActive, true)
	sweepWaits.Cash.Sweep.KeepCash = nil
	for _, tc := range []struct {
		name  string
		after policyfiles.Protection
		edits []edit
		want  string
	}{
		{name: "leveling without numbers", after: policy(rpc.CashSweepModeShadow, true), edits: one(rpc.CashPolicySectionLeveling, "enabled", false, true), want: "Currency leveling is switched on and waits until the file has its "},
		{name: "sweep without a float", after: sweepWaits, edits: one(rpc.CashPolicySectionSweep, "enabled", false, true), want: "The cash sweep is switched on and waits until the file has its "},
		{name: "sweep on and active", after: policy(rpc.CashSweepModeActive, true), edits: one(rpc.CashPolicySectionSweep, "enabled", false, true), want: "The cash sweep starts proposing bill orders for you to approve."},
		{name: "sweep on in observe only", after: policy(rpc.CashSweepModeShadow, true), edits: one(rpc.CashPolicySectionSweep, "enabled", false, true), want: "The cash sweep starts in Observe only: it lists the bills it would buy and sends no order."},
		{name: "active while the sweep is off", after: policy(rpc.CashSweepModeActive, false), edits: one(rpc.CashPolicySectionSweep, "mode", "shadow", "active"), want: "Once the sweep is on, its rows become proposals you can approve."},
		{name: "active without a float", after: sweepWaits, edits: one(rpc.CashPolicySectionSweep, "mode", "shadow", "active"), want: "Once the file has the sweep's "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := consequencesOf(state{p: policy(rpc.CashSweepModeShadow, false)}, state{p: tc.after}, tc.edits, Book{Base: "EUR"})
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Fatalf("consequences %q, want one starting %q", got, tc.want)
			}
		})
	}
	sends := policy(rpc.CashSweepModeActive, true)
	sends.Cash.PreAuthorised = []string{rpc.PreAuthorisedBucketCashSweep}
	got := consequencesOf(state{p: policy(rpc.CashSweepModeActive, false)}, state{p: sends}, one(rpc.CashPolicySectionSweep, "enabled", false, true), Book{Base: "EUR"})
	if len(got) != 1 || !strings.HasPrefix(got[0], "The daemon will send sweep orders itself, ") {
		t.Fatalf("consequences %q, want only that the daemon sends", got)
	}
}

// Every setting that can let more reach the broker says so in a sentence when
// it does, so a save that loosens it always needs the owner's device.
func TestEveryLooseningSettingHasASentence(t *testing.T) {
	loosen := map[string][2]any{
		"cash.leveling.enabled": {false, true}, "cash.leveling.trigger_base": {10000.0, 5000.0}, "cash.leveling.cushion_base": {250.0, 500.0},
		"cash.leveling.max_slippage_bp": {2.0, 5.0}, "cash.leveling.payback_days": {30, 60}, "cash.leveling.currency.USD.deliberate_carry": {true, false},
		"cash.sweep.enabled": {false, true}, "cash.sweep.mode": {"shadow", "active"}, "cash.sweep.reserve_floor_base": {10000.0, 5000.0},
		"cash.sweep.reserve_pct_nlv": {10.0, 5.0}, "cash.sweep.min_order_notional": {20000.0, 10000.0}, "cash.sweep.max_order_notional": {50000.0, 80000.0},
		"cash.sweep.max_order_pct_nlv": {10.0, 20.0}, "cash.sweep.no_buy_while_borrowed": {true, false}, "cash.sweep.bills_exempt_from_trading_max_notional": {false, true},
		"cash.sweep.keep_cash": {5000.0, 1000.0}, "cash.sweep.currency.USD.keep_cash": {8000.0, 1000.0},
		"order_limits.max_order_floor_base": {10000.0, 15000.0}, "order_limits.max_order_pct_nlv": {10.0, 20.0}, "order_limits.max_option_contracts": {10, 100},
	}
	for _, sp := range settings {
		key := sp.key("")
		if sp.perCurrency {
			key = sp.key("USD")
		}
		move, ok := loosen[key]
		if ok != (sp.more != nil) {
			t.Fatalf("%s: in the table %v, can loosen %v", key, ok, sp.more != nil)
		}
		if !ok {
			continue
		}
		before, after := sweepPolicy(rpc.CashSweepModeShadow), sweepPolicy(rpc.CashSweepModeShadow)
		before.Cash.Leveling, after.Cash.Leveling = &policyfiles.CurrencyLeveling{Enabled: true}, &policyfiles.CurrencyLeveling{Enabled: true}
		ccy := ""
		if sp.perCurrency {
			ccy = "USD"
			before.Cash.Sweep.Currency[ccy] = policyfiles.SweepCurrency{KeepCash: new(8000.0)}
			after.Cash.Sweep.Currency[ccy] = policyfiles.SweepCurrency{KeepCash: new(1000.0)}
		}
		if got := consequencesOf(state{p: before}, state{p: after}, []edit{{key: key, spec: sp, ccy: ccy, from: move[0], to: move[1]}}, Book{Base: "EUR"}); len(got) == 0 {
			t.Errorf("%s from %v to %v says nothing", key, move[0], move[1])
		}
	}
}

// Acceptance 1: Balanced is Canary's defaults by construction, and the table
// carries the owner's numbers. The ceiling is covered by no preset.
func TestCashPolicyBalancedIsCanarysDefaultsAndTheTableIsTheOwners(t *testing.T) {
	tables := presetTables()
	if len(tables) != 1 || tables[0].revision != "2026-10-07" {
		t.Fatalf("tables %+v", tables)
	}
	balanced, _ := presetByID(rpc.CashPolicyPresetBalanced)
	for key, want := range map[string]any{
		"cash.sweep.reserve_floor_base": writtenDefaults["cash.sweep.reserve_floor_base"], "cash.sweep.reserve_pct_nlv": writtenDefaults["cash.sweep.reserve_pct_nlv"],
		"order_limits.max_order_floor_base": policyfiles.OrderLimitsWriteFloorBase, "order_limits.max_order_pct_nlv": policyfiles.OrderLimitsWritePctNLV, "order_limits.max_option_contracts": policyfiles.OrderLimitsWriteOptionQty,
	} {
		if !same(balanced.values[key], want) {
			t.Fatalf("Balanced %s = %v, Canary writes %v", key, balanced.values[key], want)
		}
	}
	want := map[string][5]float64{ // reserve floor, reserve pct, cap floor, cap pct, contracts
		rpc.CashPolicyPresetCautious:   {15000, 15, 5000, 5, 5},
		rpc.CashPolicyPresetBalanced:   {10000, 10, 10000, 10, 10},
		rpc.CashPolicyPresetAggressive: {10000, 5, 15000, 20, 100},
	}
	for id, w := range want {
		p, _ := presetByID(id)
		for i, key := range coveredKeys {
			if got, _ := Number(p.values[key]); got != w[i] {
				t.Fatalf("%s %s = %v, want %v", id, key, got, w[i])
			}
		}
		if _, covered := p.values["order_limits.max_order_ceiling_base"]; covered || len(p.values) != len(coveredKeys) {
			t.Fatalf("%s covers %v", id, p.values)
		}
	}
}

// An earlier table keeps its name.
func TestCashPolicyStanceNamesAnEarlierTable(t *testing.T) {
	earlier := presetTable{revision: "2026-09-01", presets: []presetDef{{id: rpc.CashPolicyPresetBalanced, label: "Balanced", explainer: "Canary's defaults for these sizes.",
		values: map[string]any{"cash.sweep.reserve_floor_base": 10000.0, "cash.sweep.reserve_pct_nlv": 10.0, "order_limits.max_order_floor_base": 10000.0, "order_limits.max_order_pct_nlv": 5.0, "order_limits.max_option_contracts": 5}}}}
	old := stanceOf(append(presetTables(), earlier), earlier.presets[0].values)
	if old.ID != rpc.CashPolicyPresetBalanced || old.Label != "Balanced (values of 2026-09-01)" || old.Revision != "2026-09-01" {
		t.Fatalf("earlier table reads %+v", old)
	}
	if p := stanceOf(presetTables(), earlier.presets[0].values); p.ID != rpc.CashPolicyPresetCustom {
		t.Fatalf("without the earlier table the old values read %+v", p)
	}
}
