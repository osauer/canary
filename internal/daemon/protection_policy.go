// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v3/internal/rpc"
)

const protectionPolicyKind = "canary.protection_policy"

type protectionPolicy struct {
	// Kind checks the file type: canary.protection_policy or the legacy ibkr.protection_policy alias.
	Kind string `toml:"kind" json:"kind"`
	// SchemaVersion is the policy schema revision; only 1 is supported.
	SchemaVersion int `toml:"schema_version" json:"schema_version"`
	// PolicyID is the required identity string for this policy (embedded default "protection-mvp").
	PolicyID string `toml:"policy_id" json:"policy_id"`
	// PolicyVersion is the owner revision. Material edits require a higher value; cosmetic edits keep operational identity.
	PolicyVersion int `toml:"policy_version" json:"policy_version"`
	// Profile is a human-readable label for the parameter set (embedded default "theta-priority-mvp"); falls back to policy_id when empty.
	Profile string `toml:"profile" json:"profile"`

	Authority protectionPolicyAuthority `toml:"authority" json:"authority"`
	Buckets   protectionPolicyBuckets   `toml:"buckets" json:"buckets"`
	// Cash is cash management, the [cash] section: the cash sweep and
	// currency leveling under their own authority, outside the protection
	// buckets.
	Cash protectionCashPolicy `toml:"cash" json:"cash,omitzero"`
}

// Cash management (owner decision 2026-10-06 06:08 CEST, "Now, on this
// branch": both move together and protection becomes strictly
// close-or-reduce). The cash sweep and currency leveling buy bills and
// convert currencies; neither protects a position, so they live in their own
// [cash] section with their own authority. A cash row's order is admitted by
// its own typed bounds (a sweep bill, a leveling conversion), never as an
// exception to authority.close_reduce_only. One veto window,
// [authority] veto_window, serves every pre-authorised row.
type protectionCashPolicy struct {
	// PreAuthorised lists the cash buckets whose unblocked rows the daemon places itself after recording an alert and the full veto window: only cash_sweep, the sweep's bill buys and redemptions, each held to the sweep's order cap in force. currency_leveling is never pre-authorised. Empty by default. It takes effect only while Protection or Fully armed stands.
	PreAuthorised []string `toml:"pre_authorised" json:"pre_authorised,omitempty"`
	// ConfirmationWindow is how long, after you confirm a cash settings save from Desk on your passkey or companion, a further save from the same Desk console session may rely on that confirmation instead of asking your device again, as a duration (Canary writes "10m"; "0s" or no value always asks your device); a save that lets more reach the broker always asks your device. Read from this file only: Desk shows it and cannot change it. Canary writes "10m" (owner decision 2026-10-06 15:31 CEST).
	ConfirmationWindow string `toml:"confirmation_window" json:"confirmation_window,omitempty"`
	// Sweep is the cash sweep, [cash.sweep]; an absent table is off.
	Sweep *protectionCashSweepPolicy `toml:"sweep" json:"sweep,omitempty"`
	// Leveling is currency leveling, [cash.leveling]; an absent table is off.
	Leveling *protectionCurrencyLevelingPolicy `toml:"leveling" json:"leveling,omitempty"`
}

type protectionPolicyAuthority struct {
	// CloseReduceOnly restricts proposals to reducing or closing existing positions; must be true in the MVP schema.
	CloseReduceOnly bool `toml:"close_reduce_only" json:"close_reduce_only"`
	// AutoSubmit would let proposals submit themselves; must be false — proposals are advisory and every broker write stays behind the gated order path.
	AutoSubmit bool `toml:"auto_submit" json:"auto_submit"`
	// PreAuthorised lists the protection buckets whose unblocked proposals
	// the daemon places itself after recording an alert and the veto window
	// (owner decision D3, 2026-09-21). It takes effect only while Protection
	// or Fully armed stands, signed once on a paired device; with nothing
	// armed the rows wait for you (owner, 2026-11-04). Closed vocabulary: trailing_stop,
	// option_loss_exit, option_profit_trail, budget_reduction,
	// mandate_reduction (the mandate's forced reduction back to its risk
	// budget, owner decision 2026-10-14 06:26 CEST). The cash
	// sweep's pre-authorisation lives in [cash] pre_authorised; a file
	// written before cash management moved there may still list cash_sweep
	// here, which is read as the [cash] entry. Empty by default, so nothing
	// submits itself until the owner lists a bucket and bumps policy_version.
	PreAuthorised []string `toml:"pre_authorised" json:"pre_authorised,omitempty"`
	// VetoWindow is how long a pre-authorised proposal waits between its
	// notice and its submission; default 30m, minimum 5m. A latched
	// drawdown brake skips the wait except for budget and mandate reductions; the daemon
	// records alert publication, not proof of app or phone delivery.
	VetoWindow string `toml:"veto_window" json:"veto_window,omitempty"`
}

// Pre-authorised bucket identifiers. They name what the owner authorised,
// not the engine's internal bucket constants: the option profit trail shares
// the engine's trailing_stop bucket but is its own decision contract.
const (
	preAuthorisedBucketTrailingStop      = "trailing_stop"
	preAuthorisedBucketOptionLossExit    = "option_loss_exit"
	preAuthorisedBucketOptionProfitTrail = "option_profit_trail"
	// preAuthorisedBucketBudgetReduction is accepted ahead of the bucket that
	// generates it (reductions back to budget while the brake is latched);
	// listing it before that bucket exists authorises nothing.
	preAuthorisedBucketBudgetReduction = "budget_reduction"
	// preAuthorisedBucketMandateReduction names the mandate's forced
	// reduction (internal-docs/design/mandate-risk-budget.md, "Forced
	// reduction"): absent from the embedded default, so the batch waits for
	// the owner's hand until the owner lists it. Every row is NeverSkipVeto.
	preAuthorisedBucketMandateReduction = "mandate_reduction"
	// preAuthorisedBucketCashSweep names the cash sweep's rows (bill buys
	// and redemptions) in [cash] pre_authorised; each is NeverSkipVeto and
	// held to the sweep's order cap in force.
	preAuthorisedBucketCashSweep = "cash_sweep"

	defaultVetoWindow = 30 * time.Minute
	minimumVetoWindow = 5 * time.Minute
)

func validPreAuthorisedBucket(name string) bool {
	switch name {
	case preAuthorisedBucketTrailingStop, preAuthorisedBucketOptionLossExit,
		preAuthorisedBucketOptionProfitTrail, preAuthorisedBucketBudgetReduction,
		preAuthorisedBucketMandateReduction:
		return true
	default:
		return false
	}
}

// preAuthorised reports whether the owner listed bucket for daemon
// submission. The empty name (a proposal outside the vocabulary) never is.
func (a protectionPolicyAuthority) preAuthorised(bucket string) bool {
	return bucket != "" && slices.Contains(a.PreAuthorised, bucket)
}

// preAuthorised reports whether the owner listed bucket for daemon
// submission under the authority that governs it: [cash] for the cash
// sweep, [authority] for every protection bucket.
func (p protectionPolicy) preAuthorised(bucket string) bool {
	if bucket == preAuthorisedBucketCashSweep {
		return slices.Contains(p.Cash.PreAuthorised, bucket)
	}
	return p.Authority.preAuthorised(bucket)
}

// cashConfirmationWindowWritten is the confirmation_window Canary writes into
// [cash]: the owner's answer to the cash settings design's question 1
// (2026-10-06 15:31 CEST, "Cache the decision for 5 or 10 minutes, if not
// serious concerns"). It is never read at runtime: the window in force is the
// file's, and a file without one asks the device for every save.
const cashConfirmationWindowWritten = "10m"

// confirmationWindow is [cash] confirmation_window in force: how long a cash
// settings save may rely on the device's confirmation of an earlier one.
// No value, or one validateProtectionPolicy refused, is 0: every save asks
// the device.
func (c protectionCashPolicy) confirmationWindow() time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(c.ConfirmationWindow))
	if err != nil || d < 0 {
		return 0
	}
	return d
}

// vetoWindow resolves the configured window; validateProtectionPolicy has
// already rejected anything unparsable or shorter than the minimum.
func (a protectionPolicyAuthority) vetoWindow() time.Duration {
	if strings.TrimSpace(a.VetoWindow) == "" {
		return defaultVetoWindow
	}
	d, err := time.ParseDuration(strings.TrimSpace(a.VetoWindow))
	if err != nil || d < minimumVetoWindow {
		return defaultVetoWindow
	}
	return d
}

type protectionPolicyBuckets struct {
	ThetaHygiene  protectionThetaPolicy `toml:"theta_hygiene" json:"theta_hygiene"`
	RiskReduction protectionRiskPolicy  `toml:"risk_reduction" json:"risk_reduction"`
	TrailingStop  protectionTrailPolicy `toml:"trailing_stop" json:"trailing_stop"`
	// BudgetReduction is a pointer so an absent table stays absent: the
	// embedded default does not carry it, and a policy file written before it
	// existed keeps its fingerprint byte-for-byte.
	BudgetReduction *protectionBudgetPolicy `toml:"budget_reduction" json:"budget_reduction,omitempty"`
	// LegacyCashSweep reads [buckets.cash_sweep] from a file written before cash management moved to [cash.sweep]; parsing moves it there and policy ensure rewrites the file. Never serialised.
	LegacyCashSweep *protectionCashSweepPolicy `toml:"cash_sweep" json:"-"`
}

// protectionBudgetPolicy is the options premium budget governor. It reduces
// long option premium to a declared share of the risk constitution's declared
// risk capital, and only while the constitution's drawdown block tier is
// latched or breached under an advisory or stronger enforcement class. The
// caps have no embedded default: the owner writes them (decision D4,
// 2026-09-21; internal-docs/design/budget-governor.md).
type protectionBudgetPolicy struct {
	// Enabled turns the premium budget governor on (default false; the table is only a commented placeholder in the file Canary writes).
	Enabled bool `toml:"enabled" json:"enabled"`
	// Mode is shadow or active (default shadow): shadow lists and journals rows that preview and submit refuse with shadow_mode; active makes them ordinary proposals. Under basis = rulebook the mode applies whatever the Rulebook policy file's review state; rows name that state when it is not a reviewed file.
	Mode string `toml:"mode" json:"mode,omitempty"`
	// PremiumAtRiskPctOfRiskCapital caps the total market value of non-protection long option legs as a percent of the constitution's declared risk capital, in (0, 100]; no default, and until it is written the governor reports needs_your_number.
	PremiumAtRiskPctOfRiskCapital float64 `toml:"premium_at_risk_pct_of_risk_capital" json:"premium_at_risk_pct_of_risk_capital"`
	// PerLinePctOfRiskCapital caps one long option line's market value as a percent of declared risk capital, in (0, 100] and at most the total cap; no default, and until it is written the governor reports needs_your_number.
	PerLinePctOfRiskCapital float64 `toml:"per_line_pct_of_risk_capital" json:"per_line_pct_of_risk_capital"`
	// MaxOrderNotional caps the notional of one generated reduction order, exactly as risk_reduction.max_order_notional does (the remainder waits for the next cycle); no default, and until it is written the governor reports needs_your_number.
	MaxOrderNotional float64 `toml:"max_order_notional" json:"max_order_notional"`
	// Basis is declared_risk_capital (default; the two percentages above are needed) or rulebook: the per-line cap becomes the Rulebook's option_line_act_pct of NLV, and once the book's premium at risk reaches rule 3's premium budget act level of the regime set in force the total cut brings it back to that set's watch level, with no drawdown-brake gate; the two percentages must then be absent.
	Basis string `toml:"basis" json:"basis,omitempty"`
}

