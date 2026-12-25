// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/risk"
)

// The rulebook migration writes option_name_act_pct into an older file at
// the owner's 15% with its provenance, leaving the policy in force unchanged.
func TestRulebookMigrationWritesTheOptionNameCap(t *testing.T) {
	template := string(RulebookTemplate("v9.9.8"))
	var lines []string
	for line := range strings.SplitSeq(template, "\n") {
		if strings.Contains(line, "option_name_act_pct") || strings.HasPrefix(line, "# Canary defaults, not yet reviewed.") {
			continue
		}
		lines = append(lines, line)
	}
	old := []byte(strings.Join(lines, "\n"))
	before, err := ParseRulebook(old)
	if err != nil || !slices.Equal(before.Missing, []string{"option_name_act_pct"}) || before.Policy.OptionNameActPct != 15 {
		t.Fatalf("older file: err %v missing %v cap %v", err, before.Missing, before.Policy.OptionNameActPct)
	}
	out, changes, _, err := migrateRulebookPolicyFile(old, "v9.9.9")
	if err != nil || !slices.Equal(changes, []string{"added option_name_act_pct at Canary's default"}) {
		t.Fatalf("migrate: %v %v", err, changes)
	}
	after, err := ParseRulebook(out)
	if err != nil || len(after.Missing) != 0 || after.Policy.OptionNameActPct != 15 || after.Policy.EffectiveFingerprintKey() != before.Policy.EffectiveFingerprintKey() {
		t.Fatalf("migrated: err %v missing %v", err, after.Missing)
	}
	if !strings.Contains(string(out), "option_name_act_pct = 15") || !strings.Contains(string(out), "Option additions — premium at risk per name") {
		t.Fatalf("the key and its heading are not written:\n%s", out)
	}
	for _, bad := range []string{"option_name_act_pct = -1", "option_name_act_pct = 1001"} {
		if _, err := ParseRulebook([]byte(strings.Replace(string(out), "option_name_act_pct = 15", bad, 1))); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

// Rule 19 (amendment 18): the template writes its two levels and its mode,
// and the upgrade migration materialises them in an owner file written
// before the rule existed, at Canary's defaults, without moving the policy
// in force or the owner's values.
func TestRulebookMarginHeadroomTemplateAndMigration(t *testing.T) {
	template := string(RulebookTemplate("v9.9.9"))
	for _, want := range []string{"# Rule 19 — margin headroom (broker excess liquidity)", "\nmargin_headroom_watch_pct = 30.0\n", "\nmargin_headroom_act_pct = 15.0\n",
		"\nmargin_headroom = \"alert\"\n", "Rule 19 reads downward"} {
		if !strings.Contains(template, want) {
			t.Fatalf("template lacks %q", want)
		}
	}
	// The owner's reviewed file as the previous release wrote it: no rule 19
	// key, no rule 19 mode, one limit of the owner's own.
	var lines []string
	for line := range strings.SplitSeq(template, "\n") {
		if strings.Contains(line, "margin_headroom") || strings.HasPrefix(line, "# Canary defaults, not yet reviewed.") {
			continue
		}
		if strings.HasPrefix(line, "fx_exposure_watch_pct = ") {
			line = "fx_exposure_watch_pct = 70.0  # mine"
		}
		lines = append(lines, line)
	}
	old := []byte(strings.Join(lines, "\n"))
	before, err := ParseRulebook(old)
	if err != nil || !slices.Equal(slices.Sorted(slices.Values(before.Missing)), []string{"margin_headroom_act_pct", "margin_headroom_watch_pct", "modes.margin_headroom"}) {
		t.Fatalf("older file: err %v missing %v", err, before.Missing)
	}
	out, changes, _, err := migrateRulebookPolicyFile(old, "v9.9.9")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changes, []string{"added margin_headroom_act_pct at Canary's default", "added margin_headroom_watch_pct at Canary's default", "added modes.margin_headroom at Canary's default"}) {
		t.Fatalf("changes = %v", changes)
	}
	after, err := ParseRulebook(out)
	if err != nil || len(after.Missing) != 0 || after.Policy.EffectiveFingerprintKey() != before.Policy.EffectiveFingerprintKey() ||
		after.Policy.MarginHeadroomWatchPct != 30 || after.Policy.MarginHeadroomActPct != 15 || after.Policy.ModeFor(risk.RuleMarginHeadroom) != risk.RuleModeAlert ||
		after.Policy.FXExposureWatchPct != 70 || after.Policy.Version != before.Policy.Version || FileReview(out) != "" {
		t.Fatalf("migrated: err %v missing %v policy %+v", err, after.Missing, after.Policy)
	}
	if !strings.Contains(string(out), "fx_exposure_watch_pct = 70.0  # mine") {
		t.Fatalf("the owner's line was lost:\n%s", out)
	}
}

// canary rules policy set validates rule 19's levels as the daemon will:
// 0 ≤ act ≤ watch ≤ 100.
func TestEditRulebookPolicyValidatesMarginHeadroom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policies", "rulebook-policy.toml")
	for _, bad := range [][]string{{"margin_headroom_act_pct=35"}, {"margin_headroom_watch_pct=101"}, {"margin_headroom_act_pct=-1"}, {"margin_headroom_watch_pct=10"}} {
		if _, err := EditRulebook(path, "", bad, nil, false); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
	edit, err := EditRulebook(path, "", []string{"margin_headroom_watch_pct=40", "margin_headroom_act_pct=20"}, nil, false)
	if err != nil || !slices.Equal(edit.Differs, []string{"margin_headroom_act_pct", "margin_headroom_watch_pct"}) {
		t.Fatalf("edit = %+v err %v", edit, err)
	}
}

// An edit changes only the lines it names: every comment, every other value
// and a trailing note on the edited line stay byte for byte (Canary edits
// the file the owner reads and annotates in place).
func TestEditRulebookPolicyEditsInPlaceKeepingComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rulebook-policy.toml")
	original := `# My limits, reviewed with my adviser.
kind = "ibkr.rulebook_policy"
schema_version = 1
policy_id = "rulebook-owner"
policy_version = 7

# Concentration: I keep it tight.
single_name_watch_pct = 25.0  # tighter than Canary's
single_name_act_pct = 35.0
fx_exposure_watch_pct = 50.0

[modes]
winner_trim = "track"  # I like the reminder

[issuer_groups]
GroupA = ["AAA", "AAB"]
`
	writeRulebookTestFile(t, path, original)
	edit, err := EditRulebook(path, "", []string{"single_name_watch_pct=28", "issuer_groups.GroupB=BBB,BBC"}, []string{"fx_exposure_watch_pct"}, false)
	if err != nil {
		t.Fatal(err)
	}
	written, _ := os.ReadFile(path)
	want := strings.NewReplacer(
		"policy_version = 7", "policy_version = 8",
		"single_name_watch_pct = 25.0  # tighter than Canary's", "single_name_watch_pct = 28.0  # tighter than Canary's",
		"fx_exposure_watch_pct = 50.0", "fx_exposure_watch_pct = "+TOMLFloat(risk.DefaultRulebookPolicy().FXExposureWatchPct),
		`GroupA = ["AAA", "AAB"]`, `GroupA = ["AAA", "AAB"]`+"\n"+`GroupB = ["BBB", "BBC"]`,
	).Replace(original)
	if string(written) != want {
		t.Fatalf("edit touched more than its lines:\n--- got\n%s\n--- want\n%s", written, want)
	}
	if edit.Version != 8 || len(edit.Changes) != 3 {
		t.Fatalf("edit = %+v", edit)
	}
	read, err := ParseRulebook(written)
	if err != nil || read.Policy.SingleNameWatchPct != 28 || read.Policy.IssuerOf("BBC") != "GroupB" || read.Policy.IssuerOf("AAB") != "GroupA" {
		t.Fatalf("the daemon reads the edit differently: %+v %v", read.Policy, err)
	}
	if _, err := EditRulebook(path, "", nil, []string{"issuer_groups.GroupB"}, false); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); strings.Contains(string(again), "GroupB") || !strings.Contains(string(again), "# I like the reminder") {
		t.Fatalf("reset of an issuer group:\n%s", again)
	}
}

