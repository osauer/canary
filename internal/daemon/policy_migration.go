// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/risk"
)

// PolicyMigrationApproval binds an operator-reviewed conversion to the exact
// input and proposed bytes. It never supplies values or paths to the converter.
type PolicyMigrationApproval struct {
	Path         string `json:"path"`
	BeforeSHA256 string `json:"before_sha256"`
	AfterSHA256  string `json:"after_sha256"`
}

func policyFileDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func previewPolicyFileMigration(k policyFileKind, data []byte, release string) ([]byte, []string, []string, error) {
	out, changes, notes, err := k.migrate(data, release)
	if err != nil {
		return nil, nil, notes, err
	}
	// Low-revision constitutions retain their historical semantics. A format
	// conversion that enabled features would require a separate policy decision.
	if k.name == PolicyFileConstitution && bytes.Equal(out, data) && len(notes) > 0 {
		return data, nil, notes, nil
	}
	kind := map[string]string{PolicyFileRulebook: risk.RulebookPolicyKind, PolicyFileProtection: protectionPolicyKind, PolicyFileOpportunity: opportunityPolicyKind, PolicyFileConstitution: risk.ConstitutionKind}[k.name]
	var envelope struct {
		Kind string `toml:"kind"`
	}
	if _, err := toml.Decode(string(out), &envelope); err != nil {
		return nil, nil, notes, err
	}
	if envelope.Kind != kind {
		doc := parseTOMLDoc(out)
		doc.set("", "kind", tomlLiteral(kind), nil)
		out = doc.bytes()
		changes = append(changes, "use canonical kind "+kind+" (legacy alias remains readable)")
	}
	keyOf := effectivePolicyFileKey
	switch k.name {
	case PolicyFileProtection:
		// Writing the cash sweep's missing sizing numbers and the currency
		// leveling keys are the protection conversions that change the
		// policy in force; migrateProtectionPolicyFile proves they change
		// nothing else.
		keyOf = protectionMaterialisationFileKey
	case PolicyFileConstitution:
		// Writing the missing [order_limits] keys and the mandate defaults
		// are the constitution conversions that change the policy in force;
		// every other setting, every order-limit key and every mandate
		// default table already written must stay as it is.
		keyOf = constitutionMaterialisationFileKey
		var before, after risk.Constitution
		if _, err := toml.Decode(string(data), &before); err != nil {
			return nil, nil, notes, err
		}
		if _, err := toml.Decode(string(out), &after); err != nil || !orderLimitsPreserved(before.OrderLimits, after.OrderLimits) {
			return nil, nil, notes, fmt.Errorf("conversion would change a written [order_limits] key; nothing written: %v", err)
		}
		if !mandateDefaultsPreserved(before.Mandate, after.Mandate) {
			return nil, nil, notes, fmt.Errorf("conversion would change a written mandate default table key ([mandate.iv_fallback], [mandate.index_hedge], [mandate.regime_gate] or [mandate.reduction]); nothing written")
		}
	}
	beforeKey, err := keyOf(k.name, data)
	if err != nil {
		return nil, nil, notes, err
	}
	afterKey, err := keyOf(k.name, out)
	if err != nil || beforeKey == "" || beforeKey != afterKey {
		return nil, nil, notes, fmt.Errorf("conversion would change effective %s settings; nothing written: %v", k.name, err)
	}
	if len(changes) > 0 && !bytes.Equal(data, out) {
		trailer := "; effective settings verified unchanged."
		if exactBefore, err := effectivePolicyFileKey(k.name, data); err == nil {
			if exactAfter, err := effectivePolicyFileKey(k.name, out); err == nil && exactBefore != exactAfter {
				trailer = "; missing cash management keys written, every other setting verified unchanged."
				if k.name == PolicyFileConstitution {
					trailer = constitutionMigrationTrailer(changes)
				}
			}
		}
		out = append(out, []byte("\n# Format/comment migration by Canary "+sanitizeReleaseLabel(release)+trailer+"\n")...)
	}
	return out, changes, notes, nil
}

func effectivePolicyFileKey(name string, data []byte) (string, error) {
	switch name {
	case PolicyFileRulebook:
		read, err := parseRulebookPolicy(data)
		return read.policy.EffectiveFingerprintKey(), err
	case PolicyFileProtection:
		p, _, err := parseProtectionPolicy(data)
		return effectiveProtectionPolicy(p).Key, err
	case PolicyFileOpportunity:
		p, err := parseOpportunityPolicy(data)
		return effectiveOpportunityPolicy(p).Key, err
	case PolicyFileConstitution:
		if err := parseConstitutionPolicy(data); err != nil {
			return "", err
		}
		var c risk.Constitution
		_, err := toml.Decode(string(data), &c)
		return c.EffectiveFingerprintKey(), err
	default:
		return "", fmt.Errorf("unknown policy %q", name)
	}
}

func protectionMaterialisationFileKey(_ string, data []byte) (string, error) {
	p, _, err := parseProtectionPolicy(data)
	if err != nil {
		return "", err
	}
	return protectionMaterialisationKey(p), nil
}