// basis resolves the governor basis; absent means the declared-risk-capital
// caps the bucket was introduced with.
func (p *protectionBudgetPolicy) basis() string {
	if p != nil && strings.EqualFold(strings.TrimSpace(p.Basis), rpc.BudgetBasisRulebook) {
		return rpc.BudgetBasisRulebook
	}
	return rpc.BudgetBasisDeclaredRiskCapital
}

// effectiveMode resolves the governor mode: active only when the file says so,
// shadow otherwise — the fail-safe direction (list and journal, never act).
func (p *protectionBudgetPolicy) effectiveMode() string {
	if p != nil && strings.EqualFold(strings.TrimSpace(p.Mode), rpc.BudgetReductionModeActive) {
		return rpc.BudgetReductionModeActive
	}
	return rpc.BudgetReductionModeShadow
}

// enabled reports whether the governor bucket is present and switched on.
func (p *protectionBudgetPolicy) enabled() bool {
	return p != nil && p.Enabled
}

type protectionThetaPolicy struct {
	// Enabled turns the near-dated time-decay hygiene bucket on (default true).
	Enabled bool `toml:"enabled" json:"enabled"`
	// MaxDTE only considers options expiring within this many days (default 21).
	MaxDTE int `toml:"max_dte" json:"max_dte"`
	// MinAbsThetaPerDay is a dust floor that cheaply skips trivially small positions before the extrinsic decomposition (default 5.0 per day). It is NOT the
	// materiality gate — absolute dollar theta scales with position size and
	// price, so on its own it flags every large near-dated option regardless
	// of whether time decay is a meaningful fraction of the position.
	MinAbsThetaPerDay float64 `toml:"min_abs_theta_per_day" json:"min_abs_theta_per_day"`
	// MinExtrinsicPctOfMark is the materiality gate: below this percent of mark the option is intrinsic-dominated and a theta-saving close is suppressed (default 40). Theta only erodes
	// extrinsic (time) value; intrinsic value is directional and theta-immune
	// while the option stays in the money, so closing an intrinsic-dominated
	// option to "save" theta would forfeit intrinsic value and delta exposure
	// for a decay that mostly is not at risk.
	MinExtrinsicPctOfMark float64 `toml:"min_extrinsic_pct_of_mark" json:"min_extrinsic_pct_of_mark"`
	// MaxSpreadPctOfMid skips quotes whose bid/ask spread exceeds this percent of mid — too wide to act on (default 25).
	MaxSpreadPctOfMid float64 `toml:"max_spread_pct_of_mid" json:"max_spread_pct_of_mid"`
}

type protectionRiskPolicy struct {
	// Enabled turns the issuer concentration-reduction bucket on (default true). It trims an issuer whose worst-case loss is at the Rulebook's act level (single_name_act_pct) back to its watch level (single_name_watch_pct); the levels live in rulebook-policy.toml.
	Enabled bool `toml:"enabled" json:"enabled"`
	// MaxOrderNotional caps the notional of a single generated reduction order (default 10000).
	MaxOrderNotional float64 `toml:"max_order_notional" json:"max_order_notional"`
}

// retiredProtectionKeys are keys an owner file may still carry although no
// bucket reads them any more. Loading ignores each with a status note, so an
// upgrade never voids every other limit in the file over a key that changes
// nothing; the upgrade migration comments it out after a backup.
var retiredProtectionKeys = map[string]string{
	"buckets.risk_reduction.single_name_target_pct_nlv": "the risk-reduction trim now goes back to the Rulebook's issuer watch level, single_name_watch_pct in rulebook-policy.toml",
}

// retiredProtectionKeysNote is the status note for the retired keys a file
// carries, or "" when it carries none.
func retiredProtectionKeysNote(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("ignored %s: %s", k, retiredProtectionKeys[k]))
	}
	return strings.Join(parts, "; ")
}

type protectionTrailPolicy struct {
	// Enabled turns the trailing-stop bucket on (default true).
	Enabled bool `toml:"enabled" json:"enabled"`
	// TIF applies to every trailing-stop proposal in this bucket: DAY or
	// GTC, empty means DAY.
	TIF      string                      `toml:"tif" json:"tif,omitempty"`
	StockETF protectionTrailAssetPolicy  `toml:"stock_etf" json:"stock_etf"`
	Options  protectionTrailOptionPolicy `toml:"options" json:"options"`
}

type protectionTrailAssetPolicy struct {
	// Enabled turns trailing-stop proposals for stock/ETF positions on (default true).
	Enabled bool `toml:"enabled" json:"enabled"`
	// OrderType is TRAIL or TRAIL LIMIT (default TRAIL).
	OrderType string `toml:"order_type" json:"order_type"`
	// DefaultPct is the standard trailing distance in percent (default 8).
	DefaultPct float64 `toml:"default_pct" json:"default_pct"`
	// FallbackPct is the trailing distance used when the default cannot be applied; must lie within [min_pct, max_pct] (default 10).
	FallbackPct float64 `toml:"fallback_pct" json:"fallback_pct,omitempty"`
	// MinPct is the lower bound on the trailing distance (default 2).
	MinPct float64 `toml:"min_pct" json:"min_pct"`
	// MaxPct is the upper bound on the trailing distance (default 15).
	MaxPct float64 `toml:"max_pct" json:"max_pct"`
	// MaxSpreadPctOfMid skips stock/ETF quotes wider than this percent of mid (default 2).
	MaxSpreadPctOfMid float64 `toml:"max_spread_pct_of_mid" json:"max_spread_pct_of_mid"`
	// LimitOffsetAbs is the absolute limit offset for the stop; required positive when order_type is TRAIL LIMIT.
	LimitOffsetAbs float64 `toml:"limit_offset_abs" json:"limit_offset_abs,omitempty"`
}

type protectionTrailOptionPolicy struct {
	// Enabled turns approved directional-option loss exits, in-the-money expiry closes and profit trails on (default false).
	Enabled bool `toml:"enabled" json:"enabled"`
	// DefaultLongCallsDirectional assigns purpose to ungrouped standard long
	// calls and non-hedge-listed long puts without a conflicting holding or
	// exact-contract declaration.
	DefaultLongCallsDirectional bool `toml:"default_long_calls_directional" json:"default_long_calls_directional,omitempty"`
	// DefaultIndexPutsProtection keeps ungrouped hedge-listed long puts out of
	// directional exits unless an exact declaration or economic conflict needs review.
	DefaultIndexPutsProtection bool `toml:"default_index_puts_protection" json:"default_index_puts_protection,omitempty"`
	// DirectionalIntents are time-bounded exact-contract overrides. Any listed
	// contract, including an expired declaration, takes precedence over defaults.
	DirectionalIntents []protectionOptionDirectionalIntent `toml:"directional_intents" json:"directional_intents,omitempty"`
	// MinDTE is the profit trail's minimum calendar days to expiry (default 14); the loss exit and the in-the-money expiry close still apply below it, until expiry.
	MinDTE int `toml:"min_dte" json:"min_dte"`
	// ProfitArmGainPct arms a premium trail when the fresh executable bid is this percent above cost (default 50).
	ProfitArmGainPct float64 `toml:"profit_arm_gain_pct" json:"profit_arm_gain_pct"`
	// LockedGainPct is the minimum gain over cost the rounded initial trail stop must retain (default 5).
	LockedGainPct float64 `toml:"locked_gain_pct" json:"locked_gain_pct"`
	// TIF is the option profit-trail lifetime; V1 requires DAY so theta cannot trigger a persistent order (default DAY).
	TIF string `toml:"tif" json:"tif,omitempty"`
	// OrderType is TRAIL LIMIT in V1; a plain TRAIL market trigger is not approved (default TRAIL LIMIT).
	OrderType string `toml:"order_type" json:"order_type"`
	// DefaultPct is the native broker percentage-trail distance before spread, minimum-amount, and tick floors (default 30).
	DefaultPct float64 `toml:"default_pct" json:"default_pct"`
	// MinPct is the lower bound on the trailing distance (default 20).
	MinPct float64 `toml:"min_pct" json:"min_pct"`
	// MaxPct is the upper bound on the trailing distance (default 50).
	MaxPct float64 `toml:"max_pct" json:"max_pct"`
	// MaxSpreadPctOfMid skips option quotes wider than this percent of mid (default 25).
	MaxSpreadPctOfMid float64 `toml:"max_spread_pct_of_mid" json:"max_spread_pct_of_mid"`
	// MinTrailAbs is the minimum absolute trailing amount in dollars (default 0.10).
	MinTrailAbs float64 `toml:"min_trail_abs" json:"min_trail_abs"`
	// RecoverCostGainPct is the harvest point: once a long option's gain reaches this percent of its cost, enough contracts are sold to recover the cost and the rest runs (default 100; long-option-exits LO-H2, read by the exit replay until the harvest exit is built).
	RecoverCostGainPct float64 `toml:"recover_cost_gain_pct" json:"recover_cost_gain_pct"`
	// StockTrailRangeMultiple is the stock trail: a long option exits when its stock closes more than this many 20-day average true ranges below its highest close since entry (default 2.5; long-option-exits LO-H4, read by the exit replay until the stock trail is built).
	StockTrailRangeMultiple float64 `toml:"stock_trail_range_multiple" json:"stock_trail_range_multiple"`
	// SpreadMultiple sizes the trailing amount as a multiple of the observed spread (default 2).
	SpreadMultiple float64 `toml:"spread_multiple" json:"spread_multiple"`
	// LimitOffsetAbs is the explicitly configured absolute limit offset for the stop; required positive when order_type is TRAIL LIMIT (default 0.05).
	LimitOffsetAbs float64 `toml:"limit_offset_abs" json:"limit_offset_abs,omitempty"`
	// limitOffsetExplicit records TOML presence without entering the semantic
	// fingerprint. Enabled option exits may not inherit the dormant default.
	limitOffsetExplicit bool
	// AllowShortProfitTrail is retained for config compatibility but must remain false; V1 option exits are long-only.
	AllowShortProfitTrail bool `toml:"allow_short_profit_trail" json:"allow_short_profit_trail"`
}

