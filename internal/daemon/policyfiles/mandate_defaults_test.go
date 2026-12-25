// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/config"
)

// mandateDefaultsBase is a complete current constitution with an active
// [mandate] and neither hedge nor fallback table.
func mandateDefaultsBase() string {
	return strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + testOrderLimitsTOML + mandateTableTOML
}

func migrateMandateDefaultsForTest(t *testing.T, in string) (string, []string) {
	t.Helper()
	k := policyFileKind{name: FileConstitution, migrate: migrateConstitutionPolicyFileFrom(config.Trading{}, true, true)}
	out, changes, _, err := previewPolicyFileMigration(k, []byte(in), "test")
	if err != nil {
		t.Fatalf("migration refused: %v", err)
	}
	return string(out), changes
}

// An install with an active mandate gains [mandate.iv_fallback] (65, 15, 8;
// 5, 20) and [mandate.index_hedge] max_contracts 25 at daemon start, once,
// with a higher policy_version, so an option without its own volatility no
// longer blinds the verdict and the Reduce hedge can be placed on the
// trader's request.
func TestMigrationWritesTheMandateDefaultsOnce(t *testing.T) {
	in := mandateDefaultsBase()
	out, changes := migrateMandateDefaultsForTest(t, in)
	c := decodeTestConstitution(t, []byte(out))
	if c.PolicyVersion != 7 {
		t.Fatalf("policy_version = %d, want 7; changes %q", c.PolicyVersion, changes)
	}
	f := c.Mandate.IVFallback
	if f == nil || f.ShortBandPct == nil || *f.ShortBandPct != 65 || *f.MonthBandPct != 15 || *f.LongBandPct != 8 || *f.MeasuredPct != 5 || *f.RangePct != 20 {
		t.Fatalf("iv_fallback = %+v", f)
	}
	if n, why := c.Mandate.IndexHedgeMaxContracts(); n != 25 || why != "" {
		t.Fatalf("index hedge max = %d %q", n, why)
	}
	before := decodeTestConstitution(t, []byte(in))
	if *before.Mandate.MaxLossPct != *c.Mandate.MaxLossPct || *before.Mandate.VolTargetPct != *c.Mandate.VolTargetPct || before.Mandate.StartedAt != c.Mandate.StartedAt {
		t.Fatalf("mandate numbers changed: %+v -> %+v", before.Mandate, c.Mandate)
	}
	if !strings.Contains(out, "max_contracts = 25  # Canary's mandate default") {
		t.Fatalf("the written key lacks its provenance:\n%s", out)
	}
	if again, changes := migrateMandateDefaultsForTest(t, out); again != out || len(changes) != 0 {
		t.Fatalf("a second start migrated again: %q", changes)
	}

	// A table the owner deletes after the write stays deleted.
	deleted := strings.Replace(out, "[mandate.index_hedge]\nmax_contracts = 25  # Canary's mandate default\n", "", 1)
	if deleted == out {
		t.Fatalf("fixture: the hedge table is not where expected:\n%s", out)
	}
	if again, changes := migrateMandateDefaultsForTest(t, deleted); again != deleted || len(changes) != 0 {
		t.Fatalf("a deleted table was written again: %q", changes)
	}
}

// A table the owner wrote is kept as written; only the missing one is added.
func TestMigrationKeepsAWrittenMandateTable(t *testing.T) {
	in := mandateDefaultsBase() + "\n[mandate.index_hedge]\nmax_contracts = 4\n"
	out, _ := migrateMandateDefaultsForTest(t, in)
	c := decodeTestConstitution(t, []byte(out))
	if n, _ := c.Mandate.IndexHedgeMaxContracts(); n != 4 || c.Mandate.IVFallback == nil || strings.Count(out, "[mandate.index_hedge]") != 1 {
		t.Fatalf("hedge max %d, fallback %+v:\n%s", n, c.Mandate.IVFallback, out)
	}
}

// Without an active [mandate] neither table means anything; nothing is
// written.
func TestMigrationWritesNoMandateDefaultsWithoutAMandate(t *testing.T) {
	in := strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + testOrderLimitsTOML
	if out, changes := migrateMandateDefaultsForTest(t, in); out != in || len(changes) != 0 {
		t.Fatalf("a file without a mandate migrated: %q", changes)
	}
}