// The complete file canary policy default rulebook prints no longer carries
// the retired key, and it loads as the baseline.
func TestDefaultRulebookPolicyTOMLCarriesNoRetiredKey(t *testing.T) {
	data, err := DefaultRulebookPolicyTOML()
	if err != nil {
		t.Fatal(err)
	}
	read, err := ParseRulebook(data)
	if err != nil || strings.Contains(string(data), "cash_sell_only_pct") || strings.Contains(string(data), "cash_reserve_min_pct") || len(read.Retired) != 0 ||
		read.Policy.FingerprintKey() != risk.DefaultRulebookPolicy().FingerprintKey() || !strings.Contains(string(data), "overhedge_multiple = 2.0") {
		t.Fatalf("default file: err %v retired %v\n%s", err, read.Retired, data)
	}
	// The premium budget sits beside rule 4's time value budget in every
	// regime table, and rule 15's bands follow the protection band.
	for _, want := range []string{
		"[regime_calm]\n", "premium_budget_watch_pct = 25.0\n", "premium_budget_act_pct = 35.0\n", "net_exposure_watch_pct = 100.0\n", "net_exposure_act_pct = 150.0\n",
		"premium_budget_watch_pct = 20.0\n", "net_exposure_act_pct = 130.0\n",
		"premium_budget_watch_pct = 15.0\n", "net_exposure_watch_pct = 75.0\n", "net_exposure_act_pct = 100.0\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("default file lacks %q:\n%s", want, data)
		}
	}
	// The cap is the same in every set by default; only the budget for new
	// buying tightens.
	if n := strings.Count(string(data), "premium_budget_act_pct = 35.0\n"); n != 3 {
		t.Fatalf("premium_budget_act_pct = 35.0 appears %d times, want once per regime set:\n%s", n, data)
	}
	calm := string(data)[strings.Index(string(data), "[regime_calm]"):]
	if i, j := strings.Index(calm, "premium_budget_act_pct"), strings.Index(calm, "extrinsic_watch_pct"); i < 0 || j < 0 || i > j {
		t.Fatalf("the premium budget is not written beside extrinsic_*:\n%s", calm)
	}
}

// DefaultRulebookPolicyTOML renders Canary's Rulebook defaults as the
// complete, commented file Canary materializes.
func DefaultRulebookPolicyTOML() ([]byte, error) {
	return RulebookTemplate(""), nil
}
