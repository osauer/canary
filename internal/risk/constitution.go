// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// ConstitutionKind identifies the operator-authored risk constitution schema.
const ConstitutionKind = "canary.risk_policy"

// CapitalTierOK and the related constants are capital-evaluation outcomes.
// Missing observations and unapproved policy remain explicit non-OK tiers.
const (
	CapitalTierOK         = "ok"
	CapitalTierWarn       = "warn"
	CapitalTierBlock      = "block"
	CapitalTierUnknown    = "unknown"
	CapitalTierUnapproved = "unapproved"
)

// EnforcementHard marks a pre-trade gate: the order limits refuse an order
// preview outright, and, because an engaged brake is a block, it is the block
// tier's one enforcement class: a latched or breached block tier refuses every
// risk-adding order, and so does stale capital evidence, because the brake
// cannot be shown released. The shadow and advisory classes of phases 1–3 are
// retired; a file that still names one is refused, so a brake is never read as
// observation.
const (
	EnforcementHard     = "hard"
	EnforcementShadow   = "shadow"   // retired; refused by validation
	EnforcementAdvisory = "advisory" // retired; refused by validation
)

// DrawdownReleaseManual and DrawdownReleaseAutomatic are the values of
// drawdown.release; empty means manual.
const (
	DrawdownReleaseManual    = "manual"
	DrawdownReleaseAutomatic = "automatic"
)

// Constitution is the typed operator-authored capital policy. Material limits
// are pointers: nil means unapproved, and validation never backfills them.
type Constitution struct {
	Kind          string `toml:"kind" json:"kind"`
	SchemaVersion int    `toml:"schema_version" json:"schema_version"`
	PolicyID      string `toml:"policy_id" json:"policy_id"`
	PolicyVersion int    `toml:"policy_version" json:"policy_version"`

	Capital   ConstitutionCapital   `toml:"capital" json:"capital"`
	Drawdown  ConstitutionDrawdown  `toml:"drawdown" json:"drawdown"`
	Override  ConstitutionOverride  `toml:"override" json:"override"`
	Recon     ConstitutionRecon     `toml:"recon" json:"recon"`
	Cadence   ConstitutionCadence   `toml:"cadence" json:"cadence"`
	Inventory ConstitutionInventory `toml:"inventory" json:"inventory"`
	// PositionAdd is optional: only owner-supplied stock allocation limits opt
	// long stock increases into the Add admission contract. No defaults apply.
	PositionAdd *StockAddPolicy `toml:"position_add" json:"position_add,omitempty"`
	// PortfolioPlan supplies advisory targets only; it grants no order authority.
	PortfolioPlan *PortfolioPlanPolicy `toml:"portfolio_plan" json:"portfolio_plan,omitempty"`
	// OrderLimits holds the per-order gates. A pointer, so a policy without
	// the table keeps its fingerprint; absent means every order preview is
	// refused.
	OrderLimits *ConstitutionOrderLimits `toml:"order_limits" json:"order_limits,omitempty"`
	// DeskDevice pins the owner's device credential Desk enrolled, so Canary
	// verifies a Desk save's device confirmation itself before it changes
	// [order_limits] (daemon cash_policy_device.go). The owner writes it once,
	// by hand, from the key Desk shows; it is the trust anchor, so it is in
	// the fingerprint and a change to it is a revision. A pointer: absent
	// keeps every existing fingerprint.
	DeskDevice *ConstitutionDeskDevice `toml:"desk_device" json:"desk_device,omitempty"`
	// Mandate is the owner's maximum loss and volatility budget on the risk
	// base (mandate.go). A pointer: absent keeps every existing fingerprint
	// and the mandate gate is inactive.
	Mandate *ConstitutionMandate `toml:"mandate" json:"mandate,omitempty"`
}

// ConstitutionDeskDevice is the [desk_device] table: the public key of the
// credential Desk enrolled for the owner, one per credential class, each as
// "<credential id>:<base64url of the uncompressed 65-byte P-256 point>".
// Companion is the paired macOS companion's Secure Enclave key, whose id is
// the first 16 bytes of the point's SHA-256 in unpadded base64url, as Desk
// derives it (execution_companion.go companionKeyID); Passkey is the owner's
// passkey, under WebAuthn's credential id (base64url). A line that does not
// parse never refuses the constitution: the loader keeps the policy, and
// policy.cash.get and apply report the line as unverifiable instead.
type ConstitutionDeskDevice struct {
	Companion string `toml:"companion" json:"companion,omitempty"`
	Passkey   string `toml:"passkey" json:"passkey,omitempty"`
}

// DeskDeviceKey is one pinned credential: its class, its id and its key.
type DeskDeviceKey struct {
	Class string
	ID    string
	Key   *ecdsa.PublicKey
}

// Credential names the key as Desk names the credential that confirmed a
// save: companion:<key id> or passkey:<credential id>.
func (k DeskDeviceKey) Credential() string { return k.Class + ":" + k.ID }

