// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v3/internal/rpc"
)

// The governor carries no default that acts: the embedded default has no
// budget_reduction table, a file that writes the table without enabled is
// disabled, and the mode falls to shadow when left empty.
func TestBudgetReductionAbsentFromDefaultAndDisabledByDefault(t *testing.T) {
	if defaultProtectionPolicy().Buckets.BudgetReduction != nil {
		t.Fatal("embedded default carries a budget_reduction table")
	}
	raw, err := DefaultPolicyTOML("protection")
	if err != nil {
		t.Fatal(err)
	}
	// The template shows the governor only as a commented placeholder: its
	// caps are the owner's numbers, so the file Canary writes leaves it off.
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, "budget_reduction") && !strings.HasPrefix(strings.TrimSpace(line), "#") {
			t.Fatalf("canary policy default protection writes the governor live: %q\n%s", line, raw)
		}
	}
	if !strings.Contains(string(raw), "# [buckets.budget_reduction]") {
		t.Fatalf("the template does not show the governor's placeholder:\n%s", raw)
	}
	parsed, _, err := parseProtectionPolicy(raw)
	if err != nil || parsed.Buckets.BudgetReduction != nil {
		t.Fatalf("template parses to governor %+v, err %v", parsed.Buckets.BudgetReduction, err)
	}
	// Adding a nil pointer field must not move an existing policy fingerprint.
	before := fingerprintProtectionPolicy(defaultProtectionPolicy())
	withNil := defaultProtectionPolicy()
	withNil.Buckets.BudgetReduction = nil
	if fingerprintProtectionPolicy(withNil).Key != before.Key {
		t.Fatal("nil budget_reduction changed the protection policy fingerprint")
	}

	var p protectionPolicy
	md, err := toml.Decode(`
kind = "ibkr.protection_policy"
schema_version = 1
policy_id = "protection-mvp"
policy_version = 7
[authority]
close_reduce_only = true
auto_submit = false
[buckets.budget_reduction]
premium_at_risk_pct_of_risk_capital = 40
per_line_pct_of_risk_capital = 15
max_order_notional = 10000
`, &p)
	if err != nil {
		t.Fatal(err)
	}
	applyProtectionPolicyDefaults(&p, &md)
	if err := validateProtectionPolicy(p); err != nil {
		t.Fatalf("table without enabled must validate: %v", err)
	}
	bucket := p.Buckets.BudgetReduction
	if bucket == nil || bucket.enabled() || bucket.effectiveMode() != rpc.BudgetReductionModeShadow {
		t.Fatalf("written table = %+v; want present, disabled, shadow", bucket)
	}
	if fingerprintProtectionPolicy(p).Key == before.Key {
		t.Fatal("a written budget_reduction table must enter the fingerprint")
	}
}

func TestBudgetReductionValidation(t *testing.T) {
	base := func() protectionPolicy {
		p := defaultProtectionPolicy()
		p.Buckets.BudgetReduction = &protectionBudgetPolicy{Enabled: true, PremiumAtRiskPctOfRiskCapital: 40, PerLinePctOfRiskCapital: 15, MaxOrderNotional: 10000}
		return p
	}
	if err := validateProtectionPolicy(base()); err != nil {
		t.Fatalf("well-formed governor rejected: %v", err)
	}
	for name, tc := range map[string]struct {
		change func(*protectionBudgetPolicy)
		want   string
	}{
		"mode":              {func(b *protectionBudgetPolicy) { b.Mode = "hard" }, "mode"},
		"total above 100":   {func(b *protectionBudgetPolicy) { b.PremiumAtRiskPctOfRiskCapital = 100.5 }, "premium_at_risk_pct_of_risk_capital"},
		"per line negative": {func(b *protectionBudgetPolicy) { b.PerLinePctOfRiskCapital = -1 }, "per_line_pct_of_risk_capital"},
		"per line > total":  {func(b *protectionBudgetPolicy) { b.PerLinePctOfRiskCapital = 41 }, "must not exceed"},
		"notional negative": {func(b *protectionBudgetPolicy) { b.MaxOrderNotional = -1 }, "max_order_notional"},
	} {
		t.Run(name, func(t *testing.T) {
			p := base()
			tc.change(p.Buckets.BudgetReduction)
			err := validateProtectionPolicy(p)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want mention of %q", err, tc.want)
			}
		})
	}
	// Disabled: unset caps are fine, a malformed written cap is not.
	disabled := base()
	disabled.Buckets.BudgetReduction = &protectionBudgetPolicy{}
	if err := validateProtectionPolicy(disabled); err != nil {
		t.Fatalf("disabled empty table rejected: %v", err)
	}
	disabled.Buckets.BudgetReduction.PerLinePctOfRiskCapital = 150
	if err := validateProtectionPolicy(disabled); err == nil {
		t.Fatal("malformed cap accepted while disabled")
	}
	// Mode is case-insensitive on read and resolves to the two constants.
	active := base()
	active.Buckets.BudgetReduction.Mode = "Active"
	if err := validateProtectionPolicy(active); err != nil || active.Buckets.BudgetReduction.effectiveMode() != rpc.BudgetReductionModeActive {
		t.Fatalf("active mode: err=%v mode=%q", err, active.Buckets.BudgetReduction.effectiveMode())
	}
	var nilBucket *protectionBudgetPolicy
	if nilBucket.enabled() || nilBucket.effectiveMode() != rpc.BudgetReductionModeShadow {
		t.Fatal("nil bucket must read disabled and shadow")
	}
}