// protectionOptionDirectionalIntent records an operator's exact-contract
// classification without turning it into permanent symbol-shape inference.
// Expiry is chosen per declaration; the daemon never auto-renews intent.
type protectionOptionDirectionalIntent struct {
	ConID      int       `toml:"con_id" json:"con_id"`
	Reason     string    `toml:"reason" json:"reason"`
	ApprovedAt time.Time `toml:"approved_at" json:"approved_at"`
	ExpiresAt  time.Time `toml:"expires_at" json:"expires_at"`
	// IndependentExit resolves inferred grouping only when every exact leg
	// is explicitly declared independent; confirmed strategy lineage wins.
	IndependentExit bool `toml:"independent_exit" json:"independent_exit,omitempty"`
}

type protectionPolicyManager struct {
	mu              sync.Mutex
	path            string
	hotReload       bool
	reloadInterval  time.Duration
	now             func() time.Time
	active          protectionPolicy
	status          rpc.ProtectionPolicyStatus
	lastFingerprint rpc.Fingerprint
	// fileAdopted says the policy in force came from a valid read of the
	// owner's file. Until one lands (absent file, or a file broken since
	// start) the next valid file is adopted whatever its policy_version, so a
	// repaired file is never held back as drift behind the embedded default.
	fileAdopted bool
	// fileMu serialises a reread with policy.cash.apply's write, so a reread
	// that read the file before a save can never publish it after the save
	// and misreport the saved file as drift.
	fileMu sync.Mutex
}

func (s *Server) installProtectionPolicyManager() {
	if s == nil || s.cfg == nil {
		return
	}
	cfg := s.cfg.AutoTrade.WithDefaults()
	pm := newProtectionPolicyManager(cfg.PolicyFile, cfg.HotReloadEnabled(), cfg.ReloadIntervalDuration(), s.now)
	pm.reload()
	s.protectionPolicies = pm
}

func newProtectionPolicyManager(path string, hotReload bool, interval time.Duration, now func() time.Time) *protectionPolicyManager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &protectionPolicyManager{
		path:           expandUserPath(strings.TrimSpace(path)),
		hotReload:      hotReload,
		reloadInterval: interval,
		now:            now,
	}
}

func (m *protectionPolicyManager) Run(ctx context.Context, logf func(string, ...any)) {
	if m == nil || !m.hotReload {
		return
	}
	t := time.NewTicker(m.reloadInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			before := m.Status()
			m.reload()
			after := m.Status()
			if logf != nil && before.Status != after.Status {
				logf("protection policy status changed: %s -> %s", before.Status, after.Status)
			}
		}
	}
}

func (m *protectionPolicyManager) Active() (protectionPolicy, rpc.ProtectionPolicyStatus) {
	if m == nil {
		p := defaultProtectionPolicy()
		return p, protectionPolicyStatus(p, rpc.ProtectionPolicyStatusDefault, "", "", time.Now().UTC())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active, m.status
}

func (m *protectionPolicyManager) Status() rpc.ProtectionPolicyStatus {
	_, st := m.Active()
	return st
}

func (m *protectionPolicyManager) reload() {
	if m == nil {
		return
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	m.reloadHeld()
}

// adoptedFromFile reports whether the policy in force came from the file.
func (m *protectionPolicyManager) adoptedFromFile() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fileAdopted
}

// reloadHeld rereads the file; the caller holds fileMu.
func (m *protectionPolicyManager) reloadHeld() {
	now := time.Now().UTC()
	if m.now != nil {
		now = m.now().UTC()
	}
	read, err := m.loadPolicy()
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active.PolicyID == "" {
			m.active = defaultProtectionPolicy()
			m.lastFingerprint = fingerprintProtectionPolicy(m.active)
		}
		// The policy in force keeps generating reduce-only proposals: a broken
		// file never blocks exits or trims. Only pre-authorised submission
		// pauses until the file reads again.
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusError, read.source, err.Error()+protectionPolicyInForceNote(m.fileAdopted), now)
		st.Path = m.path
		st.Review = m.status.Review
		m.status = st
		return
	}
	policy, source := read.policy, read.source
	fp := fingerprintProtectionPolicy(policy)

	m.mu.Lock()
	defer m.mu.Unlock()
	adopt := func(statusKind string) {
		m.active = policy
		st := protectionPolicyStatus(policy, statusKind, source, retiredProtectionKeysNote(read.retired), now)
		st.Path = m.path
		st.Review = read.review
		m.status = st
		m.lastFingerprint = fp
		m.fileAdopted = source == "file"
	}
	if m.active.PolicyID == "" || !m.fileAdopted {
		// First load, or nothing adopted from a file yet: a valid file is
		// adopted whatever its version, and an absent file is the default.
		statusKind := rpc.ProtectionPolicyStatusActive
		if source == "embedded-default" {
			statusKind = rpc.ProtectionPolicyStatusDefault
		}
		adopt(statusKind)
		return
	}

	switch {
	case source == "embedded-default":
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusDrift, source, "the policy file was removed; the last policy read from it stays in force for proposals, and pre-authorised submission pauses until the file returns or the daemon restarts", now)
		st.Path = m.path
		m.status = st
	case policy.PolicyVersion > m.active.PolicyVersion:
		adopt(rpc.ProtectionPolicyStatusActive)
	case source == "file" && policy.PolicyVersion == m.active.PolicyVersion && sameEffectivePolicy(effectiveProtectionPolicy(policy), effectiveProtectionPolicy(m.active)):
		m.active, m.lastFingerprint = policy, fp
		st := protectionPolicyStatus(m.active, m.status.Status, source, retiredProtectionKeysNote(read.retired), now)
		if st.Status == "" || st.Status == rpc.ProtectionPolicyStatusDrift || st.Status == rpc.ProtectionPolicyStatusError {
			st.Status = rpc.ProtectionPolicyStatusActive
		}
		st.Path = m.path
		st.Review = read.review
		m.status = st
	case policy.PolicyVersion <= m.active.PolicyVersion && fp.Key != m.lastFingerprint.Key:
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusDrift, source, "policy file changed without a higher policy_version; the policy in force keeps generating reduce-only proposals, and pre-authorised submission pauses until policy_version is raised", now)
		st.Path = m.path
		st.Review = m.status.Review
		m.status = st
	}
}

// protectionPolicyInForceNote says which policy keeps generating proposals
// while the file cannot be read.
func protectionPolicyInForceNote(fileAdopted bool) string {
	if fileAdopted {
		return "; the last good policy stays in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
	}
	return "; Canary's defaults stay in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
}

// protectionPolicyRead is one read of the owner's file: the policy, where it
// came from, and the retired keys it still carries.
type protectionPolicyRead struct {
	policy  protectionPolicy
	source  string
	retired []string
	review  string
}

func (m *protectionPolicyManager) loadPolicy() (protectionPolicyRead, error) {
	if m == nil || strings.TrimSpace(m.path) == "" {
		p := defaultProtectionPolicy()
		return protectionPolicyRead{policy: p, source: "embedded-default"}, validateProtectionPolicy(p)
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p := defaultProtectionPolicy()
			return protectionPolicyRead{policy: p, source: "embedded-default"}, validateProtectionPolicy(p)
		}
		return protectionPolicyRead{source: "file"}, fmt.Errorf("read protection policy %s: %w", m.path, err)
	}
	p, retired, err := parseProtectionPolicy(data)
	if err != nil {
		return protectionPolicyRead{source: "file"}, fmt.Errorf("protection policy %s: %w", m.path, err)
	}
	return protectionPolicyRead{policy: p, source: "file", retired: retired, review: policyFileReview(data)}, nil
}

// parseProtectionPolicy decodes and validates a protection policy file.
// Unknown keys are refused so a misspelt limit cannot silently keep a
// default; a retired key is listed instead and ignored.
func parseProtectionPolicy(data []byte) (protectionPolicy, []string, error) {
	var p protectionPolicy
	md, err := toml.Decode(string(data), &p)
	if err != nil {
		return protectionPolicy{}, nil, fmt.Errorf("parse: %w", err)
	}
	var unknown, retired []string
	for _, k := range md.Undecoded() {
		if _, ok := retiredProtectionKeys[k.String()]; ok {
			retired = append(retired, k.String())
			continue
		}
		unknown = append(unknown, k.String())
	}
	if len(unknown) > 0 {
		return protectionPolicy{}, nil, fmt.Errorf("unknown protection policy key(s): %s", strings.Join(unknown, ", "))
	}
	if err := adoptLegacyCashPolicy(&p); err != nil {
		return protectionPolicy{}, nil, err
	}
	applyProtectionPolicyDefaults(&p, &md)
	applyCashSweepDefaults(p.Cash.Sweep, &md)
	if err := validateProtectionPolicy(p); err != nil {
		return protectionPolicy{}, nil, err
	}
	slices.Sort(retired)
	return p, retired, nil
}

// adoptLegacyCashPolicy moves what a file written before cash management
// moved to [cash] still carries: [buckets.cash_sweep] becomes [cash.sweep]
// and cash_sweep in [authority] pre_authorised becomes a [cash]
// pre_authorised entry. A file that writes the sweep in both places is
// refused: Canary cannot tell which the owner meant.
func adoptLegacyCashPolicy(p *protectionPolicy) error {
	if legacy := p.Buckets.LegacyCashSweep; legacy != nil {
		if p.Cash.Sweep != nil {
			return fmt.Errorf("the cash sweep is written twice, as [buckets.cash_sweep] and [cash.sweep]; keep [cash.sweep] (canary policy ensure moves the old table)")
		}
		p.Cash.Sweep, p.Buckets.LegacyCashSweep = legacy, nil
	}
	if i := slices.Index(p.Authority.PreAuthorised, preAuthorisedBucketCashSweep); i >= 0 {
		p.Authority.PreAuthorised = slices.Delete(slices.Clone(p.Authority.PreAuthorised), i, i+1)
		if len(p.Authority.PreAuthorised) == 0 {
			p.Authority.PreAuthorised = nil
		}
		if !slices.Contains(p.Cash.PreAuthorised, preAuthorisedBucketCashSweep) {
			p.Cash.PreAuthorised = append(slices.Clone(p.Cash.PreAuthorised), preAuthorisedBucketCashSweep)
		}
	}
	return nil
}

