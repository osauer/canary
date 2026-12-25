// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Every template Canary writes is its own code defaults, byte for byte in
// effect, and opens with the review marker.
func TestPolicyTemplatesAreCanaryDefaults(t *testing.T) {
	rb := RulebookTemplate("v9.9.9")
	read, err := ParseRulebook(rb)
	if err != nil || read.Policy.FingerprintKey() != risk.DefaultRulebookPolicy().FingerprintKey() || len(read.Missing) != 0 || len(read.Retired) != 0 {
		t.Fatalf("rulebook template: err %v missing %v retired %v", err, read.Missing, read.Retired)
	}
	pp := ProtectionTemplate("v9.9.9")
	prot, _, err := ParseProtection(pp)
	if err != nil || ProtectionFingerprint(prot).Key != ProtectionFingerprint(DefaultProtection()).Key {
		t.Fatalf("protection template parses to a different policy: %v\n%s", err, pp)
	}
	if len(prot.Authority.PreAuthorised) != 0 || prot.Buckets.BudgetReduction != nil || prot.Buckets.TrailingStop.Options.limitOffsetExplicit {
		t.Fatalf("protection template switches on an owner decision: %+v", prot.Authority)
	}
	op := OpportunityTemplate("v9.9.9")
	opp, err := ParseOpportunity(op)
	if err != nil || !SameEffective(EffectiveOpportunityFingerprint(opp), EffectiveOpportunityFingerprint(DefaultOpportunity())) {
		t.Fatalf("opportunity template: %v\n%+v\n%+v", err, opp, DefaultOpportunity())
	}
	cp := ConstitutionTemplate("v9.9.9")
	if err := parseConstitutionPolicy(cp); err != nil {
		t.Fatalf("constitution template does not load: %v", err)
	}
	var c risk.Constitution
	if _, err := toml.Decode(string(cp), &c); err != nil {
		t.Fatal(err)
	}
	empty := risk.Constitution{Kind: risk.ConstitutionKind, SchemaVersion: 2, PolicyVersion: constitutionTemplateVersion}
	if !slices.Equal(c.UnapprovedKeys(), empty.UnapprovedKeys()) || c.Drawdown.Release != "" || c.Inventory.RequireSignoff != nil {
		t.Fatalf("constitution template carries a number or decision: unapproved %v", c.UnapprovedKeys())
	}
	for name, data := range map[string][]byte{"rulebook": rb, "protection": pp, "opportunity": op, "constitution": cp} {
		if FileReview(data) != rpc.PolicyReviewUnreviewed || !strings.Contains(string(data), "Canary v9.9.9 wrote this") {
			t.Fatalf("%s template lacks the review header:\n%s", name, data)
		}
		printed, err := DefaultTOML(name, "v9.9.9")
		if err != nil || !bytes.Equal(printed, templateFor(name, "v9.9.9")) {
			t.Fatalf("canary policy default %s is not the template it writes: %v", name, err)
		}
	}
}

func templateFor(name, release string) []byte {
	switch name {
	case "rulebook":
		return RulebookTemplate(release)
	case "protection":
		return ProtectionTemplate(release)
	case "opportunity":
		return OpportunityTemplate(release)
	default:
		return ConstitutionTemplate(release)
	}
}

// Every Rulebook limit is written into the file, so no limit is left to a
// compiled value the owner cannot see; a new policy field without a template
// entry fails here.
func TestRulebookTemplateCoversEveryPolicyKey(t *testing.T) {
	listed := map[string]bool{}
	for _, k := range rulebookTemplateKeys {
		if listed[k.key] {
			t.Fatalf("%s is listed twice", k.key)
		}
		listed[k.key] = true
	}
	tables := map[string]bool{"modes": true, "regime_calm": true, "regime_early_warning": true, "regime_confirmed": true, "issuer_groups": true, "clusters": true}
	typ := reflect.TypeFor[risk.RulebookPolicy]()
	for field := range typ.Fields() {
		tag, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
		switch {
		case tag == "" || tag == "-" || tag == "kind" || tag == "schema_version" || tag == "policy_id" || tag == "policy_version":
		case retiredRulebookKey(tag):
		case tables[tag]:
			delete(tables, tag)
		case !listed[tag]:
			t.Fatalf("policy key %s is not in the template", tag)
		default:
			delete(listed, tag)
		}
	}
	if len(listed) != 0 || len(tables) != 0 {
		t.Fatalf("template lists keys the policy does not have: %v %v", listed, tables)
	}
	var raw map[string]any
	md, err := toml.Decode(string(RulebookTemplate("v9.9.9")), &raw)
	if err != nil {
		t.Fatal(err)
	}
	defined := map[string]bool{}
	for _, k := range md.Keys() {
		defined[k.String()] = true
	}
	for _, key := range rulebookTemplateKeySet() {
		if !defined[key] {
			t.Fatalf("template does not write %s", key)
		}
	}
}