// Keys parses every pinned credential; a nil table has none.
func (d *ConstitutionDeskDevice) Keys() ([]DeskDeviceKey, error) {
	if d == nil {
		return nil, nil
	}
	var out []DeskDeviceKey
	for _, entry := range []struct{ class, value string }{{"companion", d.Companion}, {"passkey", d.Passkey}} {
		if strings.TrimSpace(entry.value) == "" {
			continue
		}
		k, err := ParseDeskDeviceKey(entry.class, entry.value)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// ParseDeskDeviceKey reads "<id>:<base64url point>" for one credential
// class. The id is 1 to 128 characters of base64url or hex; the point is the
// uncompressed X9.62 encoding of a P-256 public key (65 bytes, 0x04 first).
// A companion id must be the first 16 bytes of the point's SHA-256 in
// unpadded base64url, as Desk derives it, so a pasted key and id cannot
// disagree.
func ParseDeskDeviceKey(class, value string) (DeskDeviceKey, error) {
	key := "desk_device." + class
	id, point, ok := strings.Cut(strings.TrimSpace(value), ":")
	if !ok || id == "" || len(id) > 128 || strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_')
	}) {
		return DeskDeviceKey{}, fmt.Errorf("%s must be \"<credential id>:<base64url public key>\"", key)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(point, "="))
	if err != nil || len(raw) != 65 || raw[0] != 4 {
		return DeskDeviceKey{}, fmt.Errorf("%s must carry the uncompressed 65-byte P-256 point in base64url", key)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return DeskDeviceKey{}, fmt.Errorf("%s is not a point on P-256", key)
	}
	if class == "companion" {
		sum := sha256.Sum256(raw)
		if id != base64.RawURLEncoding.EncodeToString(sum[:16]) {
			return DeskDeviceKey{}, fmt.Errorf("%s: the key id is not the one Desk derives from this key (the first 16 bytes of its SHA-256, in base64url)", key)
		}
	}
	return DeskDeviceKey{Class: class, ID: id, Key: pub}, nil
}

// ConstitutionCapital anchors the capital authority: an internal protected
// equity floor and a declared (human-authorized) risk capital, both in the
// account base currency. Effective risk capital =
// min(declared_risk_capital, equity − protected_floor); nothing —
// deposits, profits, live events — raises the declared number without a
// fingerprinted policy revision.
type ConstitutionCapital struct {
	BaseCurrency        string   `toml:"base_currency" json:"base_currency"`
	ProtectedFloor      *float64 `toml:"protected_floor" json:"protected_floor"`
	DeclaredRiskCapital *float64 `toml:"declared_risk_capital" json:"declared_risk_capital"`
	// MaxEquityAgeMinutes bounds trust in the last equity observation;
	// beyond it the evaluator marks the capital state stale and does not pass it.
	MaxEquityAgeMinutes *int `toml:"max_equity_age_minutes" json:"max_equity_age_minutes"`
	// MaxUnreconciledDays bounds trust in the declared capital-event ledger
	// between reconciliation evidence; expiry is reported as stale.
	MaxUnreconciledDays *int `toml:"max_unreconciled_days" json:"max_unreconciled_days"`
}

// ConstitutionDrawdown is the two-tier response ladder. Both thresholds are
// percentages of declared risk capital consumed from the cash-flow-adjusted
// equity peak. Warn is advisory and self-clearing; block latches in daemon
// state provisionally until the broker statement covering the latch day
// decides it: a statement-confirmed external flow that explains the drop
// dissolves the latch and anything else promotes it to durable. A durable
// brake clears through a human reset that rebases the peak or, with
// Release set to automatic, on fresh verified recovery below the block
// threshold.
type ConstitutionDrawdown struct {
	WarnConsumedPct  *float64 `toml:"warn_consumed_pct" json:"warn_consumed_pct"`
	BlockConsumedPct *float64 `toml:"block_consumed_pct" json:"block_consumed_pct"`
	// BlockEnforcement is hard, including when empty; shadow and advisory are rejected.
	BlockEnforcement string `toml:"block_enforcement" json:"block_enforcement"`
	// Release is manual (default when empty): a latched brake clears only
	// through canary policy reset-drawdown. automatic also clears it when
	// fresh, verified drawdown falls below the block threshold, keeping the
	// peak and loss history. Empty stays out of the fingerprint, so policies
	// written before the key existed keep their identity.
	Release string `toml:"release" json:"release,omitempty"`
}

// ConstitutionOverride caps the one-shot exception mechanism: human-only,
// single named control, reason required, hard expiry. The mechanism itself
// (origin gating, journaling) is code-owned; only the lifetime cap is
// policy.
type ConstitutionOverride struct {
	MaxDurationHours *int `toml:"max_duration_hours" json:"max_duration_hours"`
}

// ConstitutionRecon sets what counts as a reconciliation exception when
// broker statement flows are matched against the declared capital-event
// ledger (internal-docs/design/post-trade-truth.md). These are policy, not
// plumbing: they decide which differences the operator must look at.
type ConstitutionRecon struct {
	// A statement flow and a declared event match on amount when they
	// differ by at most max(amount_tolerance_pct% of the statement
	// amount, amount_tolerance_min in base currency).
	AmountTolerancePct *float64 `toml:"amount_tolerance_pct" json:"amount_tolerance_pct"`
	AmountToleranceMin *float64 `toml:"amount_tolerance_min" json:"amount_tolerance_min"`
	// DateWindowBusinessDays bounds how far apart the statement value
	// date and the declared effective date may sit (weekday count).
	DateWindowBusinessDays *int `toml:"date_window_business_days" json:"date_window_business_days"`
	// MaxReportAgeDays bounds how old the newest ingested statement may
	// be for a recon report to back a reconcile sign-off.
	MaxReportAgeDays *int `toml:"max_report_age_days" json:"max_report_age_days"`
	// MaxEquityDivergencePct bounds the absolute same-day difference between
	// broker statement equity and the runtime observation before v3 may
	// automatically accept a clean report as reconcile evidence.
	MaxEquityDivergencePct *float64 `toml:"max_equity_divergence_pct" json:"max_equity_divergence_pct"`
}