func defaultProtectionPolicy() protectionPolicy {
	return protectionPolicy{
		Kind:          protectionPolicyKind,
		SchemaVersion: 1,
		PolicyID:      "protection-mvp",
		PolicyVersion: 1,
		Profile:       "theta-priority-mvp",
		Authority: protectionPolicyAuthority{
			CloseReduceOnly: true,
			AutoSubmit:      false,
		},
		Buckets: protectionPolicyBuckets{
			ThetaHygiene: protectionThetaPolicy{
				Enabled:               true,
				MaxDTE:                21,
				MinAbsThetaPerDay:     5.0,
				MinExtrinsicPctOfMark: 40.0,
				MaxSpreadPctOfMid:     25.0,
			},
			RiskReduction: protectionRiskPolicy{
				Enabled:          true,
				MaxOrderNotional: 10000.0,
			},
			TrailingStop: protectionTrailPolicy{
				Enabled: true,
				StockETF: protectionTrailAssetPolicy{
					Enabled:           true,
					OrderType:         rpc.OrderTypeTRAIL,
					DefaultPct:        8.0,
					FallbackPct:       10.0,
					MinPct:            2.0,
					MaxPct:            15.0,
					MaxSpreadPctOfMid: 2.0,
				},
				Options: protectionTrailOptionPolicy{
					Enabled:                 false,
					MinDTE:                  14,
					ProfitArmGainPct:        50.0,
					LockedGainPct:           5.0,
					TIF:                     rpc.OrderTIFDay,
					OrderType:               rpc.OrderTypeTRAILLIMIT,
					DefaultPct:              30.0,
					MinPct:                  20.0,
					MaxPct:                  50.0,
					MaxSpreadPctOfMid:       25.0,
					MinTrailAbs:             0.10,
					RecoverCostGainPct:      100.0,
					StockTrailRangeMultiple: 2.5,
					SpreadMultiple:          2.0,
					LimitOffsetAbs:          0.05,
					AllowShortProfitTrail:   false,
				},
			},
		},
		Cash: protectionCashPolicy{ConfirmationWindow: cashConfirmationWindowWritten, Leveling: defaultCurrencyLevelingPolicy()},
	}
}

func applyProtectionPolicyDefaults(p *protectionPolicy, md *toml.MetaData) {
	if p == nil {
		return
	}
	if p.Kind == "" {
		p.Kind = protectionPolicyKind
	}
	if p.SchemaVersion == 0 {
		p.SchemaVersion = 1
	}
	if p.Profile == "" {
		p.Profile = p.PolicyID
	}
	defaults := defaultProtectionPolicy()
	// Backfill the extrinsic materiality gate so a pre-existing policy file
	// written before this knob existed (it carries max_dte / min_abs_theta but
	// not min_extrinsic_pct_of_mark) keeps validating instead of decoding the
	// field to 0.0 and failing the positive-value check. Done before the
	// trailing_stop branch below because that branch can return early for files
	// with no [buckets.trailing_stop] table.
	if p.Buckets.ThetaHygiene.Enabled && p.Buckets.ThetaHygiene.MinExtrinsicPctOfMark == 0 {
		p.Buckets.ThetaHygiene.MinExtrinsicPctOfMark = defaults.Buckets.ThetaHygiene.MinExtrinsicPctOfMark
	}
	if md != nil && !md.IsDefined("buckets", "trailing_stop") {
		p.Buckets.TrailingStop = defaults.Buckets.TrailingStop
		return
	}
	if md != nil && md.IsDefined("buckets", "trailing_stop") && !md.IsDefined("buckets", "trailing_stop", "stock_etf") {
		p.Buckets.TrailingStop.StockETF = defaults.Buckets.TrailingStop.StockETF
	}
	if p.Buckets.TrailingStop.StockETF.FallbackPct == 0 {
		p.Buckets.TrailingStop.StockETF.FallbackPct = defaults.Buckets.TrailingStop.StockETF.FallbackPct
	}
	if md != nil && md.IsDefined("buckets", "trailing_stop") && !md.IsDefined("buckets", "trailing_stop", "options") {
		p.Buckets.TrailingStop.Options = defaults.Buckets.TrailingStop.Options
		return
	}
	optionDefaults := defaults.Buckets.TrailingStop.Options
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "min_dte") {
		p.Buckets.TrailingStop.Options.MinDTE = optionDefaults.MinDTE
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "profit_arm_gain_pct") {
		p.Buckets.TrailingStop.Options.ProfitArmGainPct = optionDefaults.ProfitArmGainPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "recover_cost_gain_pct") {
		p.Buckets.TrailingStop.Options.RecoverCostGainPct = optionDefaults.RecoverCostGainPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "stock_trail_range_multiple") {
		p.Buckets.TrailingStop.Options.StockTrailRangeMultiple = optionDefaults.StockTrailRangeMultiple
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "locked_gain_pct") {
		p.Buckets.TrailingStop.Options.LockedGainPct = optionDefaults.LockedGainPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "tif") {
		p.Buckets.TrailingStop.Options.TIF = optionDefaults.TIF
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "order_type") {
		p.Buckets.TrailingStop.Options.OrderType = optionDefaults.OrderType
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "default_pct") {
		p.Buckets.TrailingStop.Options.DefaultPct = optionDefaults.DefaultPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "min_pct") {
		p.Buckets.TrailingStop.Options.MinPct = optionDefaults.MinPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "max_pct") {
		p.Buckets.TrailingStop.Options.MaxPct = optionDefaults.MaxPct
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "max_spread_pct_of_mid") {
		p.Buckets.TrailingStop.Options.MaxSpreadPctOfMid = optionDefaults.MaxSpreadPctOfMid
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "min_trail_abs") {
		p.Buckets.TrailingStop.Options.MinTrailAbs = optionDefaults.MinTrailAbs
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "spread_multiple") {
		p.Buckets.TrailingStop.Options.SpreadMultiple = optionDefaults.SpreadMultiple
	}
	if md == nil || !md.IsDefined("buckets", "trailing_stop", "options", "limit_offset_abs") {
		p.Buckets.TrailingStop.Options.LimitOffsetAbs = optionDefaults.LimitOffsetAbs
	} else {
		p.Buckets.TrailingStop.Options.limitOffsetExplicit = true
	}
}

func validateProtectionPolicy(p protectionPolicy) error {
	if p.Kind != protectionPolicyKind && p.Kind != "ibkr.protection_policy" {
		return fmt.Errorf("protection policy kind %q is invalid", p.Kind)
	}
	if p.SchemaVersion != 1 {
		return fmt.Errorf("protection policy schema_version %d is unsupported", p.SchemaVersion)
	}
	if strings.TrimSpace(p.PolicyID) == "" {
		return fmt.Errorf("protection policy policy_id is required")
	}
	if p.PolicyVersion <= 0 {
		return fmt.Errorf("protection policy policy_version must be positive")
	}
	if !p.Authority.CloseReduceOnly {
		return fmt.Errorf("protection policy authority.close_reduce_only must be true in MVP")
	}
	if p.Authority.AutoSubmit {
		return fmt.Errorf("protection policy authority.auto_submit must be false in MVP")
	}
	for i, bucket := range p.Authority.PreAuthorised {
		if !validPreAuthorisedBucket(bucket) {
			return fmt.Errorf("protection policy authority.pre_authorised[%d] %q is not a pre-authorisable bucket; use trailing_stop, option_loss_exit, option_profit_trail, budget_reduction or mandate_reduction (the cash sweep is pre-authorised in [cash])", i, bucket)
		}
		if slices.Contains(p.Authority.PreAuthorised[:i], bucket) {
			return fmt.Errorf("protection policy authority.pre_authorised lists %q twice", bucket)
		}
	}
	for i, bucket := range p.Cash.PreAuthorised {
		if bucket != preAuthorisedBucketCashSweep {
			return fmt.Errorf("protection policy cash.pre_authorised[%d] %q is not a pre-authorisable cash bucket; only cash_sweep can be (currency leveling is approved by you, never pre-authorised)", i, bucket)
		}
		if slices.Contains(p.Cash.PreAuthorised[:i], bucket) {
			return fmt.Errorf("protection policy cash.pre_authorised lists %q twice", bucket)
		}
	}
	if raw := strings.TrimSpace(p.Cash.ConfirmationWindow); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("protection policy cash.confirmation_window %q is not a duration such as \"10m\" or \"0s\": %w", p.Cash.ConfirmationWindow, err)
		}
		if d < 0 {
			return fmt.Errorf("protection policy cash.confirmation_window %s is negative; \"0s\" asks your device for every save", d)
		}
	}
	if raw := strings.TrimSpace(p.Authority.VetoWindow); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("protection policy authority.veto_window %q is not a duration: %w", p.Authority.VetoWindow, err)
		}
		if d < minimumVetoWindow {
			return fmt.Errorf("protection policy authority.veto_window %s is below the %s minimum", d, minimumVetoWindow)
		}
	}
	if p.Buckets.ThetaHygiene.Enabled {
		if p.Buckets.ThetaHygiene.MaxDTE <= 0 {
			return fmt.Errorf("theta_hygiene.max_dte must be positive")
		}
		if p.Buckets.ThetaHygiene.MinAbsThetaPerDay <= 0 {
			return fmt.Errorf("theta_hygiene.min_abs_theta_per_day must be positive")
		}
		if p.Buckets.ThetaHygiene.MinExtrinsicPctOfMark <= 0 {
			return fmt.Errorf("theta_hygiene.min_extrinsic_pct_of_mark must be positive")
		}
		if p.Buckets.ThetaHygiene.MaxSpreadPctOfMid <= 0 {
			return fmt.Errorf("theta_hygiene.max_spread_pct_of_mid must be positive")
		}
	}
	if p.Buckets.RiskReduction.Enabled {
		if p.Buckets.RiskReduction.MaxOrderNotional <= 0 {
			return fmt.Errorf("risk_reduction.max_order_notional must be positive")
		}
	}
	// Checked even when the bucket is disabled: tif is a closed two-value
	// enum, the zero value is always valid, and rejecting a typo at
	// file-write time beats rejecting it later when the bucket is
	// switched on.
	if tif := strings.TrimSpace(p.Buckets.TrailingStop.TIF); tif != "" &&
		!strings.EqualFold(tif, rpc.OrderTIFDay) && !strings.EqualFold(tif, rpc.OrderTIFGTC) {
		return fmt.Errorf("trailing_stop.tif %q is invalid; use DAY or GTC", p.Buckets.TrailingStop.TIF)
	}
	if p.Buckets.TrailingStop.Enabled {
		if err := validateTrailAssetPolicy("trailing_stop.stock_etf", p.Buckets.TrailingStop.StockETF); err != nil {
			return err
		}
	}
	// Option-exit numeric and execution fields are validated even while the
	// feature is disabled, so NaN/Inf or an unsafe order shape cannot sit
	// dormant and later become active after only an enabled/version flip.
	if err := validateTrailOptionPolicy("trailing_stop.options", p.Buckets.TrailingStop.Options); err != nil {
		return err
	}
	if err := validateBudgetPolicy("budget_reduction", p.Buckets.BudgetReduction); err != nil {
		return err
	}
	if err := validateCashSweepPolicy("cash.sweep", p.Cash.Sweep); err != nil {
		return err
	}
	if err := validateCurrencyLevelingPolicy("cash.leveling", p.Cash.Leveling); err != nil {
		return err
	}
	return nil
}

