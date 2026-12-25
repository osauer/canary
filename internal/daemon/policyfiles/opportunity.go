// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/rpc"
)

// OpportunityKind is the kind an opportunity policy file declares.
const OpportunityKind = "canary.opportunity_policy"

// Opportunity is the opportunity policy file: option-exercise detection and
// the contracts Add offers.
type Opportunity struct {
	diagnostics []rpc.PolicyDiagnostic
	// Kind checks the file type: canary.opportunity_policy or the legacy ibkr.opportunity_policy alias. It grants no trading permission.
	Kind string `toml:"kind" json:"kind"`
	// SchemaVersion selects the file format. Schema 1 preserves historical omission defaults; schema 2 requires every real setting of an enabled detector.
	SchemaVersion int `toml:"schema_version" json:"schema_version"`
	// PolicyID is the required identity string for this policy (embedded default "opportunity-option-exercise-mvp").
	PolicyID string `toml:"policy_id" json:"policy_id"`
	// PolicyVersion records the owner revision; raise it for material edits. Names, comments and revision-only bumps do not change live action identity.
	PolicyVersion int `toml:"policy_version" json:"policy_version"`
	// Profile is a legacy display label only; it selects no preset and has no operational effect. New files omit it.
	Profile string `toml:"profile" json:"profile"`

	Authority opportunityPolicyAuthority `toml:"authority" json:"authority"`
	Buckets   opportunityPolicyBuckets   `toml:"buckets" json:"buckets"`
	// Add sets the horizons and delta bands of the options Add offers: `calls` and `puts`, each a list of `{ days, dte = [min, max], delta = [min, max], target }`, put deltas without their sign. Canary writes its defaults where the file has none. Edits apply at the next reload without a higher policy_version; the table grants no order authority and never pauses option exercise.
	Add AddPolicy `toml:"add" json:"add"`
}

// Diagnostics says what reading the file ignored, filled in or fell back on.
func (p Opportunity) Diagnostics() []rpc.PolicyDiagnostic { return p.diagnostics }

type opportunityPolicyAuthority struct {
	// ExerciseReduceOnly is retired and ignored. Code always requires exercise to close or reduce the underlying position; this field cannot widen that scope.
	ExerciseReduceOnly bool `toml:"exercise_reduce_only" json:"exercise_reduce_only"`
	// AutoSubmit is unsupported and must be false. Every exercise requires explicit confirmation through the existing gated order path. New files omit this key.
	AutoSubmit bool `toml:"auto_submit" json:"auto_submit"`
}

type opportunityPolicyBuckets struct {
	OptionExercise opportunityOptionExercisePolicy `toml:"option_exercise" json:"option_exercise"`
}

type opportunityOptionExercisePolicy struct {
	// Enabled runs the option-exercise detector (Canary default true). Detection produces candidates, never automatic submission. Set false to disable this detector.
	Enabled bool `toml:"enabled" json:"enabled"`
	// MinTotalGain is the minimum gross gain for the full candidate quantity in the contract currency (Canary default 25). Gain is intrinsic value minus option bid value, before fees, slippage and funding. Both gain thresholds must be met, including equality.
	MinTotalGain float64 `toml:"min_total_gain" json:"min_total_gain"`
	// MinGainPctIntrinsic is the minimum gross gain as a percentage of intrinsic value (Canary default 0.5). It must be met together with min_total_gain.
	MinGainPctIntrinsic float64 `toml:"min_gain_pct_intrinsic" json:"min_gain_pct_intrinsic"`
	// RequireRTH blocks exercise eligibility outside the US regular trading session when true (Canary default true). A blocked candidate may remain visible.
	RequireRTH bool `toml:"require_rth" json:"require_rth"`
	// MaxQuoteAge is the maximum age of option quote evidence and a dated underlying quote, written as a positive duration (Canary default 30s). Missing or stale option evidence blocks eligibility; an undated underlying quote has no age check. This key does not prove executable liquidity.
	MaxQuoteAge string `toml:"max_quote_age" json:"max_quote_age"`
	// AllowNoOptionBid is retired and ignored. An absent or negative option bid prevents a candidate; a zero bid is accepted. New files omit this key.
	AllowNoOptionBid bool `toml:"allow_no_option_bid" json:"allow_no_option_bid"`
	// RequireAmericanStyle requires the current USD stock/ETF heuristic when true (Canary default true). This is not verified contract-style evidence; failing the heuristic blocks eligibility.
	RequireAmericanStyle bool `toml:"require_american_style" json:"require_american_style"`
}