// ConstitutionCadence retains historical daily declaration fields for parsing;
// current process reminders use the automated nudge and monthly clocks below.
type ConstitutionCadence struct {
	Morning ConstitutionArtefact `toml:"morning" json:"morning"`
	EOD     ConstitutionArtefact `toml:"eod" json:"eod"`
	Weekly  ConstitutionArtefact `toml:"weekly" json:"weekly"`
	// Nudges and Monthly require current process-reminder semantics (schema 2
	// or schema 1 revision 4 or later). Pointers preserve authored presence;
	// omitted cadence fields use the documented clock defaults.
	Nudges  *ConstitutionNudgeCadence   `toml:"nudges" json:"nudges,omitempty"`
	Monthly *ConstitutionMonthlyCadence `toml:"monthly" json:"monthly,omitempty"`
}

// ConstitutionNudgeCadence carries optional overrides for cadence-driven
// nudges. Both fields default in code (the desk clock and warning horizon are
// operating cadence, not risk policy): an absent Timezone means the machine's
// local timezone, an absent ReconcileWarningDays means
// DefaultReconcileWarningDays.
type ConstitutionNudgeCadence struct {
	Timezone             *string `toml:"timezone" json:"timezone"`
	ReconcileWarningDays *int    `toml:"reconcile_warning_days" json:"reconcile_warning_days"`
}

// ConstitutionMonthlyCadence declares the one standing monthly touchpoint.
// DayOfMonth is the Nth working day of the month — Monday through Friday,
// weeks starting Monday — limited to 1..20 so every month has the day.
type ConstitutionMonthlyCadence struct {
	Class        *string `toml:"class" json:"class"`
	DayOfMonth   *int    `toml:"day_of_month" json:"day_of_month"`
	NudgeAtLocal *string `toml:"nudge_at_local" json:"nudge_at_local"`
}

// Cadence defaults: every cadence key
// defaults in code so a policy file never needs the exact key phrases; an
// authored key is an override, never approval material.
const (
	// DefaultReconcileWarningDays is the rolling reconcile warning horizon.
	DefaultReconcileWarningDays = 2
	// DefaultMonthlyPulseWorkingDay is the Nth working day of the month the
	// monthly pulse becomes due (Monday through Friday, weeks start Monday).
	DefaultMonthlyPulseWorkingDay = 1
	// DefaultMonthlyPulseAtLocal is the local wall time the pulse fires.
	DefaultMonthlyPulseAtLocal = "09:00"
)

// NudgeLocation resolves the clock cadence-driven nudges run on: the
// machine's local timezone unless the policy authors an explicit override.
func (c ConstitutionCadence) NudgeLocation() (*time.Location, error) {
	if c.Nudges != nil && c.Nudges.Timezone != nil {
		return loadConstitutionLocation(*c.Nudges.Timezone)
	}
	return time.Local, nil
}

// ResolvedReconcileWarningDays returns the authored override when present,
// else the code default.
func (c ConstitutionCadence) ResolvedReconcileWarningDays() int {
	if c.Nudges != nil && c.Nudges.ReconcileWarningDays != nil {
		return *c.Nudges.ReconcileWarningDays
	}
	return DefaultReconcileWarningDays
}

// ResolvedMonthlyWorkingDay returns the authored override when present, else
// the code default.
func (c ConstitutionCadence) ResolvedMonthlyWorkingDay() int {
	if c.Monthly != nil && c.Monthly.DayOfMonth != nil {
		return *c.Monthly.DayOfMonth
	}
	return DefaultMonthlyPulseWorkingDay
}

// ResolvedMonthlyNudgeAtLocal returns the authored override when present,
// else the code default.
func (c ConstitutionCadence) ResolvedMonthlyNudgeAtLocal() string {
	if c.Monthly != nil && c.Monthly.NudgeAtLocal != nil {
		return *c.Monthly.NudgeAtLocal
	}
	return DefaultMonthlyPulseAtLocal
}

// ConstitutionArtefact declares one cadence artefact. An empty Class means the
// artefact is undeclared; validation accepts advisory as the only non-empty
// class.
type ConstitutionArtefact struct {
	Class string `toml:"class" json:"class,omitempty"`
}

// ConstitutionInventory pins the sibling policies by identity so the policy
// can disclose when one changes after pinning.
type ConstitutionInventory struct {
	Rulebook   *ConstitutionPolicyPin `toml:"rulebook" json:"rulebook,omitempty"`
	Protection *ConstitutionPolicyPin `toml:"protection" json:"protection,omitempty"`
	Stress     *ConstitutionPolicyPin `toml:"stress" json:"stress,omitempty"`
	// RequireSignoff makes a sibling version change a governance blocker until
	// the operator updates the pin. A pointer so absent stays out of the
	// fingerprint projections and existing policy fingerprints do not move.
	RequireSignoff *bool `toml:"require_signoff" json:"require_signoff,omitempty"`
}

// ConstitutionPolicyPin identifies one sibling policy version. Version is a
// string so integer-versioned (rulebook, protection) and string-versioned
// (stress) policies pin uniformly.
type ConstitutionPolicyPin struct {
	ID      string `toml:"id" json:"id"`
	Version string `toml:"version" json:"version"`
}

// Validate rejects a structurally unusable constitution. It never backfills
// material keys: a file that is valid but incomplete loads with unapproved
// gaps, which is the intended state until the operator writes each number.
func (c Constitution) Validate() error {
	if c.Kind != ConstitutionKind && c.Kind != "ibkr.risk_policy" {
		return fmt.Errorf("risk policy kind %q is invalid (want %s)", c.Kind, ConstitutionKind)
	}
	if c.SchemaVersion != 1 && c.SchemaVersion != 2 {
		return fmt.Errorf("risk policy schema_version %d is unsupported", c.SchemaVersion)
	}
	if strings.TrimSpace(c.PolicyID) == "" {
		return fmt.Errorf("risk policy policy_id is required")
	}
	if c.PolicyVersion <= 0 {
		return fmt.Errorf("risk policy policy_version must be positive")
	}
	if err := c.validateCapital(); err != nil {
		return err
	}
	if err := c.validateDrawdown(); err != nil {
		return err
	}
	if v := c.Override.MaxDurationHours; v != nil && *v <= 0 {
		return fmt.Errorf("override.max_duration_hours must be positive")
	}
	if err := c.validateRecon(); err != nil {
		return err
	}
	if err := c.validateCadence(); err != nil {
		return err
	}
	if err := c.validateInventory(); err != nil {
		return err
	}
	if err := c.PositionAdd.validate(); err != nil {
		return err
	}
	if err := c.PortfolioPlan.validate(); err != nil {
		return err
	}
	if err := c.Mandate.validate(c.Semantics()); err != nil {
		return err
	}
	return c.OrderLimits.validate()
}

