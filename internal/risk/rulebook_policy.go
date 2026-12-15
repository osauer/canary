// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

// RulebookPolicyKind identifies an owner Rulebook policy file.
const RulebookPolicyKind = "canary.rulebook_policy"

// RegimeBucketCalm and the related constants are normalized regime buckets
// consumed by regime-conditional rules. The evaluator does not accept raw
// lifecycle stage names.
const (
	RegimeBucketCalm         = "calm"
	RegimeBucketEarlyWarning = "early_warning"
	RegimeBucketConfirmed    = "confirmed"
)

// RegimeThresholds is one stage's threshold set for the regime-conditional
// rules: rule 3 premium budget and rule 4 extrinsic budget (both
// ex-protection), rule 12 protection band, rule 15 net exposure.
type RegimeThresholds struct {
	// PremiumBudgetWatchPct is rule 3's watch level, the budget for new buying: premium at risk in long options, protection included (the higher of price paid and current value, a spread at what the pair can lose, summed) as a percent of NLV. It tightens with the regime; at watch or act option buys are held.
	PremiumBudgetWatchPct float64 `toml:"premium_budget_watch_pct" json:"premium_budget_watch_pct"`
	// PremiumBudgetActPct is rule 3's act level, the cap on the same measure. Canary's default is the same in every regime set, so a rise in volatility alone never forces a sale; tighten it per set if you want. Under basis = rulebook the budget governor sells back to the set's watch level once the total reaches it.
	PremiumBudgetActPct float64 `toml:"premium_budget_act_pct" json:"premium_budget_act_pct"`
	// ExtrinsicWatchPct is rule 4's watch level: option time value outside protection as a percent of NLV.
	ExtrinsicWatchPct float64 `toml:"extrinsic_watch_pct" json:"extrinsic_watch_pct"`
	// ExtrinsicActPct is rule 4's act level: option time value outside protection as a percent of NLV.
	ExtrinsicActPct float64 `toml:"extrinsic_act_pct" json:"extrinsic_act_pct"`
	// HedgeBandMinPct is rule 12's lower bound: index protection as a percent of gross long exposure.
	HedgeBandMinPct float64 `toml:"hedge_band_min_pct" json:"hedge_band_min_pct"`
	// HedgeBandMaxPct is rule 12's upper bound: index protection as a percent of gross long exposure.
	HedgeBandMaxPct float64 `toml:"hedge_band_max_pct" json:"hedge_band_max_pct"`
	// NetExposureWatchPct is rule 15's watch level: the magnitude of the whole book's signed stock-equivalent exposure, hedges included, as a percent of NLV. Material missing delta may prove a breach by a lower bound but cannot prove a pass. At watch or act, orders that add to the flagged side are held.
	NetExposureWatchPct float64 `toml:"net_exposure_watch_pct" json:"net_exposure_watch_pct"`
	// NetExposureActPct is rule 15's act level for the same measure; the stress read calls it urgent while the regime set is confirmed.
	NetExposureActPct float64 `toml:"net_exposure_act_pct" json:"net_exposure_act_pct"`
}