// OpportunityRead is one read of the owner's opportunity policy file: the
// policy, where it came from, and PolicyReviewUnreviewed while the file is
// Canary's template.
type OpportunityRead struct {
	Policy Opportunity
	Source string
	Review string
}

// LoadOpportunity reads the owner's opportunity policy file. An absent file
// is Canary's default, not an error.
func LoadOpportunity(path string) (OpportunityRead, error) {
	if strings.TrimSpace(path) == "" {
		p := DefaultOpportunity()
		return OpportunityRead{Policy: p, Source: "embedded-default"}, validateOpportunity(p)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p := DefaultOpportunity()
			return OpportunityRead{Policy: p, Source: "embedded-default"}, validateOpportunity(p)
		}
		return OpportunityRead{Source: "file"}, fmt.Errorf("read opportunity policy %s: %w", path, err)
	}
	p, err := ParseOpportunity(data)
	if err != nil {
		return OpportunityRead{Source: "file"}, fmt.Errorf("opportunity policy %s: %w", path, err)
	}
	return OpportunityRead{Policy: p, Source: "file", Review: FileReview(data)}, nil
}

// ParseOpportunity decodes and validates an opportunity policy file,
// refusing unknown keys.
func ParseOpportunity(data []byte) (Opportunity, error) {
	var p Opportunity
	md, err := toml.Decode(string(data), &p)
	if err != nil {
		return Opportunity{}, fmt.Errorf("parse: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Opportunity{}, fmt.Errorf("unknown opportunity policy key(s): %s", strings.Join(keys, ", "))
	}
	if err := opportunityPolicyPresence(&p, md); err != nil {
		return Opportunity{}, err
	}
	applyOpportunityPolicyDefaults(&p, &md)
	if err := validateOpportunity(p); err != nil {
		return Opportunity{}, err
	}
	return p, nil
}

// DefaultOpportunity is Canary's opportunity policy, in force until a file is
// read.
func DefaultOpportunity() Opportunity {
	return Opportunity{
		Kind:          OpportunityKind,
		SchemaVersion: 2,
		PolicyID:      "opportunity-option-exercise-mvp",
		PolicyVersion: 1,
		Profile:       "conservative-exercise-mvp",
		Authority: opportunityPolicyAuthority{
			ExerciseReduceOnly: false,
			AutoSubmit:         false,
		},
		Buckets: opportunityPolicyBuckets{
			OptionExercise: opportunityOptionExercisePolicy{
				Enabled:              true,
				MinTotalGain:         25.0,
				MinGainPctIntrinsic:  0.5,
				RequireRTH:           true,
				MaxQuoteAge:          "30s",
				AllowNoOptionBid:     false,
				RequireAmericanStyle: true,
			},
		},
		Add: DefaultAddHorizons(),
	}
}

func applyOpportunityPolicyDefaults(p *Opportunity, md *toml.MetaData) {
	if p == nil {
		return
	}
	if p.Kind == "" {
		p.Kind = OpportunityKind
	}
	if p.SchemaVersion == 0 {
		p.SchemaVersion = 1
	}
	if p.Profile == "" {
		p.Profile = p.PolicyID
	}
	// A side the file does not list uses Canary's; one it lists but cannot
	// use is reported and Add keeps Canary's (addSide), so a band edit never
	// pauses exercise.
	addDefaults := DefaultAddHorizons()
	if md == nil || !md.IsDefined("add", "calls") {
		p.Add.Calls = addDefaults.Calls
	}
	if md == nil || !md.IsDefined("add", "puts") {
		p.Add.Puts = addDefaults.Puts
	}
	if err := ValidateAddHorizons(p.Add); err != nil {
		p.diagnostics = append(p.diagnostics, rpc.PolicyDiagnostic{Key: "add", Feature: "add", Message: err.Error() + "; Add uses Canary's defaults until this is fixed"})
	}
	if p.Add.Spread != nil {
		if err := ValidateAddSpread(*p.Add.Spread); err != nil {
			p.diagnostics = append(p.diagnostics, rpc.PolicyDiagnostic{Key: "add.spread", Feature: "add", Message: err.Error() + "; spreads use Canary's default sold strike until this is fixed"})
		}
	}
	if p.SchemaVersion == 2 {
		return
	}
	defaults := DefaultOpportunity()
	if md != nil && !md.IsDefined("buckets", "option_exercise") {
		p.Buckets.OptionExercise = defaults.Buckets.OptionExercise
	}
	if p.Buckets.OptionExercise.MaxQuoteAge == "" {
		p.Buckets.OptionExercise.MaxQuoteAge = defaults.Buckets.OptionExercise.MaxQuoteAge
	}
}

// validateOpportunity refuses a policy whose keys are out of range or grant
// what no code supports.
func validateOpportunity(p Opportunity) error {
	if p.Kind != OpportunityKind && p.Kind != "ibkr.opportunity_policy" {
		return fmt.Errorf("opportunity policy kind %q is invalid", p.Kind)
	}
	if p.SchemaVersion != 1 && p.SchemaVersion != 2 {
		return fmt.Errorf("opportunity policy schema_version %d is unsupported", p.SchemaVersion)
	}
	if strings.TrimSpace(p.PolicyID) == "" {
		return fmt.Errorf("opportunity policy policy_id is required")
	}
	if p.PolicyVersion <= 0 {
		return fmt.Errorf("opportunity policy policy_version must be positive")
	}
	if p.Authority.AutoSubmit {
		return fmt.Errorf("opportunity policy authority.auto_submit is unsupported; every exercise needs explicit confirmation")
	}
	if math.IsNaN(p.Buckets.OptionExercise.MinTotalGain) || math.IsInf(p.Buckets.OptionExercise.MinTotalGain, 0) || math.IsNaN(p.Buckets.OptionExercise.MinGainPctIntrinsic) || math.IsInf(p.Buckets.OptionExercise.MinGainPctIntrinsic, 0) {
		return fmt.Errorf("buckets.option_exercise gain thresholds must be finite")
	}
	if p.Buckets.OptionExercise.Enabled {
		if p.Buckets.OptionExercise.MinTotalGain < 0 {
			return fmt.Errorf("option_exercise.min_total_gain must be non-negative")
		}
		if p.Buckets.OptionExercise.MinGainPctIntrinsic < 0 {
			return fmt.Errorf("option_exercise.min_gain_pct_intrinsic must be non-negative")
		}
		if _, err := p.Buckets.OptionExercise.MaxQuoteAgeDuration(); err != nil {
			return err
		}
	}
	return nil
}

// MaxQuoteAgeDuration is max_quote_age as a duration; validateOpportunity has
// already refused one that does not parse.
func (p opportunityOptionExercisePolicy) MaxQuoteAgeDuration() (time.Duration, error) {
	raw := strings.TrimSpace(p.MaxQuoteAge)
	if raw == "" {
		raw = DefaultOpportunity().Buckets.OptionExercise.MaxQuoteAge
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("option_exercise.max_quote_age %q is invalid: %w", p.MaxQuoteAge, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("option_exercise.max_quote_age must be positive")
	}
	return d, nil
}

// OpportunityFingerprint identifies the whole policy, names and versions
// included.
func OpportunityFingerprint(p Opportunity) rpc.Fingerprint {
	normalized := struct {
		Kind          string                     `json:"kind"`
		SchemaVersion int                        `json:"schema_version"`
		PolicyID      string                     `json:"policy_id"`
		PolicyVersion int                        `json:"policy_version"`
		Profile       string                     `json:"profile"`
		Authority     opportunityPolicyAuthority `json:"authority"`
		Buckets       opportunityPolicyBuckets   `json:"buckets"`
	}{
		Kind:          strings.TrimSpace(p.Kind),
		SchemaVersion: p.SchemaVersion,
		PolicyID:      strings.TrimSpace(p.PolicyID),
		PolicyVersion: p.PolicyVersion,
		Profile:       strings.TrimSpace(p.Profile),
		Authority:     p.Authority,
		Buckets:       p.Buckets,
	}
	raw, _ := json.Marshal(normalized)
	sum := sha256.Sum256(raw)
	return rpc.Fingerprint{Version: rpc.OpportunityPolicyFingerprintVersion, Key: "sha256:" + hex.EncodeToString(sum[:])}
}