// validateCapital checks the [capital] keys that are written; an absent one
// stays unapproved.
func (c Constitution) validateCapital() error {
	if cur := strings.TrimSpace(c.Capital.BaseCurrency); cur != "" && len(cur) != 3 {
		return fmt.Errorf("capital.base_currency %q must be a 3-letter currency code", c.Capital.BaseCurrency)
	}
	if v := c.Capital.ProtectedFloor; v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0) {
		return fmt.Errorf("capital.protected_floor must not be negative")
	}
	if v := c.Capital.DeclaredRiskCapital; v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0) {
		return fmt.Errorf("capital.declared_risk_capital must be positive")
	}
	if v := c.Capital.MaxEquityAgeMinutes; v != nil && *v <= 0 {
		return fmt.Errorf("capital.max_equity_age_minutes must be positive")
	}
	if v := c.Capital.MaxUnreconciledDays; v != nil && *v <= 0 {
		return fmt.Errorf("capital.max_unreconciled_days must be positive")
	}
	return nil
}

// validateDrawdown checks that the warning line lies below the block line,
// that the brake is the hard one, and how it is released.
func (c Constitution) validateDrawdown() error {
	warn, block := c.Drawdown.WarnConsumedPct, c.Drawdown.BlockConsumedPct
	if warn != nil && (math.IsNaN(*warn) || math.IsInf(*warn, 0) || *warn <= 0 || *warn > 100) {
		return fmt.Errorf("drawdown.warn_consumed_pct must be in (0, 100]")
	}
	if block != nil && (math.IsNaN(*block) || math.IsInf(*block, 0) || *block <= 0 || *block > 100) {
		return fmt.Errorf("drawdown.block_consumed_pct must be in (0, 100]")
	}
	if warn != nil && block != nil && *warn >= *block {
		return fmt.Errorf("drawdown.warn_consumed_pct must be below block_consumed_pct")
	}
	switch c.Drawdown.BlockEnforcement {
	case "", EnforcementHard:
	case EnforcementShadow, EnforcementAdvisory:
		return fmt.Errorf("drawdown.block_enforcement %q is retired: the brake is a block; write \"hard\" or remove the key", c.Drawdown.BlockEnforcement)
	default:
		return fmt.Errorf("drawdown.block_enforcement %q is invalid; the only class is hard", c.Drawdown.BlockEnforcement)
	}
	return c.validateDrawdownRelease()
}

// validateRecon checks the statement-reconciliation tolerances. The equity
// divergence limit is refused where the policy's semantics never use it.
func (c Constitution) validateRecon() error {
	if v := c.Recon.AmountTolerancePct; v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > 100) {
		return fmt.Errorf("recon.amount_tolerance_pct must be in [0, 100]")
	}
	if v := c.Recon.AmountToleranceMin; v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0) {
		return fmt.Errorf("recon.amount_tolerance_min must not be negative")
	}
	if v := c.Recon.DateWindowBusinessDays; v != nil && *v <= 0 {
		return fmt.Errorf("recon.date_window_business_days must be positive")
	}
	if v := c.Recon.MaxReportAgeDays; v != nil && *v <= 0 {
		return fmt.Errorf("recon.max_report_age_days must be positive")
	}
	if v := c.Recon.MaxEquityDivergencePct; v != nil {
		if !c.Semantics().StatementReconciliation {
			return fmt.Errorf("recon.max_equity_divergence_pct requires statement reconciliation (schema 2 or legacy policy_version >= 3)")
		}
		if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 {
			return fmt.Errorf("recon.max_equity_divergence_pct must be positive and finite")
		}
	}
	return nil
}

// validateCadence checks the reading cadence and its reminders, which a
// policy may carry only where its semantics act on them.
func (c Constitution) validateCadence() error {
	for _, a := range []struct {
		key   string
		class string
	}{
		{"cadence.morning", c.Cadence.Morning.Class},
		{"cadence.eod", c.Cadence.EOD.Class},
		{"cadence.weekly", c.Cadence.Weekly.Class},
	} {
		if a.class != "" && a.class != EnforcementAdvisory {
			return fmt.Errorf("%s.class %q is invalid; only advisory is accepted in v1", a.key, a.class)
		}
	}
	if !c.Semantics().ProcessReminders {
		if c.Cadence.Nudges != nil || c.Cadence.Monthly != nil {
			return fmt.Errorf("cadence reminders require schema 2 or legacy policy_version >= 4")
		}
		return nil
	}
	if cadence := c.Cadence.Nudges; cadence != nil {
		if cadence.Timezone != nil {
			if _, err := loadConstitutionLocation(*cadence.Timezone); err != nil {
				return fmt.Errorf("cadence.nudges.timezone %q is invalid: %w", *cadence.Timezone, err)
			}
		}
		if days := cadence.ReconcileWarningDays; days != nil && *days <= 0 {
			return fmt.Errorf("cadence.nudges.reconcile_warning_days must be positive")
		}
	}
	if cadence := c.Cadence.Monthly; cadence != nil {
		if cadence.Class != nil && *cadence.Class != EnforcementAdvisory {
			return fmt.Errorf("cadence.monthly.class %q is invalid; only advisory is accepted", *cadence.Class)
		}
		if day := cadence.DayOfMonth; day != nil && (*day < 1 || *day > 20) {
			return fmt.Errorf("cadence.monthly.day_of_month is the Nth working day of the month and must be in [1, 20]")
		}
		if local := cadence.NudgeAtLocal; local != nil {
			parsed, err := time.Parse("15:04", *local)
			if err != nil || parsed.Format("15:04") != *local {
				return fmt.Errorf("cadence.monthly.nudge_at_local %q must use HH:MM", *local)
			}
		}
	}
	return nil
}