// RulebookPolicy carries the Rulebook's verdict thresholds and rule modes.
// DefaultRulebookPolicy is the compiled baseline; the owner's
// rulebook-policy.toml overrides any subset of it, and absent keys keep the
// baseline. It owns rulebook verdict thresholds, not the source observations
// that callers map into RuleInputs.
type RulebookPolicy struct {
	// Kind identifies the file type (canary.rulebook_policy); ibkr.rulebook_policy remains a supported alias. It grants no authority.
	Kind string `toml:"kind" json:"-"`
	// SchemaVersion selects the file format (1), independently of the owner revision.
	SchemaVersion int `toml:"schema_version" json:"-"`
	// ID names the policy (baseline rulebook-v5; canary rules policy set writes rulebook-owner).
	ID string `toml:"policy_id" json:"id"`
	// Version records the owner revision; raise it for material edits. Cosmetic edits do not change operational identity. The first valid file is adopted at any positive revision.
	Version int `toml:"policy_version" json:"version"`
	// Modes controls presentation and alerts: off hides the row, track shows it without alerts, alert enables alert production. Shared measurements still run; independent proposal buckets retain their own enablement.
	Modes map[string]string `toml:"modes" json:"modes"`

	// SingleNameWatchPct watches at or above this modelled worst-case issuer loss as a percent of NLV (account equity). All issuer legs are netted from current marks; an authorised risk-reduction proposal trims toward this level.
	SingleNameWatchPct float64 `toml:"single_name_watch_pct" json:"single_name_watch_pct"`
	// SingleNameActPct acts at or above this issuer loss as a percent of NLV. This can generate a trim proposal; it never authorises an order.
	SingleNameActPct float64 `toml:"single_name_act_pct" json:"single_name_act_pct"`
	// TakeoverGapPct is the upward price scenario, in percent, for short stock and uncovered short calls. It is a finite scenario for an unbounded loss, not a maximum possible loss.
	TakeoverGapPct float64 `toml:"takeover_gap_pct" json:"takeover_gap_pct"`
	// HedgeMinDays is the minimum calendar days to expiry for same-issuer option hedge credit; expiry must also follow known earnings. Unknown earnings falls back to this minimum alone. Cross-issuer index hedges give no issuer credit.
	HedgeMinDays int `toml:"hedge_min_days" json:"hedge_min_days"`
	// ExitParticipationPct is the percentage of 20-day average daily share volume available per exit day. Missing volume leaves the normal concentration bands in use, with liquidity unmeasured.
	ExitParticipationPct float64 `toml:"exit_participation_pct" json:"exit_participation_pct"`
	// IlliquidDaysToExit switches to the illiquid bands only when estimated exit days strictly exceed this value.
	IlliquidDaysToExit float64 `toml:"illiquid_days_to_exit" json:"illiquid_days_to_exit"`
	// IlliquidWatchPct watches at or above this illiquid issuer loss as a percent of NLV.
	IlliquidWatchPct float64 `toml:"illiquid_watch_pct" json:"illiquid_watch_pct"`
	// IlliquidActPct acts at or above this illiquid issuer loss as a percent of NLV.
	IlliquidActPct float64 `toml:"illiquid_act_pct" json:"illiquid_act_pct"`
	// DeltaSwingWatchPct watches at or above this magnitude of issuer dollar delta as a percent of NLV. Protection-classified index short delta is exempt. Rule 16 never acts or trims.
	DeltaSwingWatchPct float64 `toml:"delta_swing_watch_pct" json:"delta_swing_watch_pct"`
	// ClusterDropPct is the downward price scenario, in percent, for every issuer in a declared cluster. Empty clusters leave rule 17 unevaluated.
	ClusterDropPct float64 `toml:"cluster_drop_pct" json:"cluster_drop_pct"`
	// ClusterWatchPct watches at or above this cluster scenario loss as a percent of NLV. Rule 17 never acts or trims.
	ClusterWatchPct float64 `toml:"cluster_watch_pct" json:"cluster_watch_pct"`
	// BudgetWatchPct watches at or above this issuer loss as a percent of effective risk capital: the lesser of declared risk capital and equity above the protected floor. Missing capital inputs remain unknown. Rule 18 never acts or trims.
	BudgetWatchPct float64 `toml:"budget_watch_pct" json:"budget_watch_pct"`
	// IssuerGroups joins share classes and ADR/ordinary lines into one issuer, keyed by a name you choose. Canary has no issuer data: an ungrouped symbol is its own issuer.
	IssuerGroups map[string][]string `toml:"issuer_groups" json:"issuer_groups"`
	// Clusters names related issuers that rule 17 tests falling together, keyed by a name you choose; members are symbols or issuer group names.
	Clusters map[string][]string `toml:"clusters" json:"clusters"`

	// OptionLineWatchPct watches at or above this long-option premium at risk (the higher of cost and current value) as a percent of NLV. Missing cost falls back to current value; protection uses the separate hedge bands.
	OptionLineWatchPct float64 `toml:"option_line_watch_pct" json:"option_line_watch_pct"`
	// OptionLineActPct acts at or above this long-option premium at risk as a percent of NLV. It also supplies the budget governor's per-line limit under basis = rulebook.
	OptionLineActPct float64 `toml:"option_line_act_pct" json:"option_line_act_pct"`
	// OptionNameActPct caps the premium at risk on one underlying, every long option on it summed, protection included (the higher of price paid and current value, as rule 2 measures a line), as a percent of NLV. An option buy that would take the name past it is refused at every order gate; the premium budget's act level caps the book the same way. Owner decision 2026-10-23 18:22 CEST: options add risk within premium limits, not within the mandate's volatility budget.
	OptionNameActPct float64 `toml:"option_name_act_pct" json:"option_name_act_pct"`
	// HedgeLineWatchPct watches at or above this protection option's premium at risk as a percent of NLV. Rule 12 separately measures total hedge size.
	HedgeLineWatchPct float64 `toml:"hedge_line_watch_pct" json:"hedge_line_watch_pct"`
	// HedgeLineActPct acts at or above this protection option's premium at risk as a percent of NLV.
	HedgeLineActPct float64 `toml:"hedge_line_act_pct" json:"hedge_line_act_pct"`

	// RunwayWatchDTE watches long options at this many calendar days to expiry or fewer. ITM and eligible hedge legs are exempt; excessive hedging removes the hedge exemption.
	RunwayWatchDTE int `toml:"runway_watch_dte" json:"runway_watch_dte"`
	// RunwayActDTE acts on the same long-option scope at this many calendar days to expiry or fewer.
	RunwayActDTE int `toml:"runway_act_dte" json:"runway_act_dte"`
	// RunwayITMDeltaFloor exempts a long option when absolute delta is at least this fraction (0.70 means 70 delta). Missing delta gives no ITM exemption.
	RunwayITMDeltaFloor float64 `toml:"runway_itm_delta_floor" json:"runway_itm_delta_floor"`

	// ShortPutActLinePctNLV acts when one short put spanning earnings has assignment notional at or above this percent of NLV. Short calls spanning earnings always act.
	ShortPutActLinePctNLV float64 `toml:"short_put_act_line_pct_nlv" json:"short_put_act_line_pct_nlv"`
	// ShortPutActNamePctNLV acts when a name's short puts spanning earnings together reach this assignment notional as a percent of NLV.
	ShortPutActNamePctNLV float64 `toml:"short_put_act_name_pct_nlv" json:"short_put_act_name_pct_nlv"`

	// EarningsFreezeSessions is the pre-earnings window in US sessions, zero through this value inclusive. Rule 8 acts on an issuer already at rule 1's watch/act level inside it; rule 20 acts on any long option premium at risk on a held name inside it. Missing applicable earnings or size evidence is unknown. Freeze is a finding, not an order prohibition.
	EarningsFreezeSessions int `toml:"earnings_freeze_sessions" json:"earnings_freeze_sessions"`

	// RedOnGreenNameDropPct watches a stock-leg day change at or below this negative percent when SPY meets red_on_green_spy_up_pct. Missing stock-leg tape is not screened; absent SPY makes the row unknown. US session only.
	RedOnGreenNameDropPct float64 `toml:"red_on_green_name_drop_pct" json:"red_on_green_name_drop_pct"`
	// RedOnGreenSPYUpPct activates rule 9 when SPY's day gain is at or above this percent; the holding must also meet its drop threshold.
	RedOnGreenSPYUpPct float64 `toml:"red_on_green_spy_up_pct" json:"red_on_green_spy_up_pct"`
	// WinnerTrimDayUpPct watches a holding whose stock-leg day gain is at or above this percent and whose absolute stock-equivalent exposure meets winner_trim_min_exposure_pct. Missing tape is not screened. US session only; no automatic trim is authorised here.
	WinnerTrimDayUpPct float64 `toml:"winner_trim_day_up_pct" json:"winner_trim_day_up_pct"`
	// WinnerTrimMinExpoPct is rule 10's inclusive minimum absolute stock-equivalent exposure as a percent of NLV. A qualifying gain with unmeasured size remains unknown.
	WinnerTrimMinExpoPct float64 `toml:"winner_trim_min_exposure_pct" json:"winner_trim_min_exposure_pct"`

	// RegimeCalm holds rules 3, 4, 12 and 15 levels in a calm regime. A
	// carried regime stage evaluates the carried set and the calm set and
	// keeps the worse verdict, so stale regime data can hold or tighten a
	// verdict but never relax it; a never-seen stage uses the calm set.
	RegimeCalm RegimeThresholds `toml:"regime_calm" json:"regime_calm"`
	// RegimeEarlyWarning holds rules 3, 4, 12 and 15 levels in an early-warning regime.
	RegimeEarlyWarning RegimeThresholds `toml:"regime_early_warning" json:"regime_early_warning"`
	// RegimeConfirmed holds rules 3, 4, 12 and 15 levels in a confirmed-stress regime.
	RegimeConfirmed RegimeThresholds `toml:"regime_confirmed" json:"regime_confirmed"`
	// RegimeStageMaxAgeMinutes bounds trust in the latched regime stage, in minutes. Carried or missing stages evaluate both the carried set and calm set, keeping the worse verdict; stale evidence cannot relax a band.
	RegimeStageMaxAgeMinutes int `toml:"regime_stage_max_age_minutes" json:"regime_stage_max_age_minutes"`
	// OverhedgeMultiple is the over-hedge boundary as a multiple of rule 12's band top: rule 12 acts above
	// this multiple of the current regime's top, and index puts above this multiple of the widest regime's
	// top count as directional exposure rather than protection.
	OverhedgeMultiple float64 `toml:"overhedge_multiple" json:"overhedge_multiple"`

	// ExitWatchLossPct watches at or above this percentage of premium paid lost on a long option. Protection-classified hedges are exempt.
	ExitWatchLossPct float64 `toml:"exit_watch_loss_pct" json:"exit_watch_loss_pct"`
	// ExitActLossPct acts at or above this percentage of premium paid lost on a non-protection long option. The loss-exit bucket may propose a sale; a separate permission check governs submission.
	ExitActLossPct float64 `toml:"exit_act_loss_pct" json:"exit_act_loss_pct"`

	// FXExposureWatchPct watches at or above this magnitude of combined non-base-currency exposure as a percent of NLV. No act tier; missing account or currency evidence remains unknown.
	FXExposureWatchPct float64 `toml:"fx_exposure_watch_pct" json:"fx_exposure_watch_pct"`

	// MarginHeadroomWatchPct watches strictly below this broker excess liquidity as a percent of NLV (rule 19), the worse of the current and the look-ahead figure when the broker reports both; a reading exactly at the level passes. Missing excess liquidity or NLV is unknown, never a pass.
	MarginHeadroomWatchPct float64 `toml:"margin_headroom_watch_pct" json:"margin_headroom_watch_pct"`
	// MarginHeadroomActPct acts strictly below this excess liquidity as a percent of NLV; it may not exceed the watch level. Rule 19 never trims and drives no proposal.
	MarginHeadroomActPct float64 `toml:"margin_headroom_act_pct" json:"margin_headroom_act_pct"`

	// HedgeSymbols lists the index underlyings whose long puts can classify as protection (rules 1, 2, 5, 12, 13).
	HedgeSymbols []string `toml:"hedge_symbols" json:"hedge_symbols"`

	// GreeksGapFloorPctNLV is the materiality floor: a name whose legs missing delta exceed this share of NLV makes exposure rules unknown rather than understated.
	GreeksGapFloorPctNLV float64 `toml:"greeks_gap_floor_pct_nlv" json:"greeks_gap_floor_pct_nlv"`

	// EarningsStaleDays is retired compatibility metadata; no rule reads it. Earnings provider evidence older than 24 hours is stale; this key cannot change that.
	EarningsStaleDays int `toml:"earnings_stale_days" json:"earnings_stale_days"`
}

