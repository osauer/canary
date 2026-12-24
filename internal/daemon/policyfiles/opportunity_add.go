// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"fmt"
	"math"
)

// opportunityAddPolicy is the Add picker's horizons and delta bands, one list
// per side, in the opportunity policy's [add] table. Canary writes useful
// defaults at startup and uses them unless the operator overrides them. The
// bands pick which listed contract Add offers; they grant no order
// authority, so they stay outside the exercise policy's identity and take
// effect at the next reload.
type opportunityAddPolicy struct {
	// Calls are the call horizons Add offers (Canary default 14, 30, 60 and 120 days). Each picks the expiry nearest `days` within `dte` and the listed call whose live delta lies in `delta`, nearest `target`.
	Calls []AddHorizon `toml:"calls" json:"calls"`
	// Puts are the protective put horizons Add offers (Canary default 30, 60, 90 and 120 days), on the same terms; put deltas are written without their sign.
	Puts []AddHorizon `toml:"puts" json:"puts"`
	// Spread is the sold strike `canary strategies spreads` proposes for a debit vertical (Canary default: delta nearest 0.5 of the bought option's, saving at least 0.25 of its premium, at least 0.5 one-sigma moves to expiry beyond the price). It picks a suggestion only.
	Spread *AddSpread `toml:"spread" json:"spread,omitempty"`
}

// AddSpread is the default sold strike of a debit vertical. Among the
// listed strikes of the bought option's expiry beyond it, those whose
// midpoint takes back at least MinSaving of the bought option's and that sit
// at least CapExpectedMoves one-sigma moves to expiry beyond the
// underlying's price qualify; of those, the one whose delta is nearest
// ShortDeltaRatio times the bought option's is proposed.
type AddSpread struct {
	ShortDeltaRatio  float64 `toml:"short_delta_ratio" json:"short_delta_ratio"`
	MinSaving        float64 `toml:"min_saving" json:"min_saving"`
	CapExpectedMoves float64 `toml:"cap_expected_moves" json:"cap_expected_moves"`
}

// DefaultAddSpread is Canary's compiled default for the sold strike,
// proposed with the open operation: half the bought option's delta, a common
// trader's cap, which on a 30% single-stock chain and on index puts near 15%
// volatility sits past half a one-sigma move and takes back about a third of
// the premium; the bounds
// keep a sold strike that saves under a quarter, or caps the gain inside
// half the move, from being proposed. A file without [add].spread uses it,
// marked canary_default; Canary never writes it into an existing file.
func DefaultAddSpread() AddSpread {
	return AddSpread{ShortDeltaRatio: 0.5, MinSaving: 0.25, CapExpectedMoves: 0.5}
}

// ValidateAddSpread refuses a sold-strike rule outside its ranges.
func ValidateAddSpread(p AddSpread) error {
	if !(p.ShortDeltaRatio > 0 && p.ShortDeltaRatio < 1) || !(p.MinSaving >= 0 && p.MinSaving < 1) || !(p.CapExpectedMoves >= 0 && p.CapExpectedMoves <= 5) {
		return fmt.Errorf("add.spread needs 0 < short_delta_ratio < 1, 0 <= min_saving < 1 and 0 <= cap_expected_moves <= 5")
	}
	return nil
}

// AddHorizon is one horizon Add offers: the expiry nearest Days within DTE and
// the contract whose delta, without its sign, lies in Delta nearest Target.
type AddHorizon struct {
	Days   int       `toml:"days" json:"days"`
	DTE    []int     `toml:"dte" json:"dte"`
	Delta  []float64 `toml:"delta" json:"delta"`
	Target float64   `toml:"target" json:"target"`
}

// addHorizonLimit is the most horizons a side may list: discovery reads them
// all at once (addHorizonSlots) and a refresh carries at most this many.
const addHorizonLimit = 4