// The owner's governor fragment, appended verbatim to the protection policy
// Canary writes, loads through the file loader without a validation error and
// resolves to an enabled, active, Rulebook-basis governor sized at 10000 per
// order, with no number still missing.
func TestBudgetReductionOwnerRulebookFragmentLoadsActive(t *testing.T) {
	const fragment = `
[buckets.budget_reduction]
enabled = true
mode = "active"
basis = "rulebook"
max_order_notional = 10000.0
`
	template, err := DefaultPolicyTOML("protection")
	if err != nil {
		t.Fatal(err)
	}
	m := writePreAuthPolicy(t, string(template)+fragment)
	read, err := m.loadPolicy()
	if err != nil {
		t.Fatalf("owner fragment failed to load: %v", err)
	}
	m.reload()
	policy, status := m.Active()
	if status.Status != rpc.ProtectionPolicyStatusActive || read.source != "file" {
		t.Fatalf("policy status %q from %q, want active from file: %+v", status.Status, read.source, status)
	}
	bucket := policy.Buckets.BudgetReduction
	if bucket == nil || !bucket.enabled() || bucket.effectiveMode() != rpc.BudgetReductionModeActive || bucket.basis() != rpc.BudgetBasisRulebook ||
		bucket.MaxOrderNotional != 10000 || len(bucket.missingNumbers()) != 0 {
		t.Fatalf("governor = %+v (mode %q, basis %q, missing %v)", bucket, bucket.effectiveMode(), bucket.basis(), bucket.missingNumbers())
	}
}

// Owner decision 2026-09-26: a number only the owner can choose that is not
// written yet switches the governor off with "needs your number"; it no longer
// fails the whole protection file (which would freeze every other bucket).
func TestBudgetReductionWithoutTheOwnersNumbersSwitchesItselfOff(t *testing.T) {
	p := defaultProtectionPolicy()
	p.Buckets.BudgetReduction = &protectionBudgetPolicy{Enabled: true}
	if err := validateProtectionPolicy(p); err != nil {
		t.Fatalf("an enabled governor without its caps failed the whole file: %v", err)
	}
	plan := budgetReductionPlan(p, budgetLatchedInput(), budgetTestBook(), optionExitTestTime())
	st := plan.status
	if st.State != rpc.BudgetStateNeedsYourNumber || !strings.Contains(st.Reason, "premium_at_risk_pct_of_risk_capital") ||
		!strings.Contains(st.Reason, "per_line_pct_of_risk_capital") || !strings.Contains(st.Reason, "max_order_notional") || len(plan.lines) != 0 {
		t.Fatalf("governor without caps = %+v", st)
	}
	p.Buckets.BudgetReduction = &protectionBudgetPolicy{Enabled: true, Basis: rpc.BudgetBasisRulebook}
	if plan := budgetReductionPlan(p, budgetLatchedInput(), budgetTestBook(), optionExitTestTime()); plan.status.State != rpc.BudgetStateNeedsYourNumber ||
		!strings.Contains(plan.status.Reason, "max_order_notional") || strings.Contains(plan.status.Reason, "premium_at_risk") {
		t.Fatalf("rulebook basis without an order size = %+v", plan.status)
	}
}