// Rule 18 (loss budget) alerts by default and rules 16 and 17 track; all
// three stay watch-only.
func TestRulebookTemplateModesFollowTheOwnersDecision(t *testing.T) {
	read, err := ParseRulebook(RulebookTemplate("v9.9.9"))
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{risk.RuleLossBudget: risk.RuleModeAlert, risk.RuleDeltaSwing: risk.RuleModeTrack, risk.RuleClusterStress: risk.RuleModeTrack} {
		if got := read.Policy.ModeFor(id); got != want {
			t.Fatalf("%s mode in the template = %s, want %s", id, got, want)
		}
		if !risk.WatchOnlyRule(id) {
			t.Fatalf("%s is not watch-only", id)
		}
	}
	if !strings.Contains(string(RulebookTemplate("v9.9.9")), `loss_budget = "alert"`) {
		t.Fatal("the template does not write rule 18's mode")
	}
}

// The protection and constitution templates show every key the owner can
// set, live or as a commented placeholder, so nothing is discoverable only in
// code.
func TestProtectionAndConstitutionTemplatesShowEveryKey(t *testing.T) {
	for name, tc := range map[string]struct {
		typ  reflect.Type
		data []byte
		skip map[string]bool
	}{
		// min_tranche is retired in favour of min_order_notional, and
		// cash_interest_rate_upper with cash_interest_valid_through in favour
		// of the broker's own rate from the Flex statement: readable in an old
		// file, never shown or written.
		"protection":   {reflect.TypeFor[Protection](), ProtectionTemplate("v9.9.9"), map[string]bool{"min_tranche": true, "cash_interest_rate_upper": true, "cash_interest_valid_through": true}},
		"constitution": {reflect.TypeFor[risk.Constitution](), ConstitutionTemplate("v9.9.9"), map[string]bool{"cadence": true}},
	} {
		text := string(tc.data)
		for _, leaf := range tomlLeafKeys(tc.typ, tc.skip) {
			if !strings.Contains(text, leaf+" = ") {
				t.Fatalf("%s template never shows %s", name, leaf)
			}
		}
	}
}

// tomlLeafKeys lists the leaf toml keys of a struct type, descending into
// nested structs, pointers, and slices and maps of structs.
func tomlLeafKeys(typ reflect.Type, skip map[string]bool) []string {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	var out []string
	for f := range typ.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if tag == "" || tag == "-" || skip[tag] {
			continue
		}
		inner := f.Type
		for inner.Kind() == reflect.Pointer || inner.Kind() == reflect.Slice || inner.Kind() == reflect.Map {
			inner = inner.Elem()
		}
		if inner.Kind() == reflect.Struct && inner != reflect.TypeFor[time.Time]() {
			if f.Type.Kind() == reflect.Slice {
				out = append(out, tag)
			}
			out = append(out, tomlLeafKeys(inner, skip)...)
			continue
		}
		out = append(out, tag)
	}
	return out
}

func TestPolicyFileReviewMarkerOnlyCountsInTheHeader(t *testing.T) {
	for _, tc := range []struct {
		data string
		want string
	}{
		{UnreviewedMarker + "\nkind = \"x\"\n", rpc.PolicyReviewUnreviewed},
		{"\n# My notes\n" + UnreviewedMarker + "\nkind = \"x\"\n", rpc.PolicyReviewUnreviewed},
		{"# My notes\nkind = \"x\"\n" + UnreviewedMarker + "\n", ""},
		{"# Canary defaults, reviewed on a Sunday.\nkind = \"x\"\n", ""},
		{"kind = \"x\"\n", ""},
	} {
		if got := FileReview([]byte(tc.data)); got != tc.want {
			t.Fatalf("review(%q) = %q, want %q", tc.data, got, tc.want)
		}
	}
}