// migrateConstitutionPolicyFileFrom converts a constitution to schema 2 when
// its semantics allow, and writes every [order_limits] key it lacks from
// src, config.toml [trading] as written (owner decision 2026-10-05 19:56
// CEST), or from the owner's decided value, raising policy_version.
// writeMandateDefaults lets it write the mandate defaults
// (PolicyFileSet.WriteMandateDefaults).
func migrateConstitutionPolicyFileFrom(src config.Trading, srcRead, writeMandateDefaults bool, defaultsDone ...string) func([]byte, string) ([]byte, []string, []string, error) {
	return func(data []byte, _ string) ([]byte, []string, []string, error) {
		var c risk.Constitution
		if _, err := toml.Decode(string(data), &c); err != nil {
			return nil, nil, nil, err
		}
		doc := parseTOMLDoc(data)
		var changes, notes []string
		switch {
		case !c.Semantics().ProcessReminders:
			notes = append(notes, "legacy accounting/reminder semantics retained; conversion needs a separate policy decision")
		case c.SchemaVersion != 2:
			doc.set("", "schema_version", "2", nil)
			changes = append(changes, "schema 2 separates format semantics from document revision")
		}
		limits := migrateConstitutionOrderLimits(doc, c, src, srcRead)
		changes = append(changes, limits...)
		changes = append(changes, migrateConstitutionMandateDefaults(doc, c, string(data), len(limits) == 0, writeMandateDefaults, defaultsDone)...)
		if len(changes) == 0 {
			return data, nil, notes, nil
		}
		return doc.bytes(), changes, notes, nil
	}
}

func migrateOpportunityPolicyFile(data []byte, release string) ([]byte, []string, []string, error) {
	p, err := parseOpportunityPolicy(data)
	if err != nil {
		return nil, nil, nil, err
	}
	var raw map[string]any
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, nil, nil, err
	}
	doc := parseTOMLDoc(data)
	var changes []string
	// The Add picker's bands are written where the file has none, with the
	// values Add uses without them, so the owner sees and owns them (owner,
	// 2026-10-30 06:56 CET). A side the owner wrote is never rewritten.
	addDefaults := defaultOpportunityAddPolicy()
	switch {
	case !md.IsDefined("add"):
		doc.insert("add", addPolicyTableLines(release)[1:])
		changes = append(changes, "write [add] call and put horizons with Canary's defaults")
	default:
		if !md.IsDefined("add", "calls") {
			doc.insert("add", addHorizonsText("calls", addDefaults.Calls))
			changes = append(changes, "write [add].calls with Canary's defaults")
		}
		if !md.IsDefined("add", "puts") {
			doc.insert("add", addHorizonsText("puts", addDefaults.Puts))
			changes = append(changes, "write [add].puts with Canary's defaults")
		}
	}
	if p.SchemaVersion != 2 {
		doc.set("", "schema_version", "2", nil)
		changes = append(changes, "schema 2; materialise legacy effective values, including zero/false")
	}
	e := p.Buckets.OptionExercise
	for _, row := range []struct {
		key   string
		value any
	}{
		{"enabled", e.Enabled}, {"min_total_gain", e.MinTotalGain}, {"min_gain_pct_intrinsic", e.MinGainPctIntrinsic},
		{"require_rth", e.RequireRTH}, {"max_quote_age", e.MaxQuoteAge}, {"require_american_style", e.RequireAmericanStyle},
	} {
		doc.set("buckets.option_exercise", row.key, tomlValueText(row.value), nil)
	}
	for _, key := range []string{"profile", "authority.exercise_reduce_only", "authority.auto_submit", "buckets.option_exercise.allow_no_option_bid"} {
		table, leaf, found := strings.CutLast(key, ".")
		if !found {
			table, leaf = "", key
		}
		if doc.commentOut(table, leaf, "retired: "+opportunityPolicyHelp[key]) {
			changes = append(changes, "comment out "+key+" (no execution authority)")
		}
	}
	out := doc.bytes()
	if !bytes.Equal(out, data) && len(changes) == 0 {
		changes = append(changes, "materialise effective exercise settings")
	}
	return out, changes, nil, nil
}

// policyFileDiff keeps a common prefix/suffix and shows the exact changed
// region. The preview stays local; it can contain the owner's private settings.
func policyFileDiff(path string, before, after []byte) string {
	a, b := strings.Split(string(before), "\n"), strings.Split(string(after), "\n")
	start, endA, endB := 0, len(a), len(b)
	for start < endA && start < endB && a[start] == b[start] {
		start++
	}
	for endA > start && endB > start && a[endA-1] == b[endB-1] {
		endA--
		endB--
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s (proposed)\n@@ -%d,%d +%d,%d @@\n", path, path, start+1, endA-start, start+1, endB-start)
	for _, line := range a[start:endA] {
		out.WriteString("-" + line + "\n")
	}
	for _, line := range b[start:endB] {
		out.WriteString("+" + line + "\n")
	}
	return out.String()
}

// constitutionMigrationTrailer names what a constitution conversion wrote.
// The mandate note also keeps a table the owner deletes from being written
// again.
func constitutionMigrationTrailer(changes []string) string {
	var parts []string
	joined := strings.Join(changes, "\n")
	if strings.Contains(joined, "write [order_limits].") {
		parts = append(parts, "missing [order_limits] keys written (owner decisions 2026-10-05 19:56 CEST and 2026-10-06 20:17 CEST; each key's comment names its source)")
	}
	for _, b := range mandateDefaultBatches {
		if strings.Contains(joined, "("+b.source+")") {
			parts = append(parts, b.note+" ("+b.source+"; a table you delete stays deleted)")
		}
	}
	return "; " + strings.Join(parts, "; ") + ", every other setting verified unchanged."
}