// DefaultRulebookPolicy returns the compiled baseline policy.
func DefaultRulebookPolicy() RulebookPolicy {
	return RulebookPolicy{
		ID:      "rulebook-v5",
		Version: 5,
		Modes: map[string]string{
			RuleSingleNameExposure: RuleModeAlert,
			RuleOptionLinePremium:  RuleModeTrack,
			RuleCashSellOnly:       RuleModeAlert,
			RuleExtrinsicBudget:    RuleModeAlert,
			RuleExpiryRunway:       RuleModeAlert,
			RuleCatalystCoverage:   RuleModeTrack,
			RuleOverwriteEarnings:  RuleModeAlert,
			RuleEarningsSizeFreeze: RuleModeTrack,
			RuleRedOnGreen:         RuleModeOff,
			RuleWinnerTrim:         RuleModeOff,
			RuleGreenDayAction:     RuleModeOff,
			RuleHedgeIntegrity:     RuleModeAlert,
			RuleExitDiscipline:     RuleModeAlert,
			RuleFXExposure:         RuleModeTrack,
			RuleNetExposure:        RuleModeTrack,
			RuleDeltaSwing:         RuleModeTrack,
			RuleClusterStress:      RuleModeTrack,
			RuleLossBudget:         RuleModeAlert,
			RuleMarginHeadroom:     RuleModeAlert,
			// Rule 20 alerts by default: the row exists so that premium added
			// into a print is seen, which rule 8 in track mode never showed
			// (a held name, 2026-10-29). Proposed 2026-10-31; the owner's file decides.
			RuleEarningsPremiumFreeze: RuleModeAlert,
		},
		SingleNameWatchPct:   30,
		SingleNameActPct:     40,
		TakeoverGapPct:       100,
		HedgeMinDays:         14,
		ExitParticipationPct: 20,
		IlliquidDaysToExit:   3,
		IlliquidWatchPct:     20,
		IlliquidActPct:       30,
		DeltaSwingWatchPct:   30,
		ClusterDropPct:       30,
		ClusterWatchPct:      15,
		BudgetWatchPct:       100,
		IssuerGroups:         map[string][]string{},
		Clusters:             map[string][]string{},
		OptionLineWatchPct:   5,
		OptionLineActPct:     10,
		// The per-name premium cap for option additions: 15% of NLV (owner
		// decision 2026-10-23 18:22 CEST). Written into the policy file at
		// this value by the rulebook migration; the file is read from there.
		OptionNameActPct:       15,
		HedgeLineWatchPct:      15,
		HedgeLineActPct:        25,
		RunwayWatchDTE:         14,
		RunwayActDTE:           7,
		RunwayITMDeltaFloor:    0.70,
		ShortPutActLinePctNLV:  10,
		ShortPutActNamePctNLV:  20,
		EarningsFreezeSessions: 3,
		RedOnGreenNameDropPct:  -1.5,
		RedOnGreenSPYUpPct:     0.5,
		WinnerTrimDayUpPct:     4,
		WinnerTrimMinExpoPct:   15,
		// Rule 3 premium budget and rule 15 net exposure bands: owner
		// decisions of 2026-09-30 (amendment 17). Rule 3's watch level (the
		// budget for new buying) tightens with the regime; its act level (the
		// cap) is the same in every set by default (reviewer decision
		// 2026-09-30 10:12 CEST), so volatility alone forces no sale.
		RegimeCalm: RegimeThresholds{
			PremiumBudgetWatchPct: 25,
			PremiumBudgetActPct:   35,
			ExtrinsicWatchPct:     10,
			ExtrinsicActPct:       15,
			HedgeBandMinPct:       25,
			HedgeBandMaxPct:       35,
			NetExposureWatchPct:   100,
			NetExposureActPct:     150,
		},
		RegimeEarlyWarning: RegimeThresholds{
			PremiumBudgetWatchPct: 20,
			PremiumBudgetActPct:   35,
			ExtrinsicWatchPct:     7.5,
			ExtrinsicActPct:       12,
			HedgeBandMinPct:       30,
			HedgeBandMaxPct:       50,
			NetExposureWatchPct:   100,
			NetExposureActPct:     130,
		},
		RegimeConfirmed: RegimeThresholds{
			PremiumBudgetWatchPct: 15,
			PremiumBudgetActPct:   35,
			ExtrinsicWatchPct:     5,
			ExtrinsicActPct:       10,
			HedgeBandMinPct:       40,
			HedgeBandMaxPct:       70,
			NetExposureWatchPct:   75,
			NetExposureActPct:     100,
		},
		RegimeStageMaxAgeMinutes: 240,
		OverhedgeMultiple:        2,
		ExitWatchLossPct:         40,
		ExitActLossPct:           60,
		FXExposureWatchPct:       60,
		// Rule 19 margin headroom: owner decision of 2026-09-30 (amendment 18).
		MarginHeadroomWatchPct: 30,
		MarginHeadroomActPct:   15,
		HedgeSymbols:           []string{"SPY", "SPX", "SPXW", "QQQ", "IWM"},
		GreeksGapFloorPctNLV:   1,
		EarningsStaleDays:      10,
	}
}