// policyTestSet places every policy file under one temporary directory.
func policyTestSet(t *testing.T) FileSet {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "policies")
	return FileSet{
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

func ensureActions(actions []FileAction) map[string]FileAction {
	out := map[string]FileAction{}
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

// ownerLikeProtection is a synthetic file shaped like a long-lived owner
// file: annotated, versioned past the default, GTC stops, a multi-line
// directional_intents array, and the key this release retires.
const ownerLikeProtection = `# Protection policy: my changes from the default.
#  - trailing stops are GTC.
kind = "ibkr.protection_policy"
schema_version = 1
policy_id = "protection-mvp"
policy_version = 6
profile = "theta-priority-mvp"

[authority]
close_reduce_only = true
auto_submit = false

[buckets.theta_hygiene]
enabled = true
max_dte = 21
# Dust floor only.
min_abs_theta_per_day = 3.0
min_extrinsic_pct_of_mark = 40.0
max_spread_pct_of_mid = 12.0

[buckets.risk_reduction]
enabled = true
single_name_target_pct_nlv = 22.0
max_order_notional = 12000.0

[buckets.trailing_stop]
enabled = true
tif = "GTC"

[buckets.trailing_stop.stock_etf]
enabled = true
order_type = "TRAIL"
default_pct = 9.0
min_pct = 4.0
max_pct = 16.0
max_spread_pct_of_mid = 3.0

[buckets.trailing_stop.options]
default_long_calls_directional = true
default_index_puts_protection = true
enabled = true
directional_intents = [
  { independent_exit = true, con_id = 101, reason = "Synthetic approval one", approved_at = 2026-09-01T10:00:00Z, expires_at = 2026-10-16T23:59:00Z },
  { independent_exit = true, con_id = 202, reason = "Synthetic approval two", approved_at = 2026-09-01T10:00:00Z, expires_at = 2026-11-20T23:59:00Z }
]
min_dte = 10
profit_arm_gain_pct = 50.0
locked_gain_pct = 25.0
tif = "DAY"
order_type = "TRAIL LIMIT"
default_pct = 12.0
min_pct = 8.0
max_pct = 30.0
max_spread_pct_of_mid = 15.0
min_trail_abs = 0.1
spread_multiple = 3.0
limit_offset_abs = 0.05
allow_short_profit_trail = false
`

// ownerLikeConstitution is a synthetic constitution with every capital number
// written and sibling pins that no longer match.
const ownerLikeConstitution = `kind = "ibkr.risk_policy"
schema_version = 1
policy_id = "risk-constitution"
policy_version = 4

[capital]
base_currency = "EUR"
protected_floor = 10000.0
declared_risk_capital = 50000.0
max_equity_age_minutes = 30
max_unreconciled_days = 5

[drawdown]
warn_consumed_pct = 40.0
block_consumed_pct = 80.0
block_enforcement = "hard"

[override]
max_duration_hours = 24

[recon]
amount_tolerance_pct = 0.5
amount_tolerance_min = 5.0
date_window_business_days = 3
max_report_age_days = 7
max_equity_divergence_pct = 2.0

[inventory.rulebook]
id = "rulebook-v2"
version = "2"
[inventory.protection]
id = "protection-mvp"
version = "3"
`

// An upgrade over an owner-like set: the retired protection key is commented
// out in place with a backup and a recommendation, every owner value and
// comment survives, the policy in force is unchanged (no policy_version bump,
// no drift), the missing Rulebook and opportunity files are written, and the
// constitution is never edited.
func TestEnsurePolicyFilesUpgradesAnOwnerLikeSet(t *testing.T) {
	set := policyTestSet(t)
	writePolicyTestFile(t, set.Protection, ownerLikeProtection)
	writePolicyTestFile(t, set.Constitution, ownerLikeConstitution)
	before, _, err := ParseProtection([]byte(ownerLikeProtection))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	startup := ensureActions(EnsureFiles(set, EnsureOptions{Release: "v9.9.9", Now: now}))
	if startup[FileProtection].Action != ActionWouldMigrate || string(readPolicyTestFile(t, set.Protection)) != ownerLikeProtection || string(readPolicyTestFile(t, set.Constitution)) != ownerLikeConstitution {
		t.Fatal("startup changed an existing owner file")
	}
	if startup[FileRulebook].Action != ActionCreated || startup[FileOpportunity].Action != ActionCreated {
		t.Fatal("missing templates were not created")
	}
	got := ensureActions(applyReviewedTestConversions(t, set, EnsureOptions{Release: "v9.9.9", Now: now}))
	prot := got[FileProtection]
	if prot.Action != ActionMigrated || prot.Backup == "" {
		t.Fatalf("protection: %+v", prot)
	}
	if string(readPolicyTestFile(t, prot.Backup)) != ownerLikeProtection {
		t.Fatal("backup did not preserve original")
	}
	migrated := readPolicyTestFile(t, set.Protection)
	after, _, err := ParseProtection(migrated)
	// The one setting ensure adds is the currency leveling table, off, which
	// raises policy_version.
	if err != nil || protectionMaterialisationKey(before) != protectionMaterialisationKey(after) || before.Cash.Leveling != nil ||
		after.Cash.Leveling == nil || after.Cash.Leveling.On() || after.PolicyVersion != before.PolicyVersion+1 {
		t.Fatal("conversion changed settings")
	}
	if !strings.Contains(string(migrated), "Format/comment migration by Canary v9.9.9") {
		t.Fatal("missing provenance")
	}
	for _, a := range EnsureFiles(set, EnsureOptions{Release: "v9.9.9", Now: now.Add(time.Minute)}) {
		if a.Action != ActionUnchanged {
			t.Fatalf("conversion not idempotent: %+v", a)
		}
	}
	if backups, _ := filepath.Glob(set.Protection + ".bak-*"); len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
}

// An older owner Rulebook file (written by `canary rules policy set` before
// files were complete) gains every missing key at Canary's default — since
// amendment 17 the premium budget and net exposure bands in every regime
// table — keeps every owner value and comment, loses the retired keys
// (cash_sell_only_pct, and cash_reserve_min_pct since amendment 17) to
// comments, and reports the recommendations once.
func TestEnsurePolicyFilesMigratesAnOlderRulebookFileInPlace(t *testing.T) {
	set := policyTestSet(t)
	old := `# My Rulebook overrides.
kind = "ibkr.rulebook_policy"
schema_version = 1
policy_id = "rulebook-owner"
policy_version = 5
single_name_watch_pct = 25.0  # set after the spring drawdown
single_name_act_pct = 35.0
cash_reserve_min_pct = 60.0

[modes]
winner_trim = "track"

[regime_confirmed]
cash_sell_only_pct = 10.0
`
	writePolicyTestFile(t, set.Rulebook, old)
	before, err := ParseRulebook([]byte(old))
	if err != nil || !slices.Equal(before.Retired, []string{"cash_reserve_min_pct", "regime_confirmed.cash_sell_only_pct"}) {
		t.Fatalf("old file: %v retired %v", err, before.Retired)
	}
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	a := ensureActions(applyReviewedTestConversions(t, set, EnsureOptions{Release: "v9.9.9", Now: now}))[FileRulebook]
	if a.Action != ActionMigrated || a.Backup == "" || a.Error != "" {
		t.Fatalf("rulebook: %+v", a)
	}
	for _, want := range []string{
		"single_name_act_pct now caps the worst-case loss on one issuer with every leg netted (before amendment 15 it capped stock-equivalent delta): Canary now recommends 40.0; yours is 35.0",
		"single_name_watch_pct now bounds the worst-case loss on one issuer with every leg netted (before amendment 15 it bounded stock-equivalent delta): Canary now recommends 30.0; yours is 25.0",
		"cash_reserve_min_pct is retired: rule 3 is now the premium budget, per regime set in the [regime_*] tables (calm 25.0/35.0, early warning 20.0/35.0, confirmed 15.0/35.0 watch/act % of NLV); yours was 60.0 and is kept only as a comment",
	} {
		if !slices.Contains(a.Notes, want) {
			t.Fatalf("notes %q lack %q", a.Notes, want)
		}
	}
	if !slices.Contains(a.Changes, "added takeover_gap_pct at Canary's default") || !slices.Contains(a.Changes, "added modes.loss_budget at Canary's default") ||
		!slices.Contains(a.Changes, "commented out retired regime_confirmed.cash_sell_only_pct") || !slices.Contains(a.Changes, "added issuer_groups at Canary's default") ||
		!slices.Contains(a.Changes, "commented out retired cash_reserve_min_pct") || slices.Contains(a.Changes, "added cash_reserve_min_pct at Canary's default") ||
		slices.Contains(a.Changes, "added net_exposure_watch_pct at Canary's default") {
		t.Fatalf("changes = %v", a.Changes)
	}
	for _, set := range []string{"regime_calm", "regime_early_warning", "regime_confirmed"} {
		for _, key := range []string{"premium_budget_watch_pct", "premium_budget_act_pct", "net_exposure_watch_pct", "net_exposure_act_pct"} {
			if want := "added " + set + "." + key + " at Canary's default"; !slices.Contains(a.Changes, want) {
				t.Fatalf("changes %v lack %q", a.Changes, want)
			}
		}
	}
	data := readPolicyTestFile(t, set.Rulebook)
	after, err := ParseRulebook(data)
	if err != nil || after.Policy.EffectiveFingerprintKey() != before.Policy.EffectiveFingerprintKey() || after.Policy.Version != 5 || len(after.Missing) != 0 || len(after.Retired) != 0 {
		t.Fatalf("migrated file: err %v version %d missing %v retired %v", err, after.Policy.Version, after.Missing, after.Retired)
	}
	if after.Policy.SingleNameWatchPct != 25 || after.Policy.SingleNameActPct != 35 || after.Policy.ModeFor(risk.RuleLossBudget) != risk.RuleModeAlert ||
		after.Policy.RegimeConfirmed.PremiumBudgetWatchPct != 15 || after.Policy.RegimeConfirmed.NetExposureActPct != 100 {
		t.Fatalf("owner values moved: %+v", after.Policy)
	}
	if !strings.Contains(string(data), "# cash_reserve_min_pct = 60.0  # retired by Canary v9.9.9") {
		t.Fatalf("the retired cash reserve is not kept as a comment:\n%s", data)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(old, "\n"), "\n") {
		if line == "cash_sell_only_pct = 10.0" || strings.HasPrefix(line, "kind =") {
			continue
		}
		if !strings.Contains(string(data), line) {
			t.Fatalf("migration lost the owner's line %q:\n%s", line, data)
		}
	}
	if FileReview(data) != "" {
		t.Fatal("migration marked an owner file unreviewed")
	}
	second := ensureActions(EnsureFiles(set, EnsureOptions{Release: "v9.9.9", Now: now.Add(time.Minute)}))[FileRulebook]
	if second.Action != ActionUnchanged || len(second.Notes) != 0 {
		t.Fatalf("second start: %+v", second)
	}
}

// A file the owner deletes between restarts comes back as Canary's template
// at the next start; the others are untouched.
func TestEnsurePolicyFilesRecreatesAFileDeletedBetweenRestarts(t *testing.T) {
	set := policyTestSet(t)
	EnsureFiles(set, EnsureOptions{Release: "v9.9.9"})
	if _, err := EditRulebook(set.Rulebook, "", []string{"fx_exposure_watch_pct=70"}, nil, false); err != nil {
		t.Fatal(err)
	}
	protection := readPolicyTestFile(t, set.Protection)
	if err := os.Remove(set.Rulebook); err != nil {
		t.Fatal(err)
	}
	got := ensureActions(EnsureFiles(set, EnsureOptions{Release: "v9.9.10"}))
	if got[FileRulebook].Action != ActionCreated || !bytes.Equal(readPolicyTestFile(t, set.Rulebook), RulebookTemplate("v9.9.10")) {
		t.Fatalf("deleted rulebook: %+v", got[FileRulebook])
	}
	if got[FileProtection].Action != ActionUnchanged || !bytes.Equal(readPolicyTestFile(t, set.Protection), protection) {
		t.Fatalf("protection touched: %+v", got[FileProtection])
	}
}

// The dry run behind `canary policy ensure --dry-run` and the explain surface
// reports what a start would do and writes nothing.
func TestEnsurePolicyFilesDryRunWritesNothing(t *testing.T) {
	set := policyTestSet(t)
	writePolicyTestFile(t, set.Protection, ownerLikeProtection)
	got := ensureActions(EnsureFiles(set, EnsureOptions{Release: "v9.9.9", DryRun: true}))
	if got[FileRulebook].Action != ActionWouldCreate || got[FileProtection].Action != ActionWouldMigrate || len(got[FileProtection].Changes) < 1 {
		t.Fatalf("dry run = %+v", got)
	}
	if _, err := os.Stat(set.Rulebook); !os.IsNotExist(err) {
		t.Fatal("dry run wrote the rulebook")
	}
	if string(readPolicyTestFile(t, set.Protection)) != ownerLikeProtection {
		t.Fatal("dry run migrated the protection file")
	}
	if backups, _ := filepath.Glob(set.Protection + ".bak-*"); len(backups) != 0 {
		t.Fatal("dry run took a backup")
	}
}

// A retired key the line editor cannot reach (inside an inline table) is
// left in place, still ignored on load, and the step says so instead of
// rewriting the table.
func TestProtectionMigrationLeavesARetiredKeyItCannotEditAlone(t *testing.T) {
	block := "[buckets.risk_reduction]\nenabled = true\nsingle_name_target_pct_nlv = 22.0\nmax_order_notional = 12000.0\n\n"
	if !strings.Contains(ownerLikeProtection, block) {
		t.Fatal("fixture drifted")
	}
	inline := strings.Replace(strings.Replace(ownerLikeProtection, block, "", 1), "[buckets.theta_hygiene]",
		"[buckets]\nrisk_reduction = { enabled = true, single_name_target_pct_nlv = 22.0, max_order_notional = 12000.0 }\n\n[buckets.theta_hygiene]", 1)
	// A complete currency leveling table, so the retired key is the only
	// thing the step could touch.
	inline += "\n[cash.leveling]\n"
	for _, d := range LevelingWrittenDefaults {
		inline += d.Key + " = " + d.Value + "\n"
	}
	inline += "\n[cash]\nconfirmation_window = \"10m\"\n"
	// Complete option-exit numbers too, for the same reason.
	for _, d := range optionExitWrittenDefaults {
		inline = strings.Replace(inline, "[buckets.trailing_stop.options]\n", "[buckets.trailing_stop.options]\n"+d.key+" = "+d.value+"\n", 1)
	}
	if _, _, err := ParseProtection([]byte(inline)); err != nil {
		t.Fatalf("inline retired key must load: %v", err)
	}
	out, changes, notes, err := migrateProtectionPolicyFile([]byte(inline), "v9.9.9")
	if err != nil || len(changes) != 0 || string(out) != inline || !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "not a plain line") }) {
		t.Fatalf("inline retired key: changes %v notes %v err %v", changes, notes, err)
	}
}

