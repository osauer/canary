// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Rulebook policy sources: the compiled baseline, or the owner's file.
const (
	rulebookPolicySourceDefault = "compiled-default"
	rulebookPolicySourceFile    = "file"
)

// rulebookPolicyRead is one read of the owner's file over the compiled
// baseline: the policy, where it came from, the keys the file sets, and the
// retired keys it still carries, which no rule reads.
type rulebookPolicyRead struct {
	policy    risk.RulebookPolicy
	source    string
	overrides []string
	retired   []string
	// missing lists the keys Canary's template writes that the file lacks;
	// they follow Canary's defaults until the file carries them.
	missing []string
	// review is PolicyReviewUnreviewed while the file is Canary's template.
	review string
}

// loadRulebookPolicyFile reads the owner's file over the compiled baseline.
// An absent file is the baseline itself, not an error.
func loadRulebookPolicyFile(path string) (rulebookPolicyRead, error) {
	base := rulebookPolicyRead{policy: risk.DefaultRulebookPolicy(), source: rulebookPolicySourceDefault}
	if strings.TrimSpace(path) == "" {
		return base, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return base, nil
	}
	if err != nil {
		return rulebookPolicyRead{}, fmt.Errorf("read rulebook policy %s: %w", path, err)
	}
	read, err := parseRulebookPolicy(data)
	if err != nil {
		return rulebookPolicyRead{}, fmt.Errorf("rulebook policy %s: %w", path, err)
	}
	read.source = rulebookPolicySourceFile
	read.review = policyFileReview(data)
	return read, nil
}

// parseRulebookPolicy decodes a policy file over the compiled baseline and
// lists the threshold and mode keys it sets. Unknown keys are refused so a
// misspelt limit cannot silently keep the baseline. A retired key is listed
// instead: refusing it would void every limit the file sets over a key that
// changes nothing.
func parseRulebookPolicy(data []byte) (rulebookPolicyRead, error) {
	policy := risk.DefaultRulebookPolicy()
	md, err := toml.Decode(string(data), &policy)
	if err != nil {
		return rulebookPolicyRead{}, fmt.Errorf("parse: %w", err)
	}
	var unknown, retired []string
	if md.IsDefined("earnings_stale_days") {
		retired = append(retired, "earnings_stale_days")
	}
	for _, k := range md.Undecoded() {
		if name := k.String(); retiredRulebookKey(name) {
			retired = append(retired, name)
		} else {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return rulebookPolicyRead{}, fmt.Errorf("unknown key(s): %s", strings.Join(unknown, ", "))
	}
	policy.Normalize()
	if err := policy.Validate(); err != nil {
		return rulebookPolicyRead{}, err
	}
	var overrides []string
	defined := map[string]bool{}
	for _, key := range md.Keys() {
		name := key.String()
		defined[name] = true
		switch name {
		case "kind", "schema_version", "policy_id", "policy_version":
			continue
		}
		if md.Type(key...) == "Hash" || retiredRulebookKey(name) {
			continue
		}
		overrides = append(overrides, name)
	}
	var missing []string
	for _, key := range rulebookTemplateKeySet() {
		if !defined[key] {
			missing = append(missing, key)
		}
	}
	slices.Sort(overrides)
	slices.Sort(retired)
	return rulebookPolicyRead{policy: policy, overrides: overrides, retired: retired, missing: missing}, nil
}

// Why each retired Rulebook key is ignored.
const (
	retiredCashSellOnlyReason   = "no rule reads cash_sell_only_pct (rule 3 is the premium budget: premium_budget_watch_pct and premium_budget_act_pct in each [regime_*] table)"
	retiredCashReserveReason    = "rule 3 is the premium budget since amendment 17 (premium_budget_watch_pct and premium_budget_act_pct in each [regime_*] table); no rule reads available funds against a reserve"
	retiredNetExposureTopReason = "rule 15's bands are regime-conditional since amendment 17: net_exposure_watch_pct and net_exposure_act_pct live in each [regime_*] table"
)

// retiredRulebookKey reports whether key is one an owner file may still carry
// although no rule reads it: cash_sell_only_pct in a regime set, which
// canary policy default rulebook wrote until v3.11.1; earnings_stale_days;
// and, since amendment 17, the top-level cash_reserve_min_pct,
// net_exposure_watch_pct and net_exposure_act_pct. Loading ignores it and
// says so, set refuses it, and any edit removes it. The regime tables'
// net_exposure_* keys are live and never retired.
func retiredRulebookKey(key string) bool {
	switch key {
	case "earnings_stale_days", "cash_reserve_min_pct", "net_exposure_watch_pct", "net_exposure_act_pct":
		return true
	}
	set, leaf, ok := strings.Cut(key, ".")
	return ok && leaf == "cash_sell_only_pct" &&
		(set == "regime_calm" || set == "regime_early_warning" || set == "regime_confirmed")
}

// retiredRulebookMigrationNote tells the owner, when an upgrade comments out
// a retired key that carried a limit, what replaced it and what the file
// said; "" when there is nothing to recommend.
func retiredRulebookMigrationNote(key string, yours any) string {
	p := risk.DefaultRulebookPolicy()
	switch key {
	case "cash_reserve_min_pct":
		return fmt.Sprintf("cash_reserve_min_pct is retired: rule 3 is now the premium budget, per regime set in the [regime_*] tables (calm %s/%s, early warning %s/%s, confirmed %s/%s watch/act %% of NLV); yours was %s and is kept only as a comment",
			tomlFloat(p.RegimeCalm.PremiumBudgetWatchPct), tomlFloat(p.RegimeCalm.PremiumBudgetActPct),
			tomlFloat(p.RegimeEarlyWarning.PremiumBudgetWatchPct), tomlFloat(p.RegimeEarlyWarning.PremiumBudgetActPct),
			tomlFloat(p.RegimeConfirmed.PremiumBudgetWatchPct), tomlFloat(p.RegimeConfirmed.PremiumBudgetActPct), tomlLiteral(yours))
	case "net_exposure_watch_pct", "net_exposure_act_pct":
		return fmt.Sprintf("%s moved into the [regime_*] tables (rule 15 is regime-conditional); yours was %s and is kept only as a comment, and each regime table now carries Canary's default", key, tomlLiteral(yours))
	default:
		return ""
	}
}

func retiredRulebookKeyReason(key string) string {
	switch key {
	case "earnings_stale_days":
		return "no rule reads earnings_stale_days; earnings freshness follows the provider's 24-hour check"
	case "cash_reserve_min_pct":
		return retiredCashReserveReason
	case "net_exposure_watch_pct", "net_exposure_act_pct":
		return retiredNetExposureTopReason
	}
	return retiredCashSellOnlyReason
}

func retiredRulebookDiagnostics(keys []string) []rpc.PolicyDiagnostic {
	var diagnostics []rpc.PolicyDiagnostic
	for _, key := range keys {
		feature := "premium_budget"
		switch key {
		case "earnings_stale_days":
			feature = "earnings"
		case "net_exposure_watch_pct", "net_exposure_act_pct":
			feature = "net_exposure"
		}
		diagnostics = append(diagnostics, rpc.PolicyDiagnostic{Key: key, Feature: feature, Message: "ignored retired key: " + retiredRulebookKeyReason(key) + "; canary rules policy reset KEY removes it"})
	}
	return diagnostics
}