// SetForBucket returns the threshold set for a regime bucket; unrecognized
// buckets fall to the early-warning set (middle, disclosed by the caller),
// never silently to calm.
func (p RulebookPolicy) SetForBucket(bucket string) RegimeThresholds {
	switch bucket {
	case RegimeBucketCalm:
		return p.RegimeCalm
	case RegimeBucketConfirmed:
		return p.RegimeConfirmed
	default:
		return p.RegimeEarlyWarning
	}
}

// regimeSetBucket names the set SetForBucket returns for a bucket: an
// unrecognized bucket reads the early-warning set.
func regimeSetBucket(bucket string) string {
	switch bucket {
	case RegimeBucketCalm, RegimeBucketConfirmed:
		return bucket
	default:
		return RegimeBucketEarlyWarning
	}
}

// RegimeSetWords renders a regime set's bucket for evidence prose.
func RegimeSetWords(bucket string) string {
	switch bucket {
	case RegimeBucketCalm:
		return "calm"
	case RegimeBucketConfirmed:
		return "confirmed-stress"
	default:
		return "early-warning"
	}
}

// PremiumBudgetInForce returns rule 3's watch and act levels for a latched
// regime stage exactly as rule 3 applies them, with the set's name for prose:
// a never-seen stage reads the calm set, a fresh stage its own set, and a
// carried stage the lower of the carried and calm levels. On a rising measure
// the lower level of the two sets is the worse-of verdict rule 3 keeps, so a
// stale stage can hold or tighten the budget but never relax it.
func (p RulebookPolicy) PremiumBudgetInForce(stage string, carried bool) (watch, act float64, set string) {
	calm := p.RegimeCalm
	if stage == "" {
		return calm.PremiumBudgetWatchPct, calm.PremiumBudgetActPct, RegimeSetWords(RegimeBucketCalm)
	}
	held := p.SetForBucket(stage)
	name := RegimeSetWords(regimeSetBucket(stage))
	if !carried {
		return held.PremiumBudgetWatchPct, held.PremiumBudgetActPct, name
	}
	return min(held.PremiumBudgetWatchPct, calm.PremiumBudgetWatchPct), min(held.PremiumBudgetActPct, calm.PremiumBudgetActPct),
		name + " (carried; the lower of it and calm)"
}