// Policy files follow the XDG config root: an isolated stack writes its templates
// under its own root, and without the variable the paths are the operator's.
func TestPolicyDefaultsFollowTheXDGRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	want := filepath.Join(root, "ibkr", "policies")
	if got := config.PolicyDir(); got != want {
		t.Fatalf("policy dir %s, want %s", got, want)
	}
	for _, got := range []string{DefaultConstitutionPath(), config.DefaultRulebookPolicyFile()} {
		if !strings.HasPrefix(got, want+string(filepath.Separator)) {
			t.Fatalf("%s is not under %s", got, want)
		}
	}
	if got := (config.AutoTrade{}).WithDefaults().PolicyFile; !strings.HasPrefix(got, want) {
		t.Fatalf("protection default %s", got)
	}
	if got := (config.Opportunities{}).WithDefaults().PolicyFile; !strings.HasPrefix(got, want) {
		t.Fatalf("opportunity default %s", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := DefaultConstitutionPath(); got != "~/.config/ibkr/policies/risk-policy.toml" {
		t.Fatalf("the operator's constitution moved: %s", got)
	}
	if got := config.DefaultRulebookPolicyFile(); got != "~/.config/ibkr/policies/rulebook-policy.toml" {
		t.Fatalf("the operator's rulebook moved: %s", got)
	}
}

// Two default files differ only in the release their comments name. A '#'
// inside a quoted value is not a comment.
func TestPolicyActiveLinesIgnoreCommentsOnly(t *testing.T) {
	a := []byte("# written by Canary v1\nwindow = \"10m\"  # written by Canary v1\n\nnote = \"a # b\" # c\npath = 'x#y'\n")
	b := []byte("window = \"10m\"\nnote = \"a # b\"\npath = 'x#y'\n# written by Canary v2\n")
	if policyActiveLines(a) != policyActiveLines(b) || !strings.Contains(policyActiveLines(a), `"a # b"`) || !strings.Contains(policyActiveLines(a), "'x#y'") {
		t.Fatalf("active lines differ or lost a quoted '#':\n%q\n%q", policyActiveLines(a), policyActiveLines(b))
	}
	if policyActiveLines(a) == policyActiveLines([]byte("window = \"15m\"\nnote = \"a # b\"\npath = 'x#y'\n")) {
		t.Fatal("a changed setting was not seen")
	}
}