// A file that carries the tables commented out, as the template and earlier
// proposals wrote them, has them uncommented in place: one header each, the
// explanation above it kept.
func TestMigrationUncommentsTheProposedMandateTables(t *testing.T) {
	in := mandateDefaultsBase() + `
# What an option without its own implied volatility may do to the verdict.
# [mandate.iv_fallback]
# short_band_pct = 65.0
# month_band_pct = 15.0
# long_band_pct = 8.0
# measured_pct = 5.0
# range_pct = 20.0

# The Reduce index hedge.
# [mandate.index_hedge]
# max_contracts = 25
`
	out, _ := migrateMandateDefaultsForTest(t, in)
	c := decodeTestConstitution(t, []byte(out))
	if n, _ := c.Mandate.IndexHedgeMaxContracts(); n != 25 || c.Mandate.IVFallback == nil || c.Mandate.IVFallback.RangePct == nil {
		t.Fatalf("tables not active:\n%s", out)
	}
	for _, s := range []string{"[mandate.iv_fallback]", "[mandate.index_hedge]", "short_band_pct", "max_contracts"} {
		if n := strings.Count(out, s); n != 1 {
			t.Fatalf("%q appears %d times:\n%s", s, n, out)
		}
	}
	if !strings.Contains(out, "# The Reduce index hedge.\n[mandate.index_hedge]\n") {
		t.Fatalf("the hedge table left its explanation:\n%s", out)
	}
}

// A file that lacks [order_limits] keys too gains everything with one
// policy_version raise.
func TestMigrationRaisesPolicyVersionOnceForBoth(t *testing.T) {
	in := strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + mandateTableTOML
	out, _ := migrateMandateDefaultsForTest(t, in)
	if c := decodeTestConstitution(t, []byte(out)); c.PolicyVersion != 7 || len(c.OrderLimits.MissingKeys()) != 0 || c.Mandate.IndexHedge == nil {
		t.Fatalf("version %d:\n%s", c.PolicyVersion, out)
	}
}

// A hedge table the owner switched off by commenting it out, with a number
// of their own, is the owner's: a start neither activates it nor puts the
// proposal's 25 in its place. The template's proposal, commented with the
// proposal's values, is still activated in place.
func TestMigrationLeavesAnOwnerCommentedTable(t *testing.T) {
	in := mandateDefaultsBase() + "\n# off for now\n# [mandate.index_hedge]\n# max_contracts = 4\n"
	out, _ := migrateMandateDefaultsForTest(t, in)
	c := decodeTestConstitution(t, []byte(out))
	if c.Mandate.IndexHedge != nil || !strings.Contains(out, "# [mandate.index_hedge]\n# max_contracts = 4\n") {
		t.Fatalf("the owner's commented table was activated or rewritten:\n%s", out)
	}
	if c.Mandate.IVFallback == nil {
		t.Fatalf("the missing fallback table was not written:\n%s", out)
	}
}