// Normalize uppercases and sorts the hedge list so fingerprints are stable
// regardless of TOML ordering.
func (p *RulebookPolicy) Normalize() {
	for i, s := range p.HedgeSymbols {
		p.HedgeSymbols[i] = strings.ToUpper(strings.TrimSpace(s))
	}
	sort.Strings(p.HedgeSymbols)
	if p.Modes == nil {
		p.Modes = map[string]string{}
	}
	p.IssuerGroups = normalizeSymbolGroups(p.IssuerGroups)
	p.Clusters = normalizeSymbolGroups(p.Clusters)
}

// normalizeSymbolGroups trims group names, upper-cases and sorts members, and
// drops blank members, so a group's identity never depends on TOML spelling.
// It returns a new map; a nil input becomes an empty map.
func normalizeSymbolGroups(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for name, members := range in {
		name = strings.TrimSpace(name)
		var clean []string
		for _, m := range members {
			if m = strings.ToUpper(strings.TrimSpace(m)); m != "" && !slices.Contains(clean, m) {
				clean = append(clean, m)
			}
		}
		sort.Strings(clean)
		out[name] = append(out[name], clean...)
	}
	return out
}

// IssuerOf returns the issuer a held symbol belongs to: its issuer group's
// name, or the symbol itself when no group lists it.
func (p RulebookPolicy) IssuerOf(symbol string) string {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	for name, members := range p.IssuerGroups {
		if slices.Contains(members, symbol) {
			return name
		}
	}
	return symbol
}

// ModeFor returns one rule's notification mode. Missing entries retain the
// historical alert behavior for compatibility with older policy fixtures.
func (p RulebookPolicy) ModeFor(id string) string {
	switch p.Modes[id] {
	case RuleModeOff, RuleModeTrack, RuleModeAlert:
		return p.Modes[id]
	default:
		return RuleModeAlert
	}
}

