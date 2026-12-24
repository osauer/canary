// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"strings"
	"testing"
)

// The Add bands live in the policy file, the daemon writes today's values
// where the file has none, and Add uses them unless the owner overrides them.
func TestAddBandsAreWrittenToThePolicyFileAndReadBack(t *testing.T) {
	before := string(OpportunityTemplate("v0"))
	cut := strings.Index(before, "\n[add]")
	if cut < 0 {
		t.Fatal("a new opportunity policy file carries no [add] table")
	}
	legacy := []byte(before[:cut+1])
	migrated, changes, _, err := migrateOpportunityPolicyFile(legacy, "v1")
	if err != nil || len(changes) == 0 || !strings.Contains(string(migrated), "\n[add]\n") {
		t.Fatalf("migration without [add]: err=%v changes=%q", err, changes)
	}
	p, err := ParseOpportunity(migrated)
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultAddHorizons()
	if len(p.Add.Calls) != 4 || len(p.Add.Puts) != 4 || p.Add.Calls[2].Delta[1] != want.Calls[2].Delta[1] || p.Add.Puts[0].Target != .35 || len(p.diagnostics) != 0 {
		t.Fatalf("written bands read back as %+v (diagnostics %v)", p.Add, p.diagnostics)
	}
	if again, changes, _, err := migrateOpportunityPolicyFile(migrated, "v2"); err != nil || len(changes) != 0 || string(again) != string(migrated) {
		t.Fatalf("a second start rewrote the file: %q", changes)
	}

	owned := strings.Replace(string(migrated), "{ days = 90, dte = [76, 105], delta = [0.20, 0.30], target = 0.25 }", "{ days = 90, dte = [76, 105], delta = [0.15, 0.25], target = 0.20 }", 1)
	if again, changes, _, _ := migrateOpportunityPolicyFile([]byte(owned), "v2"); len(changes) != 0 || string(again) != owned {
		t.Fatalf("the owner's band was rewritten: %q", changes)
	}
}

// A band the file lists but Add cannot use is reported and does not refuse the
// policy; option exercise is not paused for it.
func TestAnUnusableAddBandIsReportedAndKeepsTheExerciseIdentity(t *testing.T) {
	raw := string(OpportunityTemplate("v0"))
	bad := strings.Replace(raw, "delta = [0.30, 0.40], target = 0.35", "delta = [0.40, 0.30], target = 0.35", 1)
	p, err := ParseOpportunity([]byte(bad))
	if err != nil {
		t.Fatalf("an unusable band refused the whole policy: %v", err)
	}
	if len(p.diagnostics) != 1 || p.diagnostics[0].Key != "add" {
		t.Fatalf("diagnostics = %+v, want one for add", p.diagnostics)
	}
	if EffectiveOpportunityFingerprint(p) != EffectiveOpportunityFingerprint(defaultOpportunityPolicyFromTemplate(t)) {
		t.Fatal("the Add bands changed the exercise policy's identity")
	}
}

func defaultOpportunityPolicyFromTemplate(t *testing.T) Opportunity {
	t.Helper()
	p, err := ParseOpportunity(OpportunityTemplate("v0"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOpportunitySchemaPresenceAndLegacyConversion(t *testing.T) {
	legacy := `kind = "ibkr.opportunity_policy"
schema_version = 1
policy_id = "synthetic-opportunity"
policy_version = 7
profile = "legacy-label"
[authority]
exercise_reduce_only = false
auto_submit = false
[buckets.option_exercise]
enabled = true
allow_no_option_bid = true
`
	p, err := ParseOpportunity([]byte(legacy))
	if err != nil {
		t.Fatal(err)
	}
	if p.Buckets.OptionExercise.RequireRTH || p.Buckets.OptionExercise.RequireAmericanStyle || p.Buckets.OptionExercise.MinTotalGain != 0 || p.Buckets.OptionExercise.MaxQuoteAge != "30s" || len(p.diagnostics) == 0 {
		t.Fatal("legacy omissions changed")
	}
	k := policyFileKind{name: FileOpportunity, migrate: migrateOpportunityPolicyFile}
	converted, _, _, err := previewPolicyFileMigration(k, []byte(legacy), "test")
	if err != nil {
		t.Fatal(err)
	}
	after, err := ParseOpportunity(converted)
	if err != nil {
		t.Fatal(err)
	}
	if after.SchemaVersion != 2 || !SameEffective(EffectiveOpportunityFingerprint(p), EffectiveOpportunityFingerprint(after)) {
		t.Fatal("conversion changed effective legacy choices")
	}
	template := string(OpportunityTemplate("test"))
	for _, key := range []string{"min_total_gain", "min_gain_pct_intrinsic", "require_rth", "max_quote_age", "require_american_style"} {
		t.Run(key, func(t *testing.T) {
			lines := strings.Split(template, "\n")
			var kept []string
			for _, line := range lines {
				if !strings.HasPrefix(line, key+" =") {
					kept = append(kept, line)
				}
			}
			if _, err := ParseOpportunity([]byte(strings.Join(kept, "\n"))); err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("missing enabled field %s accepted: %v", key, err)
			}
		})
	}
	for _, bad := range []string{
		strings.Replace(template, "schema_version = 2", "schema_version = 99", 1),
		strings.Replace(template, "canary.opportunity_policy", "canary.risk_policy", 1),
		strings.Replace(template, "min_total_gain = 25", "min_total_gain = nan", 1),
		strings.Replace(template, `max_quote_age = "30s"`, `max_quote_age = "nonsense"`, 1),
		strings.Replace(legacy, "auto_submit = false", "auto_submit = true", 1),
		strings.Replace(template, "require_rth = true", "require_rthh = true", 1),
	} {
		if _, err := ParseOpportunity([]byte(bad)); err == nil {
			t.Fatalf("invalid policy accepted:\n%s", bad)
		}
	}
	if _, err := ParseOpportunity([]byte("schema_version = 2\npolicy_id = \"disabled-detector\"\npolicy_version = 1\n[buckets.option_exercise]\nenabled = false\n")); err != nil {
		t.Fatalf("explicitly disabled detector: %v", err)
	}
}
