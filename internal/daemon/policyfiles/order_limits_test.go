// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/risk"
)

// policy ensure writes [order_limits] from config.toml [trading] as written,
// the compiled value where a key is absent, plus the scaled-cap keys, and
// raises policy_version; a written key is never changed.
func TestConstitutionMigrationWritesOrderLimitsFromConfig(t *testing.T) {
	explicit := config.Trading{MaxNotional: new(12000.0), MaxOptionContracts: new(3), AllowStockShort: new(true)}
	out, changes, _, err := migrateConstitutionPolicyFileFrom(explicit, true, true)([]byte(orderLimitsMigrationConstitution), "test")
	if err != nil {
		t.Fatal(err)
	}
	c := decodeTestConstitution(t, out)
	o := c.OrderLimits
	if c.PolicyVersion != 6 || o == nil || *o.MaxOrderFloorBase != 12000 || *o.MaxOrderPctNLV != 10 || *o.MaxOrderCeilingBase != 100000 ||
		*o.MaxOptionContracts != 3 || !*o.AllowStockShort || *o.AllowOptionSellToOpen || *o.MaxBondMaturityYears != 30 {
		t.Fatalf("explicit source migrated to v%d %+v", c.PolicyVersion, o)
	}
	joined := strings.Join(changes, "\n")
	for _, want := range []string{"max_order_floor_base = 12000.0 (config.toml [trading].max_notional)", "raise policy_version 5 -> 6",
		"allow_option_sell_to_open = false (Canary's compiled default; config.toml [trading] does not set allow_option_sell_to_open)",
		"write [order_limits].max_bond_maturity_years = 30 (Canary's default)"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("changes lack %q:\n%s", want, joined)
		}
	}

	out, changes, _, err = migrateConstitutionPolicyFileFrom(config.Trading{}, true, true)([]byte(orderLimitsMigrationConstitution), "test")
	if err != nil {
		t.Fatal(err)
	}
	o = decodeTestConstitution(t, out).OrderLimits
	if *o.MaxOrderFloorBase != 10000 || *o.MaxOptionContracts != 10 || *o.AllowStockShort || *o.AllowOptionSellToOpen ||
		!strings.Contains(strings.Join(changes, "\n"), "max_order_floor_base = 10000.0 (Canary's compiled default; config.toml [trading] does not set max_notional)") {
		t.Fatalf("compiled-default source migrated to %+v, changes %v", o, changes)
	}

	partial := orderLimitsMigrationConstitution + "\n[order_limits]\nmax_order_floor_base = 20000.0\n"
	out, changes, _, err = migrateConstitutionPolicyFileFrom(explicit, true, true)([]byte(partial), "test")
	if err != nil {
		t.Fatal(err)
	}
	if o := decodeTestConstitution(t, out).OrderLimits; *o.MaxOrderFloorBase != 20000 || len(o.MissingKeys()) != 0 || strings.Contains(strings.Join(changes, "\n"), "max_order_floor_base") {
		t.Fatalf("a written floor changed or a key stayed missing: %+v %v", o, changes)
	}

	complete := orderLimitsMigrationConstitution + testOrderLimitsTOML
	if out, changes, _, err := migrateConstitutionPolicyFileFrom(explicit, true, true)([]byte(complete), "test"); err != nil || len(changes) != 0 || string(out) != complete {
		t.Fatalf("a complete table migrated again: %v %v", changes, err)
	}
}

// A table complete before the reduce allowances existed gains exactly the
// owner's two (1% for stocks and ETFs, 5% for options) and a higher
// policy_version; every key it wrote keeps its value.
func TestConstitutionMigrationAddsOnlyTheReduceAllowances(t *testing.T) {
	without := strings.Replace(testOrderLimitsTOML, "reduce_allowance_pct = 1.0\nreduce_option_allowance_pct = 5.0\n", "", 1)
	if without == testOrderLimitsTOML {
		t.Fatal("the fixture no longer writes the allowances")
	}
	out, changes, _, err := migrateConstitutionPolicyFileFrom(config.Trading{}, true, true)([]byte(orderLimitsMigrationConstitution+without), "test")
	if err != nil {
		t.Fatal(err)
	}
	c := decodeTestConstitution(t, out)
	o := c.OrderLimits
	if c.PolicyVersion != 6 || len(o.MissingKeys()) != 0 || *o.ReduceAllowancePct != 1 || *o.ReduceOptionAllowancePct != 5 || *o.MaxOrderFloorBase != 10000 || !*o.AllowStockShort {
		t.Fatalf("migrated to v%d %+v", c.PolicyVersion, o)
	}
	if len(changes) != 3 || changes[0] != "write [order_limits].reduce_allowance_pct = 1.0 (Canary's default)" ||
		changes[1] != "write [order_limits].reduce_option_allowance_pct = 5.0 (Canary's default)" {
		t.Fatalf("changes = %q, want only the two allowances and the version raise", changes)
	}
}

// A table complete before the bond maturity limit existed gains only that
// key, with the owner's B2 value (30 years), and a higher policy_version;
// every key it wrote keeps its value.
func TestConstitutionMigrationAddsOnlyTheBondMaturityLimit(t *testing.T) {
	sixKeys := orderLimitsMigrationConstitution + strings.Replace(testOrderLimitsTOML, "max_bond_maturity_years = 30\n", "", 1)
	out, changes, _, err := migrateConstitutionPolicyFileFrom(config.Trading{MaxNotional: new(12000.0)}, true, true)([]byte(sixKeys), "test")
	if err != nil {
		t.Fatal(err)
	}
	c := decodeTestConstitution(t, out)
	o := c.OrderLimits
	if c.PolicyVersion != 6 || len(o.MissingKeys()) != 0 || *o.MaxBondMaturityYears != 30 || *o.MaxOrderFloorBase != 10000 || !*o.AllowStockShort {
		t.Fatalf("migrated to v%d %+v", c.PolicyVersion, o)
	}
	if len(changes) != 2 || changes[0] != "write [order_limits].max_bond_maturity_years = 30 (Canary's default)" {
		t.Fatalf("changes = %q, want only the bond maturity key and the version raise", changes)
	}
	if !strings.Contains(string(out), "max_bond_maturity_years = 30  # Canary's default") {
		t.Fatalf("the written key lacks its provenance:\n%s", out)
	}
	if orderLimitsPreserved(&risk.ConstitutionOrderLimits{MaxBondMaturityYears: new(20)}, o) {
		t.Fatal("a changed bond maturity limit counted as preserved")
	}
}

// A missing constitution is written with the order limits filled in from
// config.toml, so a fresh install trades within today's gates.
func TestConstitutionTemplateCarriesOrderLimits(t *testing.T) {
	c := decodeTestConstitution(t, ConstitutionTemplateFrom("test", config.Trading{MaxNotional: new(7000.0)}, true))
	if o := c.OrderLimits; o == nil || len(o.MissingKeys()) != 0 || *o.MaxOrderFloorBase != 7000 || *o.MaxOrderPctNLV != 10 || *o.MaxOrderCeilingBase != 100000 {
		t.Fatalf("template order limits = %+v", c.OrderLimits)
	}
	if len(c.UnapprovedKeys()) == 0 {
		t.Fatal("the template must keep the capital numbers as placeholders")
	}
}