// validateInventory checks that each sibling-policy pin names both id and
// version, and that sign-off is required only where the semantics know it.
func (c Constitution) validateInventory() error {
	for _, p := range []struct {
		key string
		pin *ConstitutionPolicyPin
	}{
		{"inventory.rulebook", c.Inventory.Rulebook},
		{"inventory.protection", c.Inventory.Protection},
		{"inventory.stress", c.Inventory.Stress},
	} {
		if p.pin != nil && (strings.TrimSpace(p.pin.ID) == "" || strings.TrimSpace(p.pin.Version) == "") {
			return fmt.Errorf("%s pin needs both id and version", p.key)
		}
	}
	if c.Inventory.RequireSignoff != nil && !c.Semantics().ProcessReminders {
		return fmt.Errorf("inventory.require_signoff requires schema 2 or legacy policy_version >= 4")
	}
	return nil
}

// loadConstitutionLocation rejects process-local and non-canonical raw input.
// Validation and cadence evaluation share this helper so accepted behavior and
// fingerprinted policy text cannot disagree.
func loadConstitutionLocation(raw string) (*time.Location, error) {
	if raw == "" {
		return nil, fmt.Errorf("must be a non-empty IANA timezone")
	}
	if raw != strings.TrimSpace(raw) {
		return nil, fmt.Errorf("must not contain leading or trailing whitespace")
	}
	if strings.EqualFold(raw, "Local") {
		return nil, fmt.Errorf("local is process-dependent")
	}
	location, err := time.LoadLocation(raw)
	if err != nil {
		return nil, fmt.Errorf("unknown IANA timezone")
	}
	return location, nil
}

// EffectiveBlockEnforcement resolves the block tier's enforcement class;
// empty means hard, the only class.
func (c Constitution) EffectiveBlockEnforcement() string {
	if c.Drawdown.BlockEnforcement == "" {
		return EnforcementHard
	}
	return c.Drawdown.BlockEnforcement
}

func (c Constitution) validateDrawdownRelease() error {
	switch c.Drawdown.Release {
	case "", DrawdownReleaseManual, DrawdownReleaseAutomatic:
		return nil
	default:
		return fmt.Errorf("drawdown.release %q is invalid; use manual or automatic", c.Drawdown.Release)
	}
}

// EffectiveDrawdownRelease returns drawdown.release with its manual default.
func (c Constitution) EffectiveDrawdownRelease() string {
	if c.Drawdown.Release == "" {
		return DrawdownReleaseManual
	}
	return c.Drawdown.Release
}

// ReleasesAutomatically reports whether fresh, verified recovery below the
// block threshold may clear a latched brake without a human reset.
func (c *Constitution) ReleasesAutomatically() bool {
	return c != nil && c.Drawdown.Release == DrawdownReleaseAutomatic
}

// SignoffRequired reports whether a sibling-policy version change needs an
// operator pin update in [inventory] before governance evidence counts as
// clean. Default false: on a single-trader
// desk the sibling file edit is itself the human act, and a second signature
// is ritual; pins stay informational. Regulated desks opt back in with
// require_signoff = true.
func (c Constitution) SignoffRequired() bool {
	return c.Inventory.RequireSignoff != nil && *c.Inventory.RequireSignoff
}

// UnapprovedKeys lists the material keys the operator has not chosen yet.
// canary policy show lists them in this order.
func (c Constitution) UnapprovedKeys() []string {
	var out []string
	if strings.TrimSpace(c.Capital.BaseCurrency) == "" {
		out = append(out, "capital.base_currency")
	}
	if c.Capital.ProtectedFloor == nil {
		out = append(out, "capital.protected_floor")
	}
	if c.Capital.DeclaredRiskCapital == nil {
		out = append(out, "capital.declared_risk_capital")
	}
	if c.Capital.MaxEquityAgeMinutes == nil {
		out = append(out, "capital.max_equity_age_minutes")
	}
	if c.Capital.MaxUnreconciledDays == nil {
		out = append(out, "capital.max_unreconciled_days")
	}
	if c.Drawdown.WarnConsumedPct == nil {
		out = append(out, "drawdown.warn_consumed_pct")
	}
	if c.Drawdown.BlockConsumedPct == nil {
		out = append(out, "drawdown.block_consumed_pct")
	}
	if c.Override.MaxDurationHours == nil {
		out = append(out, "override.max_duration_hours")
	}
	if c.Recon.AmountTolerancePct == nil {
		out = append(out, "recon.amount_tolerance_pct")
	}
	if c.Recon.AmountToleranceMin == nil {
		out = append(out, "recon.amount_tolerance_min")
	}
	if c.Recon.DateWindowBusinessDays == nil {
		out = append(out, "recon.date_window_business_days")
	}
	if c.Recon.MaxReportAgeDays == nil {
		out = append(out, "recon.max_report_age_days")
	}
	if (c.PolicyVersion == 0 || c.Semantics().StatementReconciliation) && c.Recon.MaxEquityDivergencePct == nil {
		out = append(out, "recon.max_equity_divergence_pct")
	}
	if c.PositionAdd != nil {
		if c.PositionAdd.AdmissionContract != StockAddAdmissionV1 {
			out = append(out, "position_add.admission_contract")
		}
		if c.PositionAdd.MaxStockPctNLV == nil {
			out = append(out, "position_add.max_stock_pct_nlv")
		}
		if c.PositionAdd.MaxUnderlyingStockPctNLV == nil {
			out = append(out, "position_add.max_underlying_stock_pct_nlv")
		}
	}
	out = append(out, c.Mandate.UnapprovedKeys()...)
	// cadence.* keys are deliberately not approval material: the timezone
	// reads from the machine and every other cadence value defaults in code;
	// authored keys are overrides. Invalid
	// overrides fail Validate, never this list.
	return out
}