// validateBudgetPolicy checks the governor table when it is present. The mode
// is a closed two-value set in every state; the caps and the order notional
// are required only when the bucket is enabled, but a written cap must be
// well-formed even while disabled so a bad number cannot sit dormant behind an
// enabled/version flip.
func validateBudgetPolicy(prefix string, p *protectionBudgetPolicy) error {
	if p == nil {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(p.Mode)) {
	case "", rpc.BudgetReductionModeShadow, rpc.BudgetReductionModeActive:
	default:
		return fmt.Errorf("%s.mode %q is invalid; use shadow or active", prefix, p.Mode)
	}
	// A number the owner has not written yet (zero) is not an error: the
	// governor switches itself off and says it needs that number (owner
	// decision 2026-09-26). A written number must still be well formed.
	switch strings.ToLower(strings.TrimSpace(p.Basis)) {
	case "", rpc.BudgetBasisDeclaredRiskCapital:
	case rpc.BudgetBasisRulebook:
		if p.PremiumAtRiskPctOfRiskCapital != 0 || p.PerLinePctOfRiskCapital != 0 {
			return fmt.Errorf("%s.basis = rulebook takes its limits from the Rulebook policy; remove premium_at_risk_pct_of_risk_capital and per_line_pct_of_risk_capital", prefix)
		}
		if !finiteProtectionOptionPolicyValue(p.MaxOrderNotional) || p.MaxOrderNotional < 0 {
			return fmt.Errorf("%s.max_order_notional must be positive", prefix)
		}
		return nil
	default:
		return fmt.Errorf("%s.basis %q is invalid; use declared_risk_capital or rulebook", prefix, p.Basis)
	}
	pct := func(name string, v float64) error {
		if !finiteProtectionOptionPolicyValue(v) || v < 0 || v > 100 {
			return fmt.Errorf("%s.%s must be in (0, 100]", prefix, name)
		}
		return nil
	}
	if err := pct("premium_at_risk_pct_of_risk_capital", p.PremiumAtRiskPctOfRiskCapital); err != nil {
		return err
	}
	if err := pct("per_line_pct_of_risk_capital", p.PerLinePctOfRiskCapital); err != nil {
		return err
	}
	if p.PerLinePctOfRiskCapital > 0 && p.PremiumAtRiskPctOfRiskCapital > 0 && p.PerLinePctOfRiskCapital > p.PremiumAtRiskPctOfRiskCapital {
		return fmt.Errorf("%s.per_line_pct_of_risk_capital must not exceed premium_at_risk_pct_of_risk_capital", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.MaxOrderNotional) || p.MaxOrderNotional < 0 {
		return fmt.Errorf("%s.max_order_notional must be positive", prefix)
	}
	return nil
}

// missingNumbers lists the numbers an enabled governor still needs from the
// owner; the governor stays off until every one is written.
func (p *protectionBudgetPolicy) missingNumbers() []string {
	if p == nil || !p.Enabled {
		return nil
	}
	var out []string
	if p.basis() == rpc.BudgetBasisDeclaredRiskCapital {
		if p.PremiumAtRiskPctOfRiskCapital == 0 {
			out = append(out, "premium_at_risk_pct_of_risk_capital")
		}
		if p.PerLinePctOfRiskCapital == 0 {
			out = append(out, "per_line_pct_of_risk_capital")
		}
	}
	if p.MaxOrderNotional == 0 {
		out = append(out, "max_order_notional")
	}
	return out
}

func validateTrailAssetPolicy(prefix string, p protectionTrailAssetPolicy) error {
	if !p.Enabled {
		return nil
	}
	if !supportedTrailOrderType(p.OrderType) {
		return fmt.Errorf("%s.order_type must be TRAIL or TRAIL LIMIT", prefix)
	}
	if p.DefaultPct <= 0 || p.MinPct <= 0 || p.MaxPct <= 0 || p.MinPct > p.DefaultPct || p.DefaultPct > p.MaxPct {
		return fmt.Errorf("%s percent bounds must satisfy 0 < min_pct <= default_pct <= max_pct", prefix)
	}
	if p.FallbackPct <= 0 || p.FallbackPct < p.MinPct || p.FallbackPct > p.MaxPct {
		return fmt.Errorf("%s fallback_pct must satisfy min_pct <= fallback_pct <= max_pct", prefix)
	}
	if p.MaxSpreadPctOfMid <= 0 {
		return fmt.Errorf("%s.max_spread_pct_of_mid must be positive", prefix)
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && p.LimitOffsetAbs <= 0 {
		return fmt.Errorf("%s.limit_offset_abs must be positive for TRAIL LIMIT", prefix)
	}
	return nil
}

func validateTrailOptionPolicy(prefix string, p protectionTrailOptionPolicy) error {
	if p.Enabled && !p.limitOffsetExplicit {
		return fmt.Errorf("%s.limit_offset_abs must be explicitly set before option exits can be enabled", prefix)
	}
	if !sort.SliceIsSorted(p.DirectionalIntents, func(i, j int) bool {
		return p.DirectionalIntents[i].ConID < p.DirectionalIntents[j].ConID
	}) {
		return fmt.Errorf("%s.directional_intents must be sorted by con_id ascending", prefix)
	}
	for i, intent := range p.DirectionalIntents {
		if intent.ConID <= 0 {
			return fmt.Errorf("%s.directional_intents must contain only positive exact contract ids", prefix)
		}
		if i > 0 && intent.ConID == p.DirectionalIntents[i-1].ConID {
			return fmt.Errorf("%s.directional_intents must not contain duplicate con_id values", prefix)
		}
		if strings.TrimSpace(intent.Reason) == "" {
			return fmt.Errorf("%s.directional_intents reason is required", prefix)
		}
		if intent.ApprovedAt.IsZero() || intent.ExpiresAt.IsZero() || !intent.ExpiresAt.After(intent.ApprovedAt) {
			return fmt.Errorf("%s.directional_intents require approved_at and a later expires_at", prefix)
		}
	}
	if p.MinDTE <= 0 {
		return fmt.Errorf("%s.min_dte must be positive", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.ProfitArmGainPct) || p.ProfitArmGainPct <= 0 {
		return fmt.Errorf("%s.profit_arm_gain_pct must be positive", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.RecoverCostGainPct) || p.RecoverCostGainPct <= 0 || p.RecoverCostGainPct > 1000 {
		return fmt.Errorf("%s.recover_cost_gain_pct must be above 0 and at most 1000", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.StockTrailRangeMultiple) || p.StockTrailRangeMultiple <= 0 || p.StockTrailRangeMultiple > 20 {
		return fmt.Errorf("%s.stock_trail_range_multiple must be above 0 and at most 20", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.LockedGainPct) || p.LockedGainPct < 0 {
		return fmt.Errorf("%s.locked_gain_pct must not be negative", prefix)
	}
	if tif := strings.ToUpper(strings.TrimSpace(p.TIF)); tif != "" && tif != rpc.OrderTIFDay {
		return fmt.Errorf("%s.tif must be DAY in V1", prefix)
	}
	if p.AllowShortProfitTrail {
		return fmt.Errorf("%s.allow_short_profit_trail must be false in long-only V1", prefix)
	}
	if !strings.EqualFold(strings.TrimSpace(p.OrderType), rpc.OrderTypeTRAILLIMIT) {
		return fmt.Errorf("%s.order_type must be TRAIL LIMIT in V1", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.DefaultPct) || !finiteProtectionOptionPolicyValue(p.MinPct) ||
		!finiteProtectionOptionPolicyValue(p.MaxPct) || p.DefaultPct <= 0 || p.MinPct <= 0 || p.MaxPct <= 0 ||
		p.MinPct > p.DefaultPct || p.DefaultPct > p.MaxPct {
		return fmt.Errorf("%s percent bounds must satisfy 0 < min_pct <= default_pct <= max_pct", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.MaxSpreadPctOfMid) || p.MaxSpreadPctOfMid <= 0 {
		return fmt.Errorf("%s.max_spread_pct_of_mid must be positive", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.MinTrailAbs) || p.MinTrailAbs <= 0 {
		return fmt.Errorf("%s.min_trail_abs must be positive", prefix)
	}
	if !finiteProtectionOptionPolicyValue(p.SpreadMultiple) || p.SpreadMultiple <= 0 {
		return fmt.Errorf("%s.spread_multiple must be positive", prefix)
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) &&
		(!finiteProtectionOptionPolicyValue(p.LimitOffsetAbs) || p.LimitOffsetAbs <= 0) {
		return fmt.Errorf("%s.limit_offset_abs must be positive for TRAIL LIMIT", prefix)
	}
	baseLockedGain := (1+p.ProfitArmGainPct/100)*(1-p.DefaultPct/100)*100 - 100
	if baseLockedGain+1e-9 < p.LockedGainPct {
		return fmt.Errorf("%s profit_arm_gain_pct/default_pct combination locks %.2f%% before floors, below locked_gain_pct %.2f%%", prefix, baseLockedGain, p.LockedGainPct)
	}
	return nil
}

func finiteProtectionOptionPolicyValue(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func (p protectionTrailOptionPolicy) effectiveTIF() string {
	return rpc.OrderTIFDay
}

// effectiveTIF resolves the bucket TIF for proposal generation: GTC when
// the policy says so, DAY otherwise (including unset). Other values never
// reach here — validateProtectionPolicy rejects the file.
func (p protectionTrailPolicy) effectiveTIF() string {
	if strings.EqualFold(strings.TrimSpace(p.TIF), rpc.OrderTIFGTC) {
		return rpc.OrderTIFGTC
	}
	return rpc.OrderTIFDay
}

func supportedTrailOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func protectionPolicyStatus(p protectionPolicy, status, source, message string, at time.Time) rpc.ProtectionPolicyStatus {
	// A drifted or unreadable file pauses only what would act on its own:
	// pre-authorised submission. Reduce-only proposals keep flowing from the
	// policy in force and stay previewable and submittable by hand, so a broken
	// file never blocks an exit or a trim (owner decision 2026-09-26).
	return rpc.ProtectionPolicyStatus{
		Kind:                 protectionPolicyKind,
		Status:               status,
		PolicyID:             p.PolicyID,
		PolicyVersion:        p.PolicyVersion,
		Profile:              p.Profile,
		Fingerprint:          fingerprintProtectionPolicy(p),
		EffectiveFingerprint: effectiveProtectionPolicy(p),
		Source:               source,
		LoadedAt:             at,
		LastCheckedAt:        at,
		Message:              message,
		AutomationPaused:     status == rpc.ProtectionPolicyStatusDrift || status == rpc.ProtectionPolicyStatusError,
	}
}

func fingerprintProtectionPolicy(p protectionPolicy) rpc.Fingerprint {
	normalized := struct {
		Kind          string                    `json:"kind"`
		SchemaVersion int                       `json:"schema_version"`
		PolicyID      string                    `json:"policy_id"`
		PolicyVersion int                       `json:"policy_version"`
		Profile       string                    `json:"profile"`
		Authority     protectionPolicyAuthority `json:"authority"`
		Buckets       protectionPolicyBuckets   `json:"buckets"`
		Cash          protectionCashPolicy      `json:"cash,omitzero"`
	}{
		Kind:          strings.TrimSpace(p.Kind),
		SchemaVersion: p.SchemaVersion,
		PolicyID:      strings.TrimSpace(p.PolicyID),
		PolicyVersion: p.PolicyVersion,
		Profile:       strings.TrimSpace(p.Profile),
		Authority:     p.Authority,
		Buckets:       p.Buckets,
		Cash:          p.Cash,
	}
	raw, _ := json.Marshal(normalized)
	sum := sha256.Sum256(raw)
	return rpc.Fingerprint{Version: rpc.ProtectionPolicyFingerprintVersion, Key: "sha256:" + hex.EncodeToString(sum[:])}
}

func expandUserPath(path string) string {
	if path == "" || path[0] != '~' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

func nonEmptyString(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

// The cash sweep (internal-docs/design/cash-sweep.md), [cash.sweep], puts
// idle cash to work in bills of the same currency and never converts (owner
// decisions S1–S6, 2026-09-30). Its rows buy under the [cash] authority: a
// bill order is admitted by the sweep's typed bounds in
// proposal_cash_sweep.go (decision O1), not by close/reduce. Every sizing number (reserve, order
// bounds, keep_cash) is read from the file only; Canary's values exist solely
// for policy ensure to write (owner decision 2026-10-05 18:35 CEST). Only the
// instrument declaration and maturity ladder keep compiled defaults.
type protectionCashSweepPolicy struct {
	// CurrencyPriority orders eligible native-currency proposals only. Writing
	// it opts into the calibrated reserve design; it cannot enable FX conversion.
	CurrencyPriority string `toml:"currency_priority" json:"currency_priority,omitempty"`
	// ReserveCushionEUR is one portfolio-wide cushion. Nil preserves existing
	// policy semantics unless currency_priority explicitly opts in.
	ReserveCushionEUR *float64 `toml:"reserve_cushion_eur" json:"reserve_cushion_eur,omitempty"`
	// Enabled turns the cash sweep on (default false; the table is only a commented placeholder in the file Canary writes).
	Enabled bool `toml:"enabled" json:"enabled"`
	// Mode is shadow or active (default shadow): shadow lists and journals rows that preview and submit refuse with shadow_mode; active makes them ordinary proposals under every gate.
	Mode string `toml:"mode" json:"mode,omitempty"`
	// MaxOrderNotional is the fixed part of the largest sweep order, a buy or a redemption, in base currency, compared at the ledger rate (the next cycle sweeps the rest); the cap in force is the larger of it and max_order_pct_nlv of net liquidation value. Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 50000.0).
	MaxOrderNotional float64 `toml:"max_order_notional" json:"max_order_notional"`
	// MaxOrderPctNLV is the share of net liquidation value, in percent, that can lift the order cap above max_order_notional (0 leaves the fixed cap alone). Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 10.0).
	MaxOrderPctNLV *float64 `toml:"max_order_pct_nlv" json:"max_order_pct_nlv,omitempty"`
	// MinOrderNotional is the smallest sweep buy in base currency: below it nothing is bought. A redemption that restores the reserve or keep_cash is never held to it. Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 20000.0).
	MinOrderNotional *float64 `toml:"min_order_notional" json:"min_order_notional,omitempty"`
	// ReserveFloorBase is the least cash, in base currency, the sweep keeps uninvested; the reserve is the largest of it, reserve_pct_nlv of net liquidation value and the cash planned exercises or withdrawals need, and is held in the base currency. Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 10000.0).
	ReserveFloorBase *float64 `toml:"reserve_floor_base" json:"reserve_floor_base,omitempty"`
	// ReservePctNLV is the share of net liquidation value, in percent, kept as cash (see reserve_floor_base). Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 10.0).
	ReservePctNLV *float64 `toml:"reserve_pct_nlv" json:"reserve_pct_nlv,omitempty"`
	// OrderStepBase is the money grid, in base currency, every sweep order is sized on: a buy rounds its amount down to a whole step and a redemption rounds its target up, so the quantity changes only when free cash crosses a step, not with every move of net liquidation value that the reserve and the order cap follow (0 means no grid). Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes 1000.0; owner decision 2026-10-06 08:22 CEST).
	OrderStepBase *float64 `toml:"order_step_base" json:"order_step_base,omitempty"`
	// KeepCash is the settlement float kept in every currency's own unit, unless a currency table writes its own keep_cash; it applies on top of the reserve's own floor. Read from this file only: a sweep currency with neither value holds at needs_your_number (policy ensure writes 5000.0).
	KeepCash *float64 `toml:"keep_cash" json:"keep_cash,omitempty"`
	// BillsExemptFromTradingMaxNotional lets a same-currency sweep bill order (BILL or BOND buy or redemption, no conversion) pass the order cap in force of the risk constitution's [order_limits], but only up to the sweep's own order cap in force; anything else keeps the order cap. Absent means false, so the order cap applies (policy ensure writes true).
	BillsExemptFromTradingMaxNotional *bool `toml:"bills_exempt_from_trading_max_notional" json:"bills_exempt_from_trading_max_notional,omitempty"`
	// NoBuyWhileBorrowed holds every sweep buy, in every currency, while any currency's cash balance is negative (a margin loan) or a currency's cash is unknown; redemptions still sell. Canary never converts, so the owner repays by converting or depositing. Read from this file only: until it is written the sweep holds at needs_your_number (policy ensure writes true; owner decision 2026-10-05 21:24 CEST).
	NoBuyWhileBorrowed *bool `toml:"no_buy_while_borrowed" json:"no_buy_while_borrowed,omitempty"`
	// BuyStockOnBorrowedCurrency lets a stock add in a currency the account holds too little of, or none, borrow the shortfall in that currency, while the account's own free cash in every currency, converted at the ledger rates, still covers the purchase after each currency's float, open purchases and the account reserve; the order carries a warning naming the borrowed amount, which you confirm with it, and a debit other cash covers no longer holds the next add. Canary never converts: IBKR charges interest on the debit until you convert. Absent means false: a stock add pays only from its own currency's cash, as before (owner decision 2026-11-23 06:15 CET: "yes, allow on borrowed currency").
	BuyStockOnBorrowedCurrency *bool `toml:"buy_stock_on_borrowed_currency" json:"buy_stock_on_borrowed_currency,omitempty"`
	// MinNetGain is an advisory benchmark for incremental purchase gain in base currency through maturity. Below-benchmark or unavailable benefit never blocks or resizes an order; zero omits the benchmark.
	MinNetGain float64 `toml:"min_net_gain" json:"min_net_gain"`
	// TaxReviewedAt is the date you reviewed how bill rolls are taxed (a TOML date such as 2026-09-30); until it is written every row carries the advisory line "tax treatment not yet confirmed" and blocks nothing.
	TaxReviewedAt policyDate `toml:"tax_reviewed_at" json:"tax_reviewed_at,omitempty"`
	// Currency holds one table per ISO currency code, as [cash.sweep.currency.USD]; a currency without a table follows Canary's compiled default: USD us_tbill, EUR de_bubill and fr_btf with an etf fallback, GBP uk_tbill, CAD ca_tbill, any other none.
	Currency map[string]protectionCashSweepCurrency `toml:"currency" json:"currency,omitempty"`
}

type protectionCashSweepCurrency struct {
	// Instruments lists what the sweep may buy in this currency from the closed vocabulary us_tbill (USD only), de_bubill and fr_btf (EUR only), uk_tbill (GBP only), ca_tbill (CAD only), etf, or none on its own (default: the currency's compiled declaration).
	Instruments []string `toml:"instruments" json:"instruments"`
	// Fallback is etf or none: the instrument used only after a completed contract search finds no bill line (default etf for EUR, none elsewhere).
	Fallback string `toml:"fallback" json:"fallback,omitempty"`
	// ETFSymbol is the declared ETF's exchange symbol, required when etf is an instrument or the fallback; no default, and until it is written the status names it under needs_your_number.
	ETFSymbol string `toml:"etf_symbol" json:"etf_symbol,omitempty"`
	// ETFExchange is the declared ETF's listing exchange, required with etf_symbol; the pair is resolved to a contract id and matched by it, never by broker text.
	ETFExchange string `toml:"etf_exchange" json:"etf_exchange,omitempty"`
	// KeepCash is this currency's settlement float in its own unit, overriding the bucket's keep_cash: the sweep invests only above it and redeems below it. No compiled default; a sweep currency with neither value holds at needs_your_number.
	KeepCash *float64 `toml:"keep_cash" json:"keep_cash,omitempty"`
	// MinTranche is retired in favour of min_order_notional and kept readable: when written it still raises this currency's smallest buy, in its own unit; absent, it adds nothing.
	MinTranche *float64 `toml:"min_tranche" json:"min_tranche,omitempty"`
	// CashInterestRateUpper is retired and no longer read (owner decision 2026-10-11 14:07 CEST): the sweep's cash rate is the broker's own, from the Flex statement's Interest Details (Tiers) section. Kept readable so an older file still loads; `canary policy check` names it.
	CashInterestRateUpper *float64 `toml:"cash_interest_rate_upper" json:"cash_interest_rate_upper,omitempty"`
	// CashInterestValidThrough is retired with cash_interest_rate_upper and no longer read; kept readable so an older file still loads.
	CashInterestValidThrough policyDate `toml:"cash_interest_valid_through" json:"cash_interest_valid_through,omitempty"`
	// SettlementDays overrides the bill route's settlement lag in payment business days, between 1 and 5 (default: Canary's maintained route, USD bills T+1 and EUR bills T+2, T+1 for trades from 2027-10-11; other currencies have none and hold).
	SettlementDays *int `toml:"settlement_days" json:"settlement_days,omitempty"`
	// SettlementExchange overrides the bill route's broker exchange (default SMART for USD and EUR bills); a bill order on another exchange holds.
	SettlementExchange string `toml:"settlement_exchange" json:"settlement_exchange,omitempty"`
	// SettlementValidThrough optionally ends this currency's settlement route on a date (a TOML date such as 2027-06-30), after which its bill orders hold; omit it, as Canary maintains its default route with its payment calendars.
	SettlementValidThrough policyDate `toml:"settlement_valid_through" json:"settlement_valid_through,omitempty"`
	// MinMaturityDays is the shortest maturity a bill may have when bought and the first rung's target (default 28, the four-week bill).
	MinMaturityDays int `toml:"min_maturity_days" json:"min_maturity_days"`
	// MaxMaturityDays is the longest maturity a bill may have when bought and the last rung's target (default 91, EUR 182; at most 397).
	MaxMaturityDays int `toml:"max_maturity_days" json:"max_maturity_days"`
	// LadderRungs is how many target maturities the ladder spreads evenly from min_maturity_days to max_maturity_days (default 4).
	LadderRungs int `toml:"ladder_rungs" json:"ladder_rungs"`
	// ISINs lists the bills the sweep may buy in EUR, GBP or CAD by ISIN (default empty, which reads universe_unavailable), each of a declared bill instrument: DE de_bubill, FR fr_btf, GB uk_tbill, CA ca_tbill; USD bills come from TreasuryDirect's list instead.
	ISINs []string `toml:"isins" json:"isins,omitempty"`
}

// Currency leveling (internal-docs/design/currency-leveling.md),
// [cash.leveling]. Owner decisions 2026-10-05 21:28 and 22:02 CEST, the
// settings walk-through of 2026-10-06 05:44–06:15 CEST and the
// several-currency plan confirmed 2026-10-06 07:11 CEST: off by default,
// every row live once on (no shadow mode), six settings; interest rates come
// from the broker's statements, not from this file. Every number is read from
// the policy file only; Canary's values exist solely for policy ensure to
// write them, and a missing one holds every currency at needs_your_number.
// One loan's conversions together are held to the order cap in force
// ([order_limits]). Pre-authorisation is out of scope: [cash] pre_authorised
// refuses currency_leveling.
type protectionCurrencyLevelingPolicy struct {
	// Enabled turns currency leveling on (default false; policy ensure writes the table with enabled = false): each currency borrowed beyond trigger_base then gets a proposal you approve, never one sent on its own.
	Enabled bool `toml:"enabled" json:"enabled"`
	// TriggerBase is the band, in base currency at the ledger rate: a currency is repaid only when its trade-date cash is below minus this amount; a smaller loan is left alone. Read from this file only: until it is written leveling holds at needs_your_number (policy ensure writes 10000.0).
	TriggerBase *float64 `toml:"trigger_base" json:"trigger_base,omitempty"`
	// CushionBase is the positive balance, in base currency at the ledger rate, a repaid loan lands at most (between zero and this, never above), and the balance a currency that pays keeps. Read from this file only (policy ensure writes 250.0).
	CushionBase *float64 `toml:"cushion_base" json:"cushion_base,omitempty"`
	// MaxSlippageBP bounds the limit price, in basis points from the live IDEALPRO mid, against the conversion: the preview sends a limit at the mid moved by this much, and holds when the quote is not live and two-sided or its touch already lies beyond it. It is also the price part of a conversion's worst-case cost in the payback test. Read from this file only (policy ensure writes 2.0).
	MaxSlippageBP *float64 `toml:"max_slippage_bp" json:"max_slippage_bp,omitempty"`
	// PaybackDays is how many days a conversion has to earn back its worst-case cost (the commission bound plus the slippage bound) in interest saved, at the rates in the broker's statements: a conversion that would not is not proposed, and between ways to repay a loan the one that saves the most within these days wins. From 1 to 365. Read from this file only (policy ensure writes 30).
	PaybackDays *int `toml:"payback_days" json:"payback_days,omitempty"`
	// Currency holds one table per ISO currency code, as [cash.leveling.currency.USD]; a currency without a table is levelled.
	Currency map[string]protectionCurrencyLevelingCurrency `toml:"currency" json:"currency,omitempty"`
}

type protectionCurrencyLevelingCurrency struct {
	// DeliberateCarry leaves this currency negative on purpose: leveling never repays it or spends from it, whatever the debit (default false).
	DeliberateCarry bool `toml:"deliberate_carry" json:"deliberate_carry"`
}

// The closed instrument vocabulary. A bill instrument belongs to exactly one
// currency; etf and none may be declared for any. An edit can change numbers
// or set none; it cannot add an instrument or a conversion.
const (
	cashSweepInstrumentUSTBill  = "us_tbill"
	cashSweepInstrumentDEBubill = "de_bubill"
	cashSweepInstrumentFRBTF    = "fr_btf"
	cashSweepInstrumentUKTBill  = "uk_tbill"
	cashSweepInstrumentCATBill  = "ca_tbill"
	cashSweepInstrumentETF      = "etf"
	cashSweepInstrumentNone     = "none"

	// cashSweepMaturityCeilingDays bounds max_maturity_days and what counts
	// as a cash equivalent.
	cashSweepMaturityCeilingDays = 397
)

// cashSweepBillCurrency is the one currency a bill instrument may be
// declared for.
var cashSweepBillCurrency = map[string]string{
	cashSweepInstrumentUSTBill:  "USD",
	cashSweepInstrumentDEBubill: "EUR",
	cashSweepInstrumentFRBTF:    "EUR",
	cashSweepInstrumentUKTBill:  "GBP",
	cashSweepInstrumentCATBill:  "CAD",
}

// cashSweepInstrumentAllowed reports whether instrument is in the closed
// vocabulary and may be declared for ccy.
func cashSweepInstrumentAllowed(instrument, ccy string) bool {
	switch instrument {
	case cashSweepInstrumentETF, cashSweepInstrumentNone:
		return true
	}
	want, ok := cashSweepBillCurrency[instrument]
	return ok && want == ccy
}

// defaultCashSweepCurrency is Canary's compiled declaration for ccy (S1, S3,
// O2, O3): bills where a vocabulary issuer exists, none elsewhere.
func defaultCashSweepCurrency(ccy string) protectionCashSweepCurrency {
	c := protectionCashSweepCurrency{MinMaturityDays: 28, MaxMaturityDays: 91, LadderRungs: 4}
	switch ccy {
	case "USD":
		c.Instruments = []string{cashSweepInstrumentUSTBill}
	case "EUR":
		c.Instruments = []string{cashSweepInstrumentDEBubill, cashSweepInstrumentFRBTF}
		c.Fallback = cashSweepInstrumentETF
		c.MaxMaturityDays = 182
	case "GBP":
		c.Instruments = []string{cashSweepInstrumentUKTBill}
	case "CAD":
		c.Instruments = []string{cashSweepInstrumentCATBill}
	default:
		c.Instruments = []string{cashSweepInstrumentNone}
	}
	return c
}

// currency resolves the declaration in force for ccy: the owner's table,
// else the compiled default.
func (p *protectionCashSweepPolicy) currency(ccy string) protectionCashSweepCurrency {
	if p != nil {
		if c, ok := p.Currency[ccy]; ok {
			return c
		}
	}
	return defaultCashSweepCurrency(ccy)
}

// effectiveMode resolves the sweep mode: active only when the file says so,
// shadow otherwise.
func (p *protectionCashSweepPolicy) effectiveMode() string {
	if p != nil && strings.EqualFold(strings.TrimSpace(p.Mode), rpc.CashSweepModeActive) {
		return rpc.CashSweepModeActive
	}
	return rpc.CashSweepModeShadow
}

// enabled reports whether the sweep table is present and switched on.
func (p *protectionCashSweepPolicy) enabled() bool {
	return p != nil && p.Enabled
}

// missingNumbers lists the bucket-level numbers an enabled sweep still needs
// from the owner; every currency holds until they are written.
//
// Every sizing number is read from the file only (owner decision
// 2026-10-05 18:35 CEST): Canary's compiled values exist solely for policy
// ensure to write them (cashSweepWrittenDefaults).
func (p *protectionCashSweepPolicy) missingNumbers() []string {
	if !p.enabled() {
		return nil
	}
	var out []string
	if p.MaxOrderNotional == 0 {
		out = append(out, "max_order_notional")
	}
	for _, f := range []struct {
		key string
		v   *float64
	}{{"max_order_pct_nlv", p.MaxOrderPctNLV}, {"min_order_notional", p.MinOrderNotional}, {"reserve_floor_base", p.ReserveFloorBase}, {"reserve_pct_nlv", p.ReservePctNLV}, {"order_step_base", p.OrderStepBase}} {
		if f.v == nil {
			out = append(out, f.key)
		}
	}
	if p.NoBuyWhileBorrowed == nil {
		out = append(out, "no_buy_while_borrowed")
	}
	return out
}

// keepCash is ccy's settlement float from the file: its own table's
// keep_cash, else the bucket's. False when neither is written.
func (p *protectionCashSweepPolicy) keepCash(ccy string) (float64, bool) {
	if p == nil {
		return 0, false
	}
	if c, ok := p.Currency[ccy]; ok && c.KeepCash != nil {
		return *c.KeepCash, true
	}
	if p.KeepCash != nil {
		return *p.KeepCash, true
	}
	return 0, false
}

// billsExempt reports whether the file exempts the sweep's bill orders from
// the order cap in force ([order_limits]) within the sweep's own cap;
// absent is false.
func (p *protectionCashSweepPolicy) billsExempt() bool {
	return p != nil && p.BillsExemptFromTradingMaxNotional != nil && *p.BillsExemptFromTradingMaxNotional
}

// buyStockOnBorrowedCurrency reports whether a stock add may borrow its own
// currency against the account's other cash; absent is false.
func (p *protectionCashSweepPolicy) buyStockOnBorrowedCurrency() bool {
	return p != nil && p.BuyStockOnBorrowedCurrency != nil && *p.BuyStockOnBorrowedCurrency
}

// noBuyWhileBorrowed reports whether the file holds sweep buys while a
// currency is borrowed. Absent reads false here, but an absent key is a
// missing number that holds the whole sweep first (missingNumbers).
func (p *protectionCashSweepPolicy) noBuyWhileBorrowed() bool {
	return p != nil && p.NoBuyWhileBorrowed != nil && *p.NoBuyWhileBorrowed
}

// cashSweepWrittenDefault is one number policy ensure writes into an owner
// file that lacks it. These values are never read at runtime.
type cashSweepWrittenDefault struct {
	key, value string
}

// cashSweepWrittenDefaults are the owner-approved values (2026-10-05
// 18:35 CEST; no_buy_while_borrowed 21:24 CEST; order_step_base 2026-10-06
// 08:22 CEST) ensure materialises into an existing [cash.sweep].
var cashSweepWrittenDefaults = []cashSweepWrittenDefault{
	{"max_order_notional", "50000.0"},
	{"max_order_pct_nlv", "10.0"},
	{"min_order_notional", "20000.0"},
	{"reserve_floor_base", "10000.0"},
	{"reserve_pct_nlv", "10.0"},
	// Owner decision 2026-10-06 08:22 CEST: size every sweep order on a
	// 1,000 base-currency grid.
	{"order_step_base", "1000.0"},
	{"keep_cash", "5000.0"},
	{"bills_exempt_from_trading_max_notional", "true"},
	// Owner decision 2026-10-05 21:24 CEST: no bill buys while any currency
	// is borrowed.
	{"no_buy_while_borrowed", "true"},
}

// declaresETF reports whether etf is an instrument or the fallback.
func (c protectionCashSweepCurrency) declaresETF() bool {
	return c.Fallback == cashSweepInstrumentETF || slices.Contains(c.Instruments, cashSweepInstrumentETF)
}

// missingNumbers names the currency keys only the owner can write: the
// declared ETF's symbol and exchange (O3). A missing fallback symbol holds
// only the fallback; bills still plan.
func (c protectionCashSweepCurrency) missingNumbers() []string {
	if !c.declaresETF() {
		return nil
	}
	var out []string
	if c.ETFSymbol == "" {
		out = append(out, "etf_symbol")
	}
	if c.ETFExchange == "" {
		out = append(out, "etf_exchange")
	}
	return out
}

// cashSweepCurrencyDefined reports whether the file writes the sweep's
// currency key, at [cash.sweep.currency.<CCY>] or the legacy
// [buckets.cash_sweep.currency.<CCY>].
func cashSweepCurrencyDefined(md *toml.MetaData, ccy, key string) bool {
	return md != nil && (md.IsDefined("cash", "sweep", "currency", ccy, key) || md.IsDefined("buckets", "cash_sweep", "currency", ccy, key))
}

// applyCashSweepDefaults fills the keys a written currency table leaves out
// from that currency's compiled default. An absent table stays absent: it
// follows the compiled default at evaluation and keeps the file's
// fingerprint.
func applyCashSweepDefaults(p *protectionCashSweepPolicy, md *toml.MetaData) {
	if p == nil {
		return
	}
	for ccy, c := range p.Currency {
		d := defaultCashSweepCurrency(ccy)
		defined := func(key string) bool {
			return cashSweepCurrencyDefined(md, ccy, key)
		}
		if !defined("instruments") {
			c.Instruments = d.Instruments
		}
		if !defined("fallback") {
			c.Fallback = d.Fallback
		}
		if !defined("min_maturity_days") {
			c.MinMaturityDays = d.MinMaturityDays
		}
		if !defined("max_maturity_days") {
			c.MaxMaturityDays = d.MaxMaturityDays
		}
		if !defined("ladder_rungs") {
			c.LadderRungs = d.LadderRungs
		}
		p.Currency[ccy] = c
	}
}

// cashSweepETFToken bounds the declared ETF's symbol and exchange to plain
// exchange codes: policy data, never free text.
var cashSweepETFToken = regexp.MustCompile(`^[A-Z0-9][A-Z0-9.]{0,11}$`)

// validateCashSweepPolicy checks the sweep table when it is present. Like the
// governor's, a written value must be well formed even while disabled, so a
// bad number cannot sit dormant behind an enabled/version flip; a number the
// owner has not written yet (max_order_notional, the ETF symbol) is not an
// error but a needs_your_number state.
func validateCashSweepPolicy(prefix string, p *protectionCashSweepPolicy) error {
	if p == nil {
		return nil
	}
	if p.CurrencyPriority != "" && !slices.Contains([]string{rpc.CashSweepPriorityUSDFirst, rpc.CashSweepPriorityBalanced, rpc.CashSweepPriorityEURFirst}, p.CurrencyPriority) {
		return fmt.Errorf("%s.currency_priority must be usd_first, balanced or eur_first", prefix)
	}
	if p.ReserveCushionEUR != nil && (!finiteProtectionOptionPolicyValue(*p.ReserveCushionEUR) || *p.ReserveCushionEUR < 0) {
		return fmt.Errorf("%s.reserve_cushion_eur must be finite and nonnegative", prefix)
	}
	switch strings.ToLower(strings.TrimSpace(p.Mode)) {
	case "", rpc.CashSweepModeShadow, rpc.CashSweepModeActive:
	default:
		return fmt.Errorf("%s.mode %q is invalid; use shadow or active", prefix, p.Mode)
	}
	if !finiteProtectionOptionPolicyValue(p.MaxOrderNotional) || p.MaxOrderNotional < 0 {
		return fmt.Errorf("%s.max_order_notional must be positive", prefix)
	}
	for _, f := range []struct {
		key string
		v   *float64
		max float64
	}{{"min_order_notional", p.MinOrderNotional, math.Inf(1)}, {"reserve_floor_base", p.ReserveFloorBase, math.Inf(1)}, {"keep_cash", p.KeepCash, math.Inf(1)}, {"order_step_base", p.OrderStepBase, math.Inf(1)},
		{"reserve_pct_nlv", p.ReservePctNLV, 100}, {"max_order_pct_nlv", p.MaxOrderPctNLV, 100}} {
		if f.v != nil && (!finiteProtectionOptionPolicyValue(*f.v) || *f.v < 0 || *f.v > f.max) {
			if f.max == 100 {
				return fmt.Errorf("%s.%s must be a percentage from 0 to 100", prefix, f.key)
			}
			return fmt.Errorf("%s.%s must be finite and nonnegative", prefix, f.key)
		}
	}
	if !finiteProtectionOptionPolicyValue(p.MinNetGain) || p.MinNetGain < 0 {
		return fmt.Errorf("%s.min_net_gain must be nonnegative", prefix)
	}
	if p.TaxReviewedAt != "" && !p.TaxReviewedAt.valid() {
		return fmt.Errorf("%s.tax_reviewed_at %q is not a date; write it as 2006-01-02", prefix, string(p.TaxReviewedAt))
	}
	for _, ccy := range slices.Sorted(maps.Keys(p.Currency)) {
		if err := validateCashSweepCurrency(prefix+".currency."+ccy, ccy, p.Currency[ccy]); err != nil {
			return err
		}
	}
	return nil
}

func validateCashSweepCurrency(prefix, ccy string, c protectionCashSweepCurrency) error {
	if len(ccy) != 3 || strings.ToUpper(ccy) != ccy || strings.IndexFunc(ccy, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
		return fmt.Errorf("%s: the table name must be a three-letter ISO currency code in capitals", prefix)
	}
	if len(c.Instruments) == 0 {
		return fmt.Errorf("%s.instruments must name at least one instrument, or none", prefix)
	}
	for i, instrument := range c.Instruments {
		if !cashSweepInstrumentAllowed(instrument, ccy) {
			return fmt.Errorf("%s.instruments[%d] %q is not an instrument for %s; use %s", prefix, i, instrument, ccy, strings.Join(cashSweepInstrumentsFor(ccy), ", "))
		}
		if slices.Contains(c.Instruments[:i], instrument) {
			return fmt.Errorf("%s.instruments lists %q twice", prefix, instrument)
		}
	}
	if slices.Contains(c.Instruments, cashSweepInstrumentNone) && len(c.Instruments) > 1 {
		return fmt.Errorf("%s.instruments: none stands alone", prefix)
	}
	switch c.Fallback {
	case "", cashSweepInstrumentNone:
	case cashSweepInstrumentETF:
		if slices.Contains(c.Instruments, cashSweepInstrumentETF) {
			return fmt.Errorf("%s.fallback = etf repeats an instrument; remove one", prefix)
		}
		if slices.Contains(c.Instruments, cashSweepInstrumentNone) {
			return fmt.Errorf("%s.fallback = etf needs a bill instrument to fall back from", prefix)
		}
	default:
		return fmt.Errorf("%s.fallback %q is invalid; use etf or none", prefix, c.Fallback)
	}
	for _, field := range []struct{ key, value string }{{"etf_symbol", c.ETFSymbol}, {"etf_exchange", c.ETFExchange}} {
		key, value := field.key, field.value
		if value == "" {
			continue
		}
		if !c.declaresETF() {
			return fmt.Errorf("%s.%s is set but etf is neither an instrument nor the fallback", prefix, key)
		}
		if !cashSweepETFToken.MatchString(value) {
			return fmt.Errorf("%s.%s %q must be an exchange code in capitals (letters, digits and dots, at most 12)", prefix, key, value)
		}
	}
	if c.KeepCash != nil && (!finiteProtectionOptionPolicyValue(*c.KeepCash) || *c.KeepCash < 0) {
		return fmt.Errorf("%s.keep_cash must not be negative", prefix)
	}
	if c.SettlementDays != nil && (*c.SettlementDays < 1 || *c.SettlementDays > 5) {
		return fmt.Errorf("%s.settlement_days must be between 1 and 5", prefix)
	}
	if c.SettlementExchange != "" && !cashSweepETFToken.MatchString(c.SettlementExchange) {
		return fmt.Errorf("%s.settlement_exchange must be a broker exchange code", prefix)
	}
	if c.SettlementValidThrough != "" && !c.SettlementValidThrough.valid() {
		return fmt.Errorf("%s.settlement_valid_through must be a date", prefix)
	}
	if c.MinTranche != nil && (!finiteProtectionOptionPolicyValue(*c.MinTranche) || *c.MinTranche <= 0) {
		return fmt.Errorf("%s.min_tranche must be positive", prefix)
	}
	if c.MinMaturityDays < 1 || c.MaxMaturityDays < c.MinMaturityDays || c.MaxMaturityDays > cashSweepMaturityCeilingDays {
		return fmt.Errorf("%s maturities must satisfy 1 <= min_maturity_days <= max_maturity_days <= %d", prefix, cashSweepMaturityCeilingDays)
	}
	if c.LadderRungs < 1 {
		return fmt.Errorf("%s.ladder_rungs must be at least 1", prefix)
	}
	return validateCashSweepISINs(prefix, ccy, c)
}

// cashSweepInstrumentsFor lists the vocabulary a currency may declare.
func cashSweepInstrumentsFor(ccy string) []string {
	var out []string
	for _, instrument := range slices.Sorted(maps.Keys(cashSweepBillCurrency)) {
		if cashSweepBillCurrency[instrument] == ccy {
			out = append(out, instrument)
		}
	}
	return append(out, cashSweepInstrumentETF, cashSweepInstrumentNone)
}

// policyDate is a calendar date the owner writes as a TOML local date
// (2026-09-30) or a quoted one. It is held as YYYY-MM-DD so the policy
// fingerprint never depends on the machine's time zone.
type policyDate string

// UnmarshalTOML accepts a local date or a quoted date; a date with a time of
// day is refused rather than truncated.
func (d *policyDate) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case string:
		*d = policyDate(strings.TrimSpace(x))
		return nil
	case time.Time:
		if h, m, s := x.Clock(); h != 0 || m != 0 || s != 0 || x.Nanosecond() != 0 {
			return fmt.Errorf("%s has a time of day; write the date alone (2006-01-02)", x.Format(time.RFC3339))
		}
		*d = policyDate(x.Format(time.DateOnly))
		return nil
	default:
		return fmt.Errorf("expected a date (2006-01-02), got %T", v)
	}
}

func (d policyDate) valid() bool {
	_, err := time.Parse(time.DateOnly, string(d))
	return err == nil
}