// Where the file writes [mandate.reduction], daemon start adds the two
// stepping numbers once, with their provenance and a higher policy_version,
// and changes nothing else. A number the owner commented out stays out, and
// a deleted table stays deleted.
func TestMigrationAddsTheStepNumbersToAWrittenReductionTable(t *testing.T) {
	written, _ := migrateMandateDefaultsForTest(t, mandateDefaultsBase())
	c := decodeTestConstitution(t, []byte(written))
	if wait, steps, ok := c.Mandate.UnfilledCutSteps(); !ok || wait.Minutes() != 10 || steps != 2 {
		t.Fatalf("a fresh file reads %v, %d, %v:\n%s", wait, steps, ok, written)
	}
	if v, ok := c.Mandate.CheapLegGivePct(); !ok || v != 2 {
		t.Fatalf("cheap leg give = %g %v", v, ok)
	}

	// The file as the 3 November start left it: the table, one key.
	const stepLines = "unfilled_step_after_minutes = 10  # Canary's mandate default, unfilled cut steps\nunfilled_steps = 2  # Canary's mandate default, unfilled cut steps\n"
	if !strings.Contains(written, stepLines) {
		t.Fatalf("the written keys lack their provenance:\n%s", written)
	}
	earlier := strings.Replace(written, stepLines, "", 1)
	earlier = strings.Replace(earlier, "; mandate defaults of 2026-11-17 written once (Canary's mandate default, unfilled cut steps; a table you delete stays deleted)", "", 1)
	before := decodeTestConstitution(t, []byte(earlier))
	if _, _, ok := before.Mandate.UnfilledCutSteps(); ok || strings.Contains(earlier, "2026-11-17") {
		t.Fatalf("fixture: the earlier file still carries the step numbers:\n%s", earlier)
	}
	out, changes := migrateMandateDefaultsForTest(t, earlier)
	after := decodeTestConstitution(t, []byte(out))
	if wait, steps, ok := after.Mandate.UnfilledCutSteps(); !ok || wait.Minutes() != 10 || steps != 2 {
		t.Fatalf("an existing table gained %v, %d, %v; changes %q", wait, steps, ok, changes)
	}
	if after.PolicyVersion != before.PolicyVersion+1 {
		t.Fatalf("policy_version %d -> %d, want one higher", before.PolicyVersion, after.PolicyVersion)
	}
	if v, ok := after.Mandate.CheapLegGivePct(); !ok || v != 2 {
		t.Fatalf("the written give bound changed: %g %v", v, ok)
	}
	if again, changes := migrateMandateDefaultsForTest(t, out); again != out || len(changes) != 0 {
		t.Fatalf("a second start migrated again: %q", changes)
	}

	off := strings.Replace(earlier, "cheap_leg_give_pct_of_loss = 2.0", "cheap_leg_give_pct_of_loss = 2.0\n# unfilled_steps = 2", 1)
	out, _ = migrateMandateDefaultsForTest(t, off)
	if c := decodeTestConstitution(t, []byte(out)); c.Mandate.Reduction.UnfilledSteps != nil || c.Mandate.Reduction.UnfilledStepAfterMinutes == nil {
		t.Fatalf("a number the owner commented out was written, or the other was not:\n%s", out)
	}

	deleted := strings.Replace(earlier, "[mandate.reduction]\ncheap_leg_give_pct_of_loss = 2.0  # Canary's mandate default, regime gate and reduction\n", "", 1)
	if deleted == earlier {
		t.Fatalf("fixture: the reduction table is not where expected:\n%s", earlier)
	}
	if out, changes := migrateMandateDefaultsForTest(t, deleted); strings.Contains(out, "unfilled_step") {
		t.Fatalf("the step numbers were written without their table: %q", changes)
	}
}

// The ensure migration never writes the [mandate] table and leaves a
// written one byte for byte; the only mandate conversions are the default
// table batches (mandate_defaults_policy_file_test.go).
func TestMandateTableSurvivesMigrationUnchanged(t *testing.T) {
	k := policyFileKind{name: FileConstitution, migrate: migrateConstitutionPolicyFileFrom(config.Trading{}, true, true)}
	complete := strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + testOrderLimitsTOML + mandateTableTOML
	out, changes, _, err := previewPolicyFileMigration(k, []byte(complete), "test")
	if err != nil || !strings.Contains(string(out), mandateTableTOML) {
		t.Fatalf("a complete constitution with the table migrated: %v %v\n%s", changes, err, out)
	}
	for _, c := range changes {
		if !slices.ContainsFunc([]string{"write [mandate.iv_fallback].", "write [mandate.index_hedge].", "write [mandate.regime_gate].", "write [mandate.reduction].", "raise policy_version"}, func(p string) bool { return strings.HasPrefix(c, p) }) {
			t.Fatalf("a complete constitution changed beyond the mandate defaults: %q", c)
		}
	}
	// A file that still lacks [order_limits] gains them and nothing else:
	// the mandate table is byte for byte what the owner wrote.
	lacking := strings.Replace(schema2ConstitutionTOML(), "policy_version = 5", "policy_version = 6", 1) + mandateTableTOML
	out, changes, _, err = previewPolicyFileMigration(k, []byte(lacking), "test")
	if err != nil || len(changes) == 0 || !strings.Contains(string(out), mandateTableTOML) {
		t.Fatalf("migration touched the mandate table: %v %v\n%s", changes, err, out)
	}
	before, after := decodeTestConstitution(t, []byte(lacking)), decodeTestConstitution(t, out)
	if *before.Mandate.MaxLossPct != *after.Mandate.MaxLossPct || *before.Mandate.GapRoomPct != *after.Mandate.GapRoomPct || before.Mandate.StartedAt != after.Mandate.StartedAt {
		t.Fatalf("mandate numbers changed: %+v → %+v", before.Mandate, after.Mandate)
	}
	// The template shows every mandate key, commented out, and parses.
	template := string(ConstitutionTemplate("test"))
	for _, key := range []string{"# [mandate]", "# max_loss_pct = 0.0", "# gap_shock_pct = 25.0", "# gap_room_pct = 33.3", "# [mandate.sleeves]", "# overlay_vol_pct = 0.0"} {
		if !strings.Contains(template, key) {
			t.Fatalf("template lacks %q", key)
		}
	}
}