// FingerprintKey hashes the full policy so every result discloses exactly
// which thresholds produced it (mirrors risk.Policy.FingerprintKey). Every
// field must appear here: a threshold outside the fingerprint is a silent
// policy change.
func (p RulebookPolicy) FingerprintKey() string {
	q := p
	q.HedgeSymbols = slices.Clone(p.HedgeSymbols)
	q.Normalize()
	projection := struct {
		ID                       string              `json:"id"`
		Version                  int                 `json:"version"`
		Modes                    map[string]string   `json:"modes"`
		SingleNameWatchPct       float64             `json:"single_name_watch_pct"`
		SingleNameActPct         float64             `json:"single_name_act_pct"`
		OptionLineWatchPct       float64             `json:"option_line_watch_pct"`
		OptionLineActPct         float64             `json:"option_line_act_pct"`
		OptionNameActPct         float64             `json:"option_name_act_pct"`
		HedgeLineWatchPct        float64             `json:"hedge_line_watch_pct"`
		HedgeLineActPct          float64             `json:"hedge_line_act_pct"`
		RunwayWatchDTE           int                 `json:"runway_watch_dte"`
		RunwayActDTE             int                 `json:"runway_act_dte"`
		RunwayITMDeltaFloor      float64             `json:"runway_itm_delta_floor"`
		ShortPutActLinePctNLV    float64             `json:"short_put_act_line_pct_nlv"`
		ShortPutActNamePctNLV    float64             `json:"short_put_act_name_pct_nlv"`
		EarningsFreezeSessions   int                 `json:"earnings_freeze_sessions"`
		RedOnGreenNameDropPct    float64             `json:"red_on_green_name_drop_pct"`
		RedOnGreenSPYUpPct       float64             `json:"red_on_green_spy_up_pct"`
		WinnerTrimDayUpPct       float64             `json:"winner_trim_day_up_pct"`
		WinnerTrimMinExpoPct     float64             `json:"winner_trim_min_exposure_pct"`
		RegimeCalm               RegimeThresholds    `json:"regime_calm"`
		RegimeEarlyWarning       RegimeThresholds    `json:"regime_early_warning"`
		RegimeConfirmed          RegimeThresholds    `json:"regime_confirmed"`
		RegimeStageMaxAgeMinutes int                 `json:"regime_stage_max_age_minutes"`
		OverhedgeMultiple        float64             `json:"overhedge_multiple"`
		ExitWatchLossPct         float64             `json:"exit_watch_loss_pct"`
		ExitActLossPct           float64             `json:"exit_act_loss_pct"`
		FXExposureWatchPct       float64             `json:"fx_exposure_watch_pct"`
		MarginHeadroomWatchPct   float64             `json:"margin_headroom_watch_pct"`
		MarginHeadroomActPct     float64             `json:"margin_headroom_act_pct"`
		HedgeSymbols             []string            `json:"hedge_symbols"`
		GreeksGapFloorPctNLV     float64             `json:"greeks_gap_floor_pct_nlv"`
		EarningsStaleDays        int                 `json:"earnings_stale_days"`
		TakeoverGapPct           float64             `json:"takeover_gap_pct"`
		HedgeMinDays             int                 `json:"hedge_min_days"`
		ExitParticipationPct     float64             `json:"exit_participation_pct"`
		IlliquidDaysToExit       float64             `json:"illiquid_days_to_exit"`
		IlliquidWatchPct         float64             `json:"illiquid_watch_pct"`
		IlliquidActPct           float64             `json:"illiquid_act_pct"`
		DeltaSwingWatchPct       float64             `json:"delta_swing_watch_pct"`
		ClusterDropPct           float64             `json:"cluster_drop_pct"`
		ClusterWatchPct          float64             `json:"cluster_watch_pct"`
		BudgetWatchPct           float64             `json:"budget_watch_pct"`
		IssuerGroups             map[string][]string `json:"issuer_groups"`
		Clusters                 map[string][]string `json:"clusters"`
	}{
		ID:                       q.ID,
		Version:                  q.Version,
		Modes:                    q.Modes,
		SingleNameWatchPct:       q.SingleNameWatchPct,
		SingleNameActPct:         q.SingleNameActPct,
		OptionLineWatchPct:       q.OptionLineWatchPct,
		OptionLineActPct:         q.OptionLineActPct,
		OptionNameActPct:         q.OptionNameActPct,
		HedgeLineWatchPct:        q.HedgeLineWatchPct,
		HedgeLineActPct:          q.HedgeLineActPct,
		RunwayWatchDTE:           q.RunwayWatchDTE,
		RunwayActDTE:             q.RunwayActDTE,
		RunwayITMDeltaFloor:      q.RunwayITMDeltaFloor,
		ShortPutActLinePctNLV:    q.ShortPutActLinePctNLV,
		ShortPutActNamePctNLV:    q.ShortPutActNamePctNLV,
		EarningsFreezeSessions:   q.EarningsFreezeSessions,
		RedOnGreenNameDropPct:    q.RedOnGreenNameDropPct,
		RedOnGreenSPYUpPct:       q.RedOnGreenSPYUpPct,
		WinnerTrimDayUpPct:       q.WinnerTrimDayUpPct,
		WinnerTrimMinExpoPct:     q.WinnerTrimMinExpoPct,
		RegimeCalm:               q.RegimeCalm,
		RegimeEarlyWarning:       q.RegimeEarlyWarning,
		RegimeConfirmed:          q.RegimeConfirmed,
		RegimeStageMaxAgeMinutes: q.RegimeStageMaxAgeMinutes,
		OverhedgeMultiple:        q.OverhedgeMultiple,
		ExitWatchLossPct:         q.ExitWatchLossPct,
		ExitActLossPct:           q.ExitActLossPct,
		FXExposureWatchPct:       q.FXExposureWatchPct,
		MarginHeadroomWatchPct:   q.MarginHeadroomWatchPct,
		MarginHeadroomActPct:     q.MarginHeadroomActPct,
		HedgeSymbols:             q.HedgeSymbols,
		GreeksGapFloorPctNLV:     q.GreeksGapFloorPctNLV,
		EarningsStaleDays:        q.EarningsStaleDays,
		TakeoverGapPct:           q.TakeoverGapPct,
		HedgeMinDays:             q.HedgeMinDays,
		ExitParticipationPct:     q.ExitParticipationPct,
		IlliquidDaysToExit:       q.IlliquidDaysToExit,
		IlliquidWatchPct:         q.IlliquidWatchPct,
		IlliquidActPct:           q.IlliquidActPct,
		DeltaSwingWatchPct:       q.DeltaSwingWatchPct,
		ClusterDropPct:           q.ClusterDropPct,
		ClusterWatchPct:          q.ClusterWatchPct,
		BudgetWatchPct:           q.BudgetWatchPct,
		IssuerGroups:             q.IssuerGroups,
		Clusters:                 q.Clusters,
	}
	raw, _ := json.Marshal(projection)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// IsHedgeSymbol reports whether sym is on the policy hedge list.
func (p RulebookPolicy) IsHedgeSymbol(sym string) bool {
	sym = strings.ToUpper(strings.TrimSpace(sym))
	return slices.Contains(p.HedgeSymbols, sym)
}

// Validate rejects a policy the Rulebook cannot evaluate faithfully: a
// missing identity, a non-finite or out-of-range threshold, a watch level
// above its act level, or a mode outside the closed set. It never repairs a
// value; the caller keeps the policy it already had.
func (p RulebookPolicy) Validate() error {
	if p.Kind != "" && p.Kind != RulebookPolicyKind && p.Kind != "ibkr.rulebook_policy" {
		return fmt.Errorf("kind must be %q", RulebookPolicyKind)
	}
	if p.SchemaVersion != 0 && p.SchemaVersion != 1 {
		return fmt.Errorf("schema_version must be 1")
	}
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("policy_id must not be empty")
	}
	if p.Version < 1 {
		return fmt.Errorf("policy_version must be at least 1")
	}
	for id, mode := range p.Modes {
		if !slices.Contains(RuleIDs(), id) {
			return fmt.Errorf("modes.%s is not a Rulebook rule (known: %s)", id, strings.Join(RuleIDs(), ", "))
		}
		switch mode {
		case RuleModeOff, RuleModeTrack, RuleModeAlert:
		default:
			return fmt.Errorf("modes.%s must be off, track or alert", id)
		}
	}
	type bounded struct {
		key      string
		value    float64
		min, max float64
	}
	checks := []bounded{
		{"single_name_watch_pct", p.SingleNameWatchPct, 0, 1000},
		{"single_name_act_pct", p.SingleNameActPct, 0, 1000},
		{"option_line_watch_pct", p.OptionLineWatchPct, 0, 100},
		{"option_line_act_pct", p.OptionLineActPct, 0, 100},
		{"hedge_line_watch_pct", p.HedgeLineWatchPct, 0, 100},
		{"hedge_line_act_pct", p.HedgeLineActPct, 0, 100},
		{"runway_itm_delta_floor", p.RunwayITMDeltaFloor, 0, 1},
		{"short_put_act_line_pct_nlv", p.ShortPutActLinePctNLV, 0, 1000},
		{"short_put_act_name_pct_nlv", p.ShortPutActNamePctNLV, 0, 1000},
		{"red_on_green_name_drop_pct", p.RedOnGreenNameDropPct, -100, 0},
		{"red_on_green_spy_up_pct", p.RedOnGreenSPYUpPct, 0, 100},
		{"winner_trim_day_up_pct", p.WinnerTrimDayUpPct, 0, 100},
		{"winner_trim_min_exposure_pct", p.WinnerTrimMinExpoPct, 0, 1000},
		{"exit_watch_loss_pct", p.ExitWatchLossPct, 0, 100},
		{"exit_act_loss_pct", p.ExitActLossPct, 0, 100},
		{"fx_exposure_watch_pct", p.FXExposureWatchPct, 0, 1000},
		{"margin_headroom_watch_pct", p.MarginHeadroomWatchPct, 0, 100},
		{"margin_headroom_act_pct", p.MarginHeadroomActPct, 0, 100},
		{"overhedge_multiple", p.OverhedgeMultiple, 1, 10},
		{"greeks_gap_floor_pct_nlv", p.GreeksGapFloorPctNLV, 0, 100},
		{"illiquid_watch_pct", p.IlliquidWatchPct, 0, 1000},
		{"illiquid_act_pct", p.IlliquidActPct, 0, 1000},
		{"delta_swing_watch_pct", p.DeltaSwingWatchPct, 0, 1000},
		{"cluster_watch_pct", p.ClusterWatchPct, 0, 1000},
		{"budget_watch_pct", p.BudgetWatchPct, 0, 10000},
		{"option_name_act_pct", p.OptionNameActPct, 0, 1000},
	}
	for _, set := range []struct {
		name string
		t    RegimeThresholds
	}{{"regime_calm", p.RegimeCalm}, {"regime_early_warning", p.RegimeEarlyWarning}, {"regime_confirmed", p.RegimeConfirmed}} {
		checks = append(checks,
			bounded{set.name + ".premium_budget_watch_pct", set.t.PremiumBudgetWatchPct, 0, 1000},
			bounded{set.name + ".premium_budget_act_pct", set.t.PremiumBudgetActPct, 0, 1000},
			bounded{set.name + ".extrinsic_watch_pct", set.t.ExtrinsicWatchPct, 0, 100},
			bounded{set.name + ".extrinsic_act_pct", set.t.ExtrinsicActPct, 0, 100},
			bounded{set.name + ".hedge_band_min_pct", set.t.HedgeBandMinPct, 0, 1000},
			bounded{set.name + ".hedge_band_max_pct", set.t.HedgeBandMaxPct, 0, 1000},
			bounded{set.name + ".net_exposure_watch_pct", set.t.NetExposureWatchPct, 0, 10000},
			bounded{set.name + ".net_exposure_act_pct", set.t.NetExposureActPct, 0, 10000},
		)
	}
	for _, c := range checks {
		if math.IsNaN(c.value) || math.IsInf(c.value, 0) || c.value < c.min || c.value > c.max {
			return fmt.Errorf("%s must be between %g and %g", c.key, c.min, c.max)
		}
	}
	for _, pair := range []struct {
		watch, act string
		w, a       float64
	}{
		{"single_name_watch_pct", "single_name_act_pct", p.SingleNameWatchPct, p.SingleNameActPct},
		{"illiquid_watch_pct", "illiquid_act_pct", p.IlliquidWatchPct, p.IlliquidActPct},
		{"option_line_watch_pct", "option_line_act_pct", p.OptionLineWatchPct, p.OptionLineActPct},
		{"hedge_line_watch_pct", "hedge_line_act_pct", p.HedgeLineWatchPct, p.HedgeLineActPct},
		{"exit_watch_loss_pct", "exit_act_loss_pct", p.ExitWatchLossPct, p.ExitActLossPct},
		{"regime_calm.premium_budget_watch_pct", "regime_calm.premium_budget_act_pct", p.RegimeCalm.PremiumBudgetWatchPct, p.RegimeCalm.PremiumBudgetActPct},
		{"regime_early_warning.premium_budget_watch_pct", "regime_early_warning.premium_budget_act_pct", p.RegimeEarlyWarning.PremiumBudgetWatchPct, p.RegimeEarlyWarning.PremiumBudgetActPct},
		{"regime_confirmed.premium_budget_watch_pct", "regime_confirmed.premium_budget_act_pct", p.RegimeConfirmed.PremiumBudgetWatchPct, p.RegimeConfirmed.PremiumBudgetActPct},
		{"regime_calm.net_exposure_watch_pct", "regime_calm.net_exposure_act_pct", p.RegimeCalm.NetExposureWatchPct, p.RegimeCalm.NetExposureActPct},
		{"regime_early_warning.net_exposure_watch_pct", "regime_early_warning.net_exposure_act_pct", p.RegimeEarlyWarning.NetExposureWatchPct, p.RegimeEarlyWarning.NetExposureActPct},
		{"regime_confirmed.net_exposure_watch_pct", "regime_confirmed.net_exposure_act_pct", p.RegimeConfirmed.NetExposureWatchPct, p.RegimeConfirmed.NetExposureActPct},
		{"regime_calm.extrinsic_watch_pct", "regime_calm.extrinsic_act_pct", p.RegimeCalm.ExtrinsicWatchPct, p.RegimeCalm.ExtrinsicActPct},
		{"regime_early_warning.extrinsic_watch_pct", "regime_early_warning.extrinsic_act_pct", p.RegimeEarlyWarning.ExtrinsicWatchPct, p.RegimeEarlyWarning.ExtrinsicActPct},
		{"regime_confirmed.extrinsic_watch_pct", "regime_confirmed.extrinsic_act_pct", p.RegimeConfirmed.ExtrinsicWatchPct, p.RegimeConfirmed.ExtrinsicActPct},
		{"regime_calm.hedge_band_min_pct", "regime_calm.hedge_band_max_pct", p.RegimeCalm.HedgeBandMinPct, p.RegimeCalm.HedgeBandMaxPct},
		{"regime_early_warning.hedge_band_min_pct", "regime_early_warning.hedge_band_max_pct", p.RegimeEarlyWarning.HedgeBandMinPct, p.RegimeEarlyWarning.HedgeBandMaxPct},
		{"regime_confirmed.hedge_band_min_pct", "regime_confirmed.hedge_band_max_pct", p.RegimeConfirmed.HedgeBandMinPct, p.RegimeConfirmed.HedgeBandMaxPct},
	} {
		if pair.w > pair.a {
			return fmt.Errorf("%s (%g) must not exceed %s (%g)", pair.watch, pair.w, pair.act, pair.a)
		}
	}
	// Rule 19 reads downward: its act level sits below its watch level.
	if p.MarginHeadroomActPct > p.MarginHeadroomWatchPct {
		return fmt.Errorf("margin_headroom_act_pct (%g) must not exceed margin_headroom_watch_pct (%g)", p.MarginHeadroomActPct, p.MarginHeadroomWatchPct)
	}
	switch {
	case p.RunwayActDTE < 0 || p.RunwayWatchDTE < p.RunwayActDTE:
		return fmt.Errorf("runway_act_dte must be at least 0 and at most runway_watch_dte")
	case p.EarningsFreezeSessions < 0:
		return fmt.Errorf("earnings_freeze_sessions must be at least 0")
	case p.RegimeStageMaxAgeMinutes < 1:
		return fmt.Errorf("regime_stage_max_age_minutes must be at least 1")
	case p.HedgeMinDays < 0 || p.HedgeMinDays > 3650:
		return fmt.Errorf("hedge_min_days must be between 0 and 3650")
	}
	// Open-interval limits: zero would size an unbounded leg at no move, let an
	// exit take no volume, or test a cluster that does not fall.
	for _, c := range []bounded{
		{"takeover_gap_pct", p.TakeoverGapPct, 0, 1000},
		{"exit_participation_pct", p.ExitParticipationPct, 0, 100},
		{"illiquid_days_to_exit", p.IlliquidDaysToExit, 0, 365},
		{"cluster_drop_pct", p.ClusterDropPct, 0, 100},
	} {
		if math.IsNaN(c.value) || math.IsInf(c.value, 0) || c.value <= c.min || c.value > c.max {
			return fmt.Errorf("%s must be above %g and at most %g", c.key, c.min, c.max)
		}
	}
	for _, sym := range p.HedgeSymbols {
		if strings.TrimSpace(sym) == "" {
			return fmt.Errorf("hedge_symbols must not contain an empty symbol")
		}
	}
	grouped := map[string]string{}
	for name, members := range p.IssuerGroups {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("issuer_groups needs a name for every group")
		}
		if len(members) == 0 {
			return fmt.Errorf("issuer_groups.%s lists no symbol", name)
		}
		for _, m := range members {
			m = strings.ToUpper(strings.TrimSpace(m))
			if m == "" {
				return fmt.Errorf("issuer_groups.%s must not contain an empty symbol", name)
			}
			if other, dup := grouped[m]; dup && other != name {
				return fmt.Errorf("%s is listed in issuer_groups.%s and issuer_groups.%s; a symbol belongs to one issuer", m, other, name)
			}
			grouped[m] = name
		}
	}
	for name, members := range p.Clusters {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("clusters needs a name for every cluster")
		}
		if len(members) == 0 {
			return fmt.Errorf("clusters.%s lists no member", name)
		}
		for _, m := range members {
			if strings.TrimSpace(m) == "" {
				return fmt.Errorf("clusters.%s must not contain an empty member", name)
			}
		}
	}
	return nil
}

// EffectiveFingerprintKey excludes the document revision and the retired
// earnings knob, while retaining every live rule and stable policy identity.
func (p RulebookPolicy) EffectiveFingerprintKey() string {
	p.Version, p.EarningsStaleDays = 0, 0
	return p.FingerprintKey()
}