// FingerprintKey hashes an explicit JSON projection of the full policy
// (the same discipline as risk.Policy and RulebookPolicy). Absent material
// keys marshal as null and are part of the identity: an unapproved gap is
// policy state.
func (c Constitution) FingerprintKey() string {
	type fingerprintBase struct {
		Kind          string
		SchemaVersion int
		PolicyID      string
		PolicyVersion int
		Capital       ConstitutionCapital
		Drawdown      ConstitutionDrawdown
		Override      ConstitutionOverride
		Inventory     ConstitutionInventory
	}
	base := fingerprintBase{
		Kind: strings.TrimSpace(c.Kind), SchemaVersion: c.SchemaVersion,
		PolicyID: strings.TrimSpace(c.PolicyID), PolicyVersion: c.PolicyVersion,
		Capital: c.Capital, Drawdown: c.Drawdown, Override: c.Override,
		Inventory: c.Inventory,
	}
	legacyCadence := struct {
		Morning ConstitutionArtefact `json:"morning"`
		EOD     ConstitutionArtefact `json:"eod"`
		Weekly  ConstitutionArtefact `json:"weekly"`
	}{c.Cadence.Morning, c.Cadence.EOD, c.Cadence.Weekly}
	type v4NudgeCadence struct {
		Timezone             *string `json:"timezone"`
		ReconcileWarningDays *int    `json:"reconcile_warning_days"`
	}
	type v4MonthlyCadence struct {
		Class        *string `json:"class"`
		DayOfMonth   *int    `json:"day_of_month"`
		NudgeAtLocal *string `json:"nudge_at_local"`
	}
	v4Cadence := struct {
		Morning ConstitutionArtefact `json:"morning"`
		EOD     ConstitutionArtefact `json:"eod"`
		Weekly  ConstitutionArtefact `json:"weekly"`
		Nudges  v4NudgeCadence       `json:"nudges"`
		Monthly v4MonthlyCadence     `json:"monthly"`
	}{Morning: c.Cadence.Morning, EOD: c.Cadence.EOD, Weekly: c.Cadence.Weekly}
	if c.Cadence.Nudges != nil {
		v4Cadence.Nudges = v4NudgeCadence{
			Timezone: c.Cadence.Nudges.Timezone, ReconcileWarningDays: c.Cadence.Nudges.ReconcileWarningDays,
		}
	}
	if c.Cadence.Monthly != nil {
		v4Cadence.Monthly = v4MonthlyCadence{
			Class: c.Cadence.Monthly.Class, DayOfMonth: c.Cadence.Monthly.DayOfMonth,
			NudgeAtLocal: c.Cadence.Monthly.NudgeAtLocal,
		}
	}
	var raw []byte
	if c.SchemaVersion != 2 && c.PolicyVersion < 3 {
		// Preserve the pre-v3 projection byte-for-byte: adding a nil v3-only
		// field must not change an existing policy fingerprint.
		recon := struct {
			AmountTolerancePct     *float64 `json:"amount_tolerance_pct"`
			AmountToleranceMin     *float64 `json:"amount_tolerance_min"`
			DateWindowBusinessDays *int     `json:"date_window_business_days"`
			MaxReportAgeDays       *int     `json:"max_report_age_days"`
		}{c.Recon.AmountTolerancePct, c.Recon.AmountToleranceMin, c.Recon.DateWindowBusinessDays, c.Recon.MaxReportAgeDays}
		normalized := struct {
			Kind          string                   `json:"kind"`
			SchemaVersion int                      `json:"schema_version"`
			PolicyID      string                   `json:"policy_id"`
			PolicyVersion int                      `json:"policy_version"`
			Capital       ConstitutionCapital      `json:"capital"`
			Drawdown      ConstitutionDrawdown     `json:"drawdown"`
			Override      ConstitutionOverride     `json:"override"`
			Recon         any                      `json:"recon"`
			Cadence       any                      `json:"cadence"`
			Inventory     ConstitutionInventory    `json:"inventory"`
			OrderLimits   *ConstitutionOrderLimits `json:"order_limits,omitempty"`
			DeskDevice    *ConstitutionDeskDevice  `json:"desk_device,omitempty"`
			PositionAdd   *StockAddPolicy          `json:"position_add,omitempty"`
			Mandate       *ConstitutionMandate     `json:"mandate,omitempty"`
		}{
			Kind: base.Kind, SchemaVersion: base.SchemaVersion, PolicyID: base.PolicyID, PolicyVersion: base.PolicyVersion,
			Capital: base.Capital, Drawdown: base.Drawdown, Override: base.Override, Recon: recon,
			Cadence: legacyCadence, Inventory: base.Inventory, OrderLimits: c.OrderLimits, DeskDevice: c.DeskDevice, PositionAdd: c.PositionAdd,
			Mandate: c.Mandate,
		}
		raw, _ = json.Marshal(normalized)
	} else if c.SchemaVersion != 2 && c.PolicyVersion < 4 {
		normalized := struct {
			Kind          string                   `json:"kind"`
			SchemaVersion int                      `json:"schema_version"`
			PolicyID      string                   `json:"policy_id"`
			PolicyVersion int                      `json:"policy_version"`
			Capital       ConstitutionCapital      `json:"capital"`
			Drawdown      ConstitutionDrawdown     `json:"drawdown"`
			Override      ConstitutionOverride     `json:"override"`
			Recon         ConstitutionRecon        `json:"recon"`
			Cadence       any                      `json:"cadence"`
			Inventory     ConstitutionInventory    `json:"inventory"`
			OrderLimits   *ConstitutionOrderLimits `json:"order_limits,omitempty"`
			DeskDevice    *ConstitutionDeskDevice  `json:"desk_device,omitempty"`
			PositionAdd   *StockAddPolicy          `json:"position_add,omitempty"`
			Mandate       *ConstitutionMandate     `json:"mandate,omitempty"`
		}{
			OrderLimits: c.OrderLimits, Mandate: c.Mandate,
			DeskDevice: c.DeskDevice, PositionAdd: c.PositionAdd,
			Kind:          strings.TrimSpace(c.Kind),
			SchemaVersion: c.SchemaVersion,
			PolicyID:      strings.TrimSpace(c.PolicyID),
			PolicyVersion: c.PolicyVersion,
			Capital:       c.Capital,
			Drawdown:      c.Drawdown,
			Override:      c.Override,
			Recon:         c.Recon,
			Cadence:       legacyCadence,
			Inventory:     c.Inventory,
		}
		raw, _ = json.Marshal(normalized)
	} else {
		normalized := struct {
			Kind          string                   `json:"kind"`
			SchemaVersion int                      `json:"schema_version"`
			PolicyID      string                   `json:"policy_id"`
			PolicyVersion int                      `json:"policy_version"`
			Capital       ConstitutionCapital      `json:"capital"`
			Drawdown      ConstitutionDrawdown     `json:"drawdown"`
			Override      ConstitutionOverride     `json:"override"`
			Recon         ConstitutionRecon        `json:"recon"`
			Cadence       any                      `json:"cadence"`
			Inventory     ConstitutionInventory    `json:"inventory"`
			OrderLimits   *ConstitutionOrderLimits `json:"order_limits,omitempty"`
			DeskDevice    *ConstitutionDeskDevice  `json:"desk_device,omitempty"`
			PositionAdd   *StockAddPolicy          `json:"position_add,omitempty"`
			Mandate       *ConstitutionMandate     `json:"mandate,omitempty"`
		}{
			Kind: strings.TrimSpace(c.Kind), SchemaVersion: c.SchemaVersion,
			PolicyID: strings.TrimSpace(c.PolicyID), PolicyVersion: c.PolicyVersion,
			Capital: c.Capital, Drawdown: c.Drawdown, Override: c.Override,
			Recon: c.Recon, Cadence: v4Cadence, Inventory: c.Inventory, OrderLimits: c.OrderLimits, DeskDevice: c.DeskDevice, PositionAdd: c.PositionAdd,
			Mandate: c.Mandate,
		}
		raw, _ = json.Marshal(normalized)
	}
	if c.PortfolioPlan != nil {
		raw, _ = json.Marshal(struct {
			Constitution  json.RawMessage      `json:"constitution"`
			PortfolioPlan *PortfolioPlanPolicy `json:"portfolio_plan"`
		}{raw, c.PortfolioPlan})
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CapitalObservation is one equity reading in base currency.
type CapitalObservation struct {
	EquityBase float64
	AsOf       time.Time
}

// CapitalRuntime is the daemon-owned runtime state the evaluator consumes:
// the cash-flow-adjusted peak, effective cumulative external flows, the
// drawdown latch, and reconciliation recency. The daemon owns mutation; the
// evaluator only reads.
type CapitalRuntime struct {
	// AdjustedPeakBase is the peak of (equity − cumulative external flows).
	AdjustedPeakBase float64
	PeakAsOf         time.Time
	// CumExternalFlowsBase is the policy-version-selected cumulative flow
	// input: declared events through v2, statement truth plus bridges in v3.
	CumExternalFlowsBase float64
	// Seeded is false until the first equity observation establishes the
	// peak; an unseeded state evaluates unknown, never ok.
	Seeded bool
	// BlockLatched persists across restarts until a journaled human reset or,
	// with drawdown.release = automatic, until the daemon journals verified
	// recovery below the block threshold. Reads cannot clear it. Statement
	// truth may also dissolve a provisional latch when an external flow
	// explains the drop.
	BlockLatched bool
	// LatchProvisional marks a latch the statement window covering its day
	// has not yet confirmed or explained.
	LatchProvisional bool
	// LastReconciledAt is the last human or automatic reconcile evidence;
	// zero means never reconciled.
	LastReconciledAt time.Time
	// UnreconciledOverrideUntil is populated only from an active, unexpired
	// one-shot override on capital.max_unreconciled_days. No other override
	// control reaches evaluation.
	UnreconciledOverrideUntil time.Time
}

// CapitalVerdict is the pure evaluation result.
type CapitalVerdict struct {
	Tier string
	// EffectiveRiskCapitalBase = min(declared, equity − floor); nil when
	// unapproved inputs or no usable equity observation.
	EffectiveRiskCapitalBase *float64
	// DrawdownBase and ConsumedPct measure from the cash-flow-adjusted
	// peak; ConsumedPct is drawdown / declared risk capital × 100.
	DrawdownBase *float64
	ConsumedPct  *float64
	EquityStale  bool
	// ReconcileStale means the declared-events ledger is older than
	// capital.max_unreconciled_days (or never attested).
	ReconcileStale bool
	Unapproved     []string
	Reasons        []string
}

// UnreconciledClock is the shared pure projection of the constitution's
// unreconciled horizon. Approved is false when the operator has not declared
// capital.max_unreconciled_days. A zero LastReconciledAt is stale with no
// fabricated year-one deadline.
type UnreconciledClock struct {
	Approved      bool
	Deadline      time.Time
	DaysRemaining *int
	Stale         bool
}

// EvaluateUnreconciledClock computes the deadline used by both capital
// evaluation and reporting. The one-shot outage override may only extend the
// ordinary deadline; it can never shorten it.
func EvaluateUnreconciledClock(maxDays *int, lastReconciledAt, overrideUntil, now time.Time) UnreconciledClock {
	if maxDays == nil {
		return UnreconciledClock{}
	}
	out := UnreconciledClock{Approved: true}
	if lastReconciledAt.IsZero() {
		out.Stale = true
		return out
	}
	out.Deadline = lastReconciledAt.Add(time.Duration(*maxDays) * 24 * time.Hour)
	if overrideUntil.After(out.Deadline) {
		out.Deadline = overrideUntil
	}
	remaining := int(math.Ceil(out.Deadline.Sub(now).Hours() / 24))
	out.DaysRemaining = &remaining
	out.Stale = now.After(out.Deadline)
	return out
}

// EvaluateCapital applies the constitution to the runtime state and the
// latest observation. Invariants: absence of data or of approved numbers
// never yields ok; the latch dominates everything except unapproved
// disclosure; risk-reducing exemptions are the caller's concern (order
// classification lives on the preview path, not here).
func EvaluateCapital(c *Constitution, rt CapitalRuntime, obs *CapitalObservation, now time.Time) CapitalVerdict {
	v := CapitalVerdict{Tier: CapitalTierUnknown}
	if c == nil {
		v.Tier = CapitalTierUnapproved
		v.Reasons = append(v.Reasons, "no risk policy file loaded; every capital control is unapproved")
		return v
	}
	v.Unapproved = c.UnapprovedKeys()

	// Reconciliation recency is reportable whenever its horizon exists.
	if clock := EvaluateUnreconciledClock(c.Capital.MaxUnreconciledDays, rt.LastReconciledAt, rt.UnreconciledOverrideUntil, now); clock.Approved {
		if clock.Stale {
			v.ReconcileStale = true
			reason := "capital ledger is past its reconcile horizon; declared events are unattested"
			if c.Semantics().StatementReconciliation {
				reason = "reconcile evidence is past capital.max_unreconciled_days; no current automatic clean-report extension or human sign-off"
			}
			v.Reasons = append(v.Reasons, reason)
		}
	}

	usableObs := obs != nil && !obs.AsOf.IsZero() && !obs.AsOf.After(now) &&
		obs.EquityBase > 0 && !math.IsNaN(obs.EquityBase) && !math.IsInf(obs.EquityBase, 0) &&
		!math.IsNaN(rt.AdjustedPeakBase) && !math.IsInf(rt.AdjustedPeakBase, 0) &&
		!math.IsNaN(rt.CumExternalFlowsBase) && !math.IsInf(rt.CumExternalFlowsBase, 0)
	if usableObs && c.Capital.MaxEquityAgeMinutes != nil {
		if now.Sub(obs.AsOf) > time.Duration(*c.Capital.MaxEquityAgeMinutes)*time.Minute {
			v.EquityStale = true
			v.Reasons = append(v.Reasons, "equity observation is older than capital.max_equity_age_minutes")
		}
	}

	floor, declared := c.Capital.ProtectedFloor, c.Capital.DeclaredRiskCapital
	if usableObs && floor != nil && declared != nil {
		eff := min(*declared, obs.EquityBase-*floor)
		v.EffectiveRiskCapitalBase = &eff
	}
	if usableObs && rt.Seeded && declared != nil {
		adjusted := obs.EquityBase - rt.CumExternalFlowsBase
		dd := max(rt.AdjustedPeakBase-adjusted, 0)
		pct := dd / *declared * 100
		v.DrawdownBase = &dd
		v.ConsumedPct = &pct
	}

	// Only the daemon can commit a release; a read never bypasses the latch.
	if rt.BlockLatched {
		v.Tier = CapitalTierBlock
		if rt.LatchProvisional {
			v.Reasons = append(v.Reasons, "drawdown block is latched provisionally; the broker statement covering the latch day will dissolve it (external flow explains the drop) or promote it to durable")
		} else if c.ReleasesAutomatically() {
			v.Reasons = append(v.Reasons, "drawdown brake is engaged; fresh verified drawdown below the block threshold releases it automatically without rebasing the peak")
		} else {
			v.Reasons = append(v.Reasons, "drawdown block is latched; a journaled human reset (with re-based peak) is required to resume risk")
		}
		return v
	}
	if len(v.Unapproved) > 0 {
		v.Tier = CapitalTierUnapproved
		return v
	}
	if !usableObs || !rt.Seeded {
		v.Reasons = append(v.Reasons, "no usable equity observation; capital tier is unknown, never ok")
		return v
	}
	if v.EquityStale || v.ReconcileStale {
		return v // tier stays unknown: stale inputs never pass (decision 7)
	}
	switch {
	case v.ConsumedPct != nil && *v.ConsumedPct >= *c.Drawdown.BlockConsumedPct:
		v.Tier = CapitalTierBlock
	case v.ConsumedPct != nil && *v.ConsumedPct >= *c.Drawdown.WarnConsumedPct:
		v.Tier = CapitalTierWarn
	default:
		v.Tier = CapitalTierOK
	}
	return v
}