// DefaultAddHorizons holds the bands Add used before they moved to
// policy. Calls: max 0.5 for 30 days, 0.4 for 60 and 120 days; 14 days
// keeps 0.50–0.70; floors 0.15 under each cap; target the cap, at the money
// for 14 days. Puts: the protective put recommendation, nearer the money for
// the shorter horizons.
func DefaultAddHorizons() opportunityAddPolicy {
	h := func(days, minDTE, maxDTE int, lo, hi, target float64) AddHorizon {
		return AddHorizon{Days: days, DTE: []int{minDTE, maxDTE}, Delta: []float64{lo, hi}, Target: target}
	}
	return opportunityAddPolicy{
		Calls: []AddHorizon{h(14, 8, 21, .5, .7, .5), h(30, 22, 45, .35, .5, .5), h(60, 46, 90, .25, .4, .4), h(120, 91, 150, .25, .4, .4)},
		Puts:  []AddHorizon{h(30, 22, 45, .3, .4, .35), h(60, 46, 75, .25, .35, .3), h(90, 76, 105, .2, .3, .25), h(120, 106, 150, .2, .3, .25)},
	}
}

// ValidateAddHorizons refuses a side with no horizon, too many, or one whose
// dte or delta band is malformed or overlaps the one before.
func ValidateAddHorizons(p opportunityAddPolicy) error {
	for _, side := range []struct {
		name     string
		horizons []AddHorizon
	}{{"calls", p.Calls}, {"puts", p.Puts}} {
		if len(side.horizons) == 0 || len(side.horizons) > addHorizonLimit {
			return fmt.Errorf("add.%s must list one to %d horizons", side.name, addHorizonLimit)
		}
		lastMax := 0
		for i, h := range side.horizons {
			at := fmt.Sprintf("add.%s[%d]", side.name, i)
			if len(h.DTE) != 2 || len(h.Delta) != 2 {
				return fmt.Errorf("%s needs dte = [min, max] and delta = [min, max]", at)
			}
			// Add never offers an expiry inside a week (addCallMarket).
			if h.DTE[0] < 8 || h.DTE[0] > h.DTE[1] || h.DTE[1] > 400 || h.DTE[0] <= lastMax {
				return fmt.Errorf("%s dte must lie within 8 to 400 days, ascending, after the previous horizon's", at)
			}
			if h.Days < h.DTE[0] || h.Days > h.DTE[1] {
				return fmt.Errorf("%s days must lie within its dte", at)
			}
			lo, hi := h.Delta[0], h.Delta[1]
			if !(lo > 0) || !(hi < 1) || lo > hi || h.Target < lo || h.Target > hi || math.IsNaN(h.Target) {
				return fmt.Errorf("%s needs 0 < delta min <= target <= delta max < 1", at)
			}
			lastMax = h.DTE[1]
		}
	}
	return nil
}

// addHorizonsText writes one side's list as the policy file carries it.
func addHorizonsText(key string, horizons []AddHorizon) []string {
	lines := []string{key + " = ["}
	for _, h := range horizons {
		lines = append(lines, fmt.Sprintf("  { days = %d, dte = [%d, %d], delta = [%s, %s], target = %s },",
			h.Days, h.DTE[0], h.DTE[1], addDeltaText(h.Delta[0]), addDeltaText(h.Delta[1]), addDeltaText(h.Target)))
	}
	return append(lines, "]")
}

func addDeltaText(v float64) string { return fmt.Sprintf("%.2f", v) }

// addPolicyTableLines is the [add] table a policy file without one receives.
func addPolicyTableLines(release string) []string {
	p := DefaultAddHorizons()
	lines := []string{
		"[add]",
		"# The contracts Add offers, written by Canary " + release + " with its defaults.",
		"# For each horizon, Add takes the listed expiry nearest `days` within `dte`",
		"# and the contract whose live delta lies within `delta`, nearest `target`.",
		"# Put deltas are written without their sign. These pick suggestions only;",
		"# every order still passes the gates. Edits apply at the next reload.",
	}
	lines = append(lines, addHorizonsText("calls", p.Calls)...)
	lines = append(lines, addHorizonsText("puts", p.Puts)...)
	return append(lines, addSpreadText(DefaultAddSpread())...)
}

// addSpreadText writes the sold-strike rule as the policy file carries it.
func addSpreadText(p AddSpread) []string {
	return []string{
		"# A debit vertical's proposed sold strike: delta nearest short_delta_ratio",
		"# of the bought option's, among strikes saving at least min_saving of its",
		"# premium and at least cap_expected_moves one-sigma moves beyond the price.",
		fmt.Sprintf("spread = { short_delta_ratio = %s, min_saving = %s, cap_expected_moves = %s }", addDeltaText(p.ShortDeltaRatio), addDeltaText(p.MinSaving), addDeltaText(p.CapExpectedMoves)),
	}
}
