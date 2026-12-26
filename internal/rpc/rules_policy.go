// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Risk-constitution contract (internal-docs/design/risk-policy.md). policy.snapshot
// is read-only; the four write methods are governance acts, not broker
// writes — they are human-origin-only (originIsHuman), journaled, and none
// of them can touch submit eligibility, blockers, freeze, pins, tokens, or
// any gated broker-write path.

const (
	// MethodRiskPolicySnapshot returns the effective constitution, capital
	// state, drawdown tier, overrides, and sibling-policy
	// pin drift. Works without gateway connectivity (state/config-only;
	// the equity observation degrades to the persisted last reading).
	MethodRiskPolicySnapshot = "policy.snapshot"
	// MethodRiskPolicyCapitalEvent declares a capital fact: deposit,
	// withdrawal, or reconcile attestation. Human-only.
	MethodRiskPolicyCapitalEvent = "policy.capital_event"
	// MethodRiskPolicyOverride grants a one-shot, expiring, single-control
	// override. Human-only.
	MethodRiskPolicyOverride = "policy.override"
	// MethodRiskPolicyResetDrawdown clears a latched drawdown block and
	// re-bases the adjusted peak. Human-only.
	MethodRiskPolicyResetDrawdown = "policy.reset_drawdown"
	// MethodRiskPolicyCorrectPeak lowers a corrupted adjusted peak to an
	// evidence-anchored value without touching the drawdown latch.
	// Corrections may only lower the peak; higher peaks are what the
	// observation path is for. Human-only.
	MethodRiskPolicyCorrectPeak = "policy.correct_peak"
)

// RiskConstitutionFingerprintVersion labels the constitution fingerprint.
// Distinct from the stress threshold policy's risk.StressPolicyFingerprintVersion
// so the two identities can never be conflated in journals.
// RiskConstitutionFingerprintVersion identifies a semantic fingerprint projection.
const RiskConstitutionFingerprintVersion = "risk-constitution-fp-v1"

// Capital-flow and reconciliation source values distinguish declared facts,
// broker-statement evidence, and human or automated reconciliation.
const (
	CapitalFlowSourceDeclared  = "declared"
	CapitalFlowSourceStatement = "statement"
	ReconcileSourceHuman       = "human"
	ReconcileSourceAutomatic   = "automatic"
)

// Risk-policy statuses include absent because the constitution has no embedded
// default; a missing file is disclosed rather than silently substituted.
const (
	RiskPolicyStatusActive = "active"
	RiskPolicyStatusAbsent = "absent"
	RiskPolicyStatusDrift  = "drift"
	RiskPolicyStatusError  = "error"
)

// CapitalEventParams declares one capital fact in base currency.
type CapitalEventParams struct {
	// Type is deposit | withdrawal | reconcile.
	Type string `json:"type"`
	// AmountBase is required for deposit/withdrawal (positive), ignored
	// for reconcile.
	AmountBase float64 `json:"amount_base,omitempty"`
	// EffectiveAt is when the flow hit the account; zero means now. A
	// deposit declared after the peak already reflected it corrects the
	// peak downward (never-inflate discipline).
	EffectiveAt time.Time `json:"effective_at,omitzero"`
	Note        string    `json:"note,omitempty"`
	// Report is required for type reconcile since phase 3a: the recon
	// report id being signed off. The daemon refuses a reconcile whose
	// report is missing, stale, superseded, or carries unresolved
	// exceptions (internal-docs/design/post-trade-truth.md).
	Report string `json:"report,omitempty"`
	// Origin is the write-origin claim; the daemon rejects non-human
	// origins for every risk-policy write.
	Origin string `json:"origin,omitempty"`
}

// OverrideParams grants a one-shot exception against one named control.
type OverrideParams struct {
	// Control is the constitution key being excepted (e.g.
	// "drawdown.warn_consumed_pct").
	Control string `json:"control"`
	Reason  string `json:"reason"`
	// Hours must be positive and at most override.max_duration_hours.
	Hours  int    `json:"hours"`
	Origin string `json:"origin,omitempty"`
}

// CorrectPeakParams repairs a poisoned adjusted peak. Exactly one anchor must
// be chosen: FromStatements re-derives the peak from the retained-statement
// replay (evidence-based), or PeakBase supplies an explicit value. The latch
// is deliberately untouched — clearing it stays reset_drawdown's job.
type CorrectPeakParams struct {
	FromStatements bool    `json:"from_statements,omitempty"`
	PeakBase       float64 `json:"peak_base,omitempty"`
	Reason         string  `json:"reason"`
	Origin         string  `json:"origin,omitempty"`
}

// ResetDrawdownParams clears the latch with a mandatory reason. The reset
// re-bases the adjusted peak to the current observation; reducing declared
// risk capital afterwards is a policy revision, and the result message says
// so.
type ResetDrawdownParams struct {
	Reason string `json:"reason"`
	Origin string `json:"origin,omitempty"`
}

// OverrideRecord is [canaryrpc.OverrideRecord].
type OverrideRecord = canaryrpc.OverrideRecord

// CapitalStateReport is the runtime capital state, evaluated.
type CapitalStateReport struct {
	Tier string `json:"tier"` // ok | warn | block | unknown | unapproved
	// Enforcement echoes the block tier's class so a "block" tier is
	// legible as shadow/advisory until promotion.
	Enforcement string `json:"enforcement"`
	// BoundAccount is the broker account this capital document adopted at its
	// first live observation. The drawdown ladder follows this account, not
	// the session pin: a session connected to a different account or mode
	// reads Tier "unknown" with this field naming the binding, rather than a
	// drawdown computed from one account's equity against another account's
	// peak. Empty until first adoption.
	BoundAccount             string    `json:"bound_account,omitempty"`
	EquityBase               *float64  `json:"equity_base,omitempty"`
	EquityAsOf               time.Time `json:"equity_as_of,omitzero"`
	EquityStale              bool      `json:"equity_stale,omitempty"`
	EffectiveRiskCapitalBase *float64  `json:"effective_risk_capital_base,omitempty"`
	AdjustedPeakBase         *float64  `json:"adjusted_peak_base,omitempty"`
	PeakAsOf                 time.Time `json:"peak_as_of,omitzero"`
	CumExternalFlowsBase     *float64  `json:"cum_external_flows_base,omitempty"`
	DeclaredCumFlowsBase     *float64  `json:"declared_cum_flows_base,omitempty"`
	StatementCumFlowsBase    *float64  `json:"statement_cum_flows_base,omitempty"`
	FlowSource               string    `json:"flow_source,omitempty"` // declared | statement
	DrawdownBase             *float64  `json:"drawdown_base,omitempty"`
	ConsumedPct              *float64  `json:"consumed_pct,omitempty"`
	WarnPct                  *float64  `json:"warn_pct,omitempty"`
	BlockPct                 *float64  `json:"block_pct,omitempty"`
	RemainingToWarnPct       *float64  `json:"remaining_to_warn_pct,omitempty"`
	RemainingToBlockPct      *float64  `json:"remaining_to_block_pct,omitempty"`
	RemainingToBlockBase     *float64  `json:"remaining_to_block_base,omitempty"`
	BlockLatched             bool      `json:"block_latched"`
	LatchedAt                time.Time `json:"latched_at,omitzero"`
	// LatchProvisional marks a latch broker statements have not yet decided:
	// coverage reaching the latch day either dissolves it (a confirmed
	// external flow explains the drop) or promotes it to durable.
	LatchProvisional bool `json:"latch_provisional,omitempty"`
	// LatchConsumedPct is the consumed share at the moment the latch engaged.
	// Disclosed so a later data glitch inflating the live ConsumedPct cannot
	// retroactively misrepresent why the latch fired.
	LatchConsumedPct      *float64  `json:"latch_consumed_pct,omitempty"`
	LastReconciledAt      time.Time `json:"last_reconciled_at,omitzero"`
	LastReconcileReportID string    `json:"last_reconcile_report_id,omitempty"`
	LastReconcileSource   string    `json:"last_reconcile_source,omitempty"` // human | automatic
	ReconcileStale        bool      `json:"reconcile_stale,omitempty"`
	Reasons               []string  `json:"reasons,omitempty"`
	BaseCurrency          string    `json:"base_currency,omitempty"`
}

// PolicyPinStatus compares one constitution inventory pin with the live
// sibling policy identity.
type PolicyPinStatus struct {
	Policy        string `json:"policy"` // rulebook | protection | stress
	PinnedID      string `json:"pinned_id,omitempty"`
	PinnedVersion string `json:"pinned_version,omitempty"`
	LiveID        string `json:"live_id,omitempty"`
	LiveVersion   string `json:"live_version,omitempty"`
	// Status is match | drift | unpinned | unavailable.
	Status string `json:"status"`
}

// RiskPolicyResult is the policy.snapshot payload.
type RiskPolicyResult struct {
	AsOf time.Time `json:"as_of"`
	// Status is the manager state: active | absent | drift | error.
	Status  string `json:"status"`
	Source  string `json:"source,omitempty"` // file | none
	Path    string `json:"path,omitempty"`
	Message string `json:"message,omitempty"`

	PolicyID          string       `json:"policy_id,omitempty"`
	PolicyVersion     int          `json:"policy_version,omitempty"`
	PolicyFingerprint *Fingerprint `json:"policy_fingerprint,omitempty"`

	// Unapproved lists material keys the operator has not chosen; every
	// dependent control renders unapproved until they exist in the file.
	Unapproved []string `json:"unapproved,omitempty"`

	Capital   CapitalStateReport       `json:"capital"`
	Limits    []risk.ConstitutionLimit `json:"limits,omitempty"`
	Overrides []OverrideRecord         `json:"overrides,omitempty"`
	Inventory []PolicyPinStatus        `json:"inventory,omitempty"`
	// SignoffRequired mirrors inventory.require_signoff: when false (the
	// default) the inventory rows are informational disclosure, not blockers.
	SignoffRequired bool `json:"signoff_required,omitempty"`

	InputHealth []SourceHealth `json:"input_health,omitempty"`

	// Review is PolicyReviewUnreviewed while risk-policy.toml is Canary's
	// placeholder template.
	Review string `json:"review,omitempty"`
	// Files reports every policy file Canary reads: the constitution,
	// rulebook-policy.toml, protection-policy.toml and opportunity-policy.toml.
	Files []PolicyFileStatus `json:"files,omitempty"`
	// Plausibility is the policy check (canary policy check): the values
	// read against each other, across files and against the live book.
	Plausibility *PolicyCheckReport `json:"plausibility,omitempty"`
	// MandateRealised is the mandate's capital state and realised figures
	// the plausibility check read, for a CLI that runs the check itself.
	// Daemons before this field leave it empty; the CLI then skips the
	// realised mandate checks and says so.
	MandateRealised *MandateRealisedView `json:"mandate_realised,omitempty"`
	// Effective is every key that governs behaviour, grouped by file and
	// table, with its value in force, source and meaning. Daemons before
	// this field leave it empty; the CLI then reads the files itself.
	Effective *PolicyEffectiveView `json:"effective,omitempty"`
	// OrderLimits is the constitution's [order_limits] in force: the cap
	// every order is judged by and how it is bound (floor, pct_nlv, ceiling
	// or override), or the keys that are missing.
	OrderLimits *risk.OrderLimitsInForce `json:"order_limits,omitempty"`
}

// PolicyFileStatus is one policy file as Canary reads it: where it is, its
// manager's status, whether it is still Canary's unreviewed template, what
// it lacks or carries that Canary leaves to you, and which features stay off
// until you write a number or a decision into it.
type PolicyFileStatus struct {
	Policy        string `json:"policy"`
	Path          string `json:"path,omitempty"`
	Status        string `json:"status"`
	Review        string `json:"review,omitempty"`
	PolicyID      string `json:"policy_id,omitempty"`
	PolicyVersion string `json:"policy_version,omitempty"`
	// Notes: retired keys ignored, keys the file lacks, a pending migration,
	// and recommendations Canary reports but never applies.
	Notes []string `json:"notes,omitempty"`
	// NeedsYourNumber names each feature that stays off until the owner
	// writes a number or a decision into this file.
	NeedsYourNumber []string `json:"needs_your_number,omitempty"`
}

// RiskPolicyWriteResult is [canaryrpc.RiskPolicyWriteResult].
type RiskPolicyWriteResult = canaryrpc.RiskPolicyWriteResult

// MethodRulesSnapshot returns the daily trading-rulebook checklist evaluated
// against the current book. Advisory-only: nothing in this result may alter
// submit eligibility or any gated broker-write path.
const MethodRulesSnapshot = "rules.snapshot"

// RulebookPolicyFingerprintVersion labels the advisory rulebook policy
// fingerprint's JSON projection. Sibling-policy pins compare policy ID and
// version rather than fingerprint keys, and journals remain point-in-time
// records.
const RulebookPolicyFingerprintVersion = "rulebook-fp-v8"

// RulebookPolicyStatusDefault and the related values say which Rulebook
// policy produced a result: the compiled baseline, the owner's file in force,
// an edited file held back for want of a higher policy_version, or an
// unreadable file (the previous policy stays in force).
const (
	RulebookPolicyStatusDefault = "default"
	RulebookPolicyStatusActive  = "active"
	RulebookPolicyStatusDrift   = "drift"
	RulebookPolicyStatusError   = "error"
)

// RulebookPolicyStatus reports the policy behind a Rulebook result and where
// it came from. Overrides lists the keys the owner's file sets; every other
// value is the compiled baseline.
type RulebookPolicyStatus struct {
	Status               string             `json:"status"`
	Source               string             `json:"source"` // compiled-default | file
	Path                 string             `json:"path,omitempty"`
	PolicyID             string             `json:"policy_id"`
	PolicyVersion        int                `json:"policy_version"`
	Fingerprint          Fingerprint        `json:"fingerprint"`
	EffectiveFingerprint Fingerprint        `json:"effective_fingerprint,omitzero"`
	Diagnostics          []PolicyDiagnostic `json:"diagnostics,omitempty"`
	// Overrides lists the keys the file sets. Canary writes every key into
	// the file it materializes, so Missing (keys absent from the file, which
	// follow Canary's defaults) is the list worth reading.
	Overrides []string `json:"overrides,omitempty"`
	Missing   []string `json:"missing,omitempty"`
	// Review is PolicyReviewUnreviewed while the file is Canary's default
	// template that nobody has reviewed yet.
	Review    string    `json:"review,omitempty"`
	LoadedAt  time.Time `json:"loaded_at,omitzero"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	Message   string    `json:"message,omitempty"`
}

// Terminal-evidence status values: the authority in force and the configured
// startup import agree (ok), the import was not applied (import_error), or
// the authority is not attached (unavailable).
const (
	TerminalEvidenceStatusOK          = "ok"
	TerminalEvidenceStatusImportError = "import_error"
	TerminalEvidenceStatusUnavailable = "unavailable"
)

// TerminalEvidenceStatus reports the reviewed terminal/non-reporting issuer
// evidence rules 6-8 use and the optional [rulebook].terminal_evidence_file
// startup import. The committed daemon.db revision is what the rules read;
// an import that cannot be read, is malformed or would roll the authority
// back leaves that revision in force (an explicit empty one when none
// existed) and is reported here instead of stopping the daemon.
type TerminalEvidenceStatus struct {
	Status           string `json:"status"`
	ImportConfigured bool   `json:"import_configured"`
	ImportPath       string `json:"import_path,omitempty"`
	// AuthorityRevision, ReviewedAt and Contracts describe the committed
	// revision in force.
	AuthorityRevision int64     `json:"authority_revision"`
	ReviewedAt        time.Time `json:"reviewed_at,omitzero"`
	Contracts         int       `json:"contracts"`
	// ImportError is why the startup import was not applied.
	ImportError     string    `json:"import_error,omitempty"`
	ImportCheckedAt time.Time `json:"import_checked_at,omitzero"`
	// Message says what is in force and what to do while the import fails.
	Message string `json:"message,omitempty"`
}

// RulesSnapshotParams selects optional evaluation scope. Zero value means the
// full Rulebook checklist over all held names.
type RulesSnapshotParams struct {
	// Symbol narrows per-name offender lists to one underlying; portfolio
	// rules still evaluate portfolio-wide.
	Symbol string `json:"symbol,omitempty"`
}

// EarningsInfo is the per-name earnings context the rules consumed, so
// surfaces can show where each date came from.
type EarningsInfo struct {
	Symbol string `json:"symbol"`
	// Date is the next earnings date in ET (YYYY-MM-DD), empty when unknown.
	Date string `json:"date,omitempty"`
	// TimeOfDay is "amc", "bmo", or "" when unspecified.
	TimeOfDay string `json:"time_of_day,omitempty"`
	// Estimated marks provider-flagged estimated (unconfirmed) dates.
	Estimated bool `json:"estimated,omitempty"`
	// Source is fetched | override | broker_identity | security_type |
	// verified_terminal | unknown. Provider-level provenance lives in Providers;
	// Terminal carries the exact-contract evidence when no future issuer earnings
	// event applies.
	Source string `json:"source"`
	// SecurityType names the held security type when Source is security_type —
	// the canonical spelling of a type that has no issuer earnings at all. It is
	// the whole authority behind that classification, so consumers re-derive the
	// exemption from this field rather than trusting Source alone.
	SecurityType string `json:"security_type,omitempty"`
	// Status is date or a typed unresolved outcome. Conflicting provider
	// dates never populate Date.
	Status string `json:"status,omitempty"`
	// Reason is a stable aggregate explanation such as single_source or
	// conflicting_sources; it never contains provider free text.
	Reason string `json:"reason,omitempty"`
	// ReportedOn is the last published date that has passed, YYYY-MM-DD,
	// when Status is reported: the print is a kept event and the next date is
	// not published yet. Date is then empty.
	ReportedOn string `json:"reported_on,omitempty"`
	// OverrideElapsed is the date of a manual override that has passed,
	// YYYY-MM-DD. An elapsed pin is a print that happened, not the next date:
	// the name is resolved from the providers as if no override were set.
	// It is disclosed here only; no product surface asks for a typed date.
	OverrideElapsed string `json:"override_elapsed,omitempty"`
	// ObservedAt is when the fetched value was last confirmed from the
	// provider; zero for overrides and unknowns.
	ObservedAt time.Time `json:"observed_at,omitzero"`
	Stale      bool      `json:"stale,omitempty"`
	// SessionsUntil counts US equity sessions from today (ET) to Date,
	// inclusive, as the earnings rules read it; absent when Date is empty,
	// behind us or its sessions cannot be counted.
	SessionsUntil *int `json:"sessions_until,omitempty"`
	// Window is the rulebook's own verdict on this date against the
	// pre-earnings window (policy earnings_freeze_sessions): inside or
	// outside. Absent when the date is unknown or stale: no verdict, never
	// outside. Rules 8 and 20 apply the same test.
	Window string `json:"window,omitempty"`
	// Expected is where the next report is expected while no provider gives a
	// current date, estimated from past reports. It can put an earnings rule at
	// watch, never at pass or act.
	Expected *EarningsExpected `json:"expected,omitempty"`
	// ExpectedGap says why a name without a current date has no expected
	// window: no_list, not_listed (on NYSE or Nasdaq), foreign_issuer,
	// no_release or no_last_year (no release for the quarter a year ago).
	ExpectedGap string                 `json:"expected_gap,omitempty"`
	Providers   []EarningsProviderInfo `json:"providers,omitempty"`
	Identity    *EarningsIdentityInfo  `json:"identity,omitempty"`
	Terminal    *EarningsTerminalInfo  `json:"terminal,omitempty"`
}

// EarningsExpected is an estimated window for a name's next report, never an
// announced date. Dates are US Eastern, YYYY-MM-DD.
type EarningsExpected struct {
	// Date is the middle of the estimate: last year's report for the same
	// fiscal quarter plus 52 weeks.
	Date string `json:"date"`
	From string `json:"from"`
	To   string `json:"to"`
	// Open is true from From until the company's report is on file.
	Open bool `json:"open,omitempty"`
	// Overdue is true when the filings read go past To without the report.
	Overdue bool `json:"overdue,omitempty"`
	// Irregular is true when the company's past reports do not keep to a
	// regular date.
	Irregular bool `json:"irregular,omitempty"`
	// Source is sec_filings.
	Source string `json:"source"`
	// FilingsThrough is the newest filing date the estimate has seen.
	FilingsThrough string `json:"filings_through"`
}

// EarningsExpectedSourceSECFilings names the source of an expected window.
const EarningsExpectedSourceSECFilings = "sec_filings"

// Earnings statuses are the closed aggregate/provider outcome vocabulary.
const (
	EarningsStatusDate                    = "date"
	EarningsStatusNoDatePublished         = "no_date_published"
	EarningsStatusReported                = "reported"
	EarningsStatusUnsupportedSecurity     = "unsupported_security"
	EarningsStatusFormatChange            = "format_change"
	EarningsStatusTransportFailure        = "transport_failure"
	EarningsStatusConflictingSources      = "conflicting_sources"
	EarningsStatusNotApplicable           = "not_applicable"
	EarningsStatusTerminalNonReporting    = "terminal_non_reporting"
	EarningsStatusTerminalEvidenceExpired = "terminal_evidence_expired"
)

// EarningsIdentityInfo discloses the independent broker applicability read
// without exposing the held contract ID or raw broker StockType.
type EarningsIdentityInfo struct {
	Outcome              string         `json:"outcome"`
	NotApplicable        bool           `json:"not_applicable,omitempty"`
	AttemptedAt          time.Time      `json:"attempted_at,omitzero"`
	ProofObservedAt      time.Time      `json:"proof_observed_at,omitzero"`
	ProofOutcome         string         `json:"proof_outcome,omitempty"`
	AuthorityRevision    int64          `json:"authority_revision,omitempty"`
	AuthorityFingerprint string         `json:"authority_fingerprint,omitempty"`
	ObservationID        string         `json:"observation_id,omitempty"`
	AuthorityBinding     string         `json:"authority_binding,omitempty"`
	NextAttempt          *time.Time     `json:"next_attempt,omitempty"`
	LastFailure          *SourceFailure `json:"last_failure,omitempty"`
}

// BuildEarningsIdentityAuthorityBinding binds one public earnings projection
// to the exact symbol and opaque proof receipt it describes. The digest exposes
// neither the raw database receipt ID nor broker identity fields; consumers can
// recompute it to reject cross-symbol or cross-proof substitution.
func BuildEarningsIdentityAuthorityBinding(symbol string, identity EarningsIdentityInfo) string {
	if strings.TrimSpace(symbol) == "" || strings.TrimSpace(symbol) != symbol ||
		identity.AuthorityRevision <= 0 || strings.TrimSpace(identity.AuthorityFingerprint) == "" ||
		identity.ProofObservedAt.IsZero() || identity.ProofOutcome != EarningsStatusNotApplicable ||
		strings.TrimSpace(identity.ObservationID) == "" {
		return ""
	}
	payload, err := json.Marshal(struct {
		Kind                 string    `json:"kind"`
		Version              int       `json:"version"`
		Symbol               string    `json:"symbol"`
		AuthorityRevision    int64     `json:"authority_revision"`
		AuthorityFingerprint string    `json:"authority_fingerprint"`
		ProofObservedAt      time.Time `json:"proof_observed_at"`
		ProofOutcome         string    `json:"proof_outcome"`
		ObservationID        string    `json:"observation_id"`
	}{
		Kind: "earnings_identity_authority_binding", Version: 1,
		Symbol: symbol, AuthorityRevision: identity.AuthorityRevision,
		AuthorityFingerprint: identity.AuthorityFingerprint, ProofObservedAt: identity.ProofObservedAt.UTC(),
		ProofOutcome: identity.ProofOutcome, ObservationID: identity.ObservationID,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EarningsTerminalInfo is compiled, reviewed evidence that one exact broker
// contract no longer has a future issuer earnings cycle. It is deliberately
// contract-bound rather than symbol-wide: ticker reuse or a different listing
// must fall back to ordinary provider resolution. RevalidateAfter is a hard
// fail-closed boundary; expired evidence becomes unknown until the catalog is
// reviewed and updated. AuthorityReviewedAt is the monotonic catalog watermark
// that also survives explicit record revocation.
type EarningsTerminalInfo struct {
	ContractConID        int                         `json:"contract_con_id"`
	Issuer               string                      `json:"issuer"`
	CIK                  string                      `json:"cik,omitempty"`
	Classification       string                      `json:"classification"`
	EffectiveDate        string                      `json:"effective_date"`
	VerifiedAt           time.Time                   `json:"verified_at"`
	RevalidateAfter      time.Time                   `json:"revalidate_after"`
	AuthorityRevision    int64                       `json:"authority_revision"`
	AuthorityReviewedAt  time.Time                   `json:"authority_reviewed_at"`
	AuthorityFingerprint string                      `json:"authority_fingerprint"`
	AuthorityBinding     string                      `json:"authority_binding,omitempty"`
	Evidence             []EarningsEvidenceReference `json:"evidence"`
}

// BuildEarningsTerminalAuthorityBinding binds one public terminal projection
// to the exact symbol and contract authority it describes. The digest excludes
// issuer text and evidence prose while retaining every typed field needed to
// reject cross-symbol or cross-contract substitution.
func BuildEarningsTerminalAuthorityBinding(symbol string, terminal EarningsTerminalInfo) string {
	if strings.TrimSpace(symbol) == "" || strings.TrimSpace(symbol) != symbol ||
		terminal.ContractConID <= 0 || terminal.AuthorityRevision <= 0 ||
		strings.TrimSpace(terminal.AuthorityFingerprint) == "" ||
		strings.TrimSpace(terminal.EffectiveDate) == "" ||
		strings.TrimSpace(terminal.Classification) == "" || terminal.VerifiedAt.IsZero() ||
		terminal.AuthorityReviewedAt.IsZero() || terminal.RevalidateAfter.IsZero() {
		return ""
	}
	payload, err := json.Marshal(struct {
		Kind                 string    `json:"kind"`
		Version              int       `json:"version"`
		Symbol               string    `json:"symbol"`
		ContractConID        int       `json:"contract_con_id"`
		AuthorityRevision    int64     `json:"authority_revision"`
		AuthorityFingerprint string    `json:"authority_fingerprint"`
		EffectiveDate        string    `json:"effective_date"`
		VerifiedAt           time.Time `json:"verified_at"`
		AuthorityReviewedAt  time.Time `json:"authority_reviewed_at"`
		RevalidateAfter      time.Time `json:"revalidate_after"`
		Classification       string    `json:"classification"`
	}{
		Kind: "earnings_terminal_authority_binding", Version: 1,
		Symbol: symbol, ContractConID: terminal.ContractConID,
		AuthorityRevision: terminal.AuthorityRevision, AuthorityFingerprint: terminal.AuthorityFingerprint,
		EffectiveDate: terminal.EffectiveDate, VerifiedAt: terminal.VerifiedAt.UTC(),
		AuthorityReviewedAt: terminal.AuthorityReviewedAt.UTC(), RevalidateAfter: terminal.RevalidateAfter.UTC(),
		Classification: terminal.Classification,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EarningsEvidenceReference is one allowlisted primary-source document used
// by the terminal classification. These strings are compiled authority, not
// instructions parsed from live provider content.
type EarningsEvidenceReference struct {
	Authority string `json:"authority"`
	Document  string `json:"document"`
	URL       string `json:"url"`
}

// EarningsProviderInfo is one provider's latest typed outcome. A transport
// failure may coexist with a retained LastGoodDate, but Date is populated only
// when the latest attempt itself returned a usable date.
type EarningsProviderInfo struct {
	Provider     string         `json:"provider"`
	Status       string         `json:"status"`
	Date         string         `json:"date,omitempty"`
	TimeOfDay    string         `json:"time_of_day,omitempty"`
	Estimated    bool           `json:"estimated,omitempty"`
	ObservedAt   time.Time      `json:"observed_at,omitzero"`
	AttemptedAt  time.Time      `json:"attempted_at,omitzero"`
	NextAttempt  *time.Time     `json:"next_attempt,omitempty"`
	LastGoodDate string         `json:"last_good_date,omitempty"`
	LastFailure  *SourceFailure `json:"last_failure,omitempty"`
}

// RulesResult is the rules.snapshot payload. Rows come from the pure
// internal/risk evaluator; this envelope adds provenance and input health.
type RulesResult struct {
	AsOf time.Time `json:"as_of"`
	// Enabled mirrors features.rulebook.enabled; when false Rules is empty
	// and Status says disabled.
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"` // ok | degraded | disabled
	// Rules holds all rows in rulebook order; Ranked holds indexes into
	// Rules sorted hardest-first so renderers agree on ordering without
	// re-deriving it.
	Rules  []risk.RuleRow `json:"rules"`
	Ranked []int          `json:"ranked,omitempty"`
	// SellOnly is the result-level sell-only fact (amendment 17): active
	// while rule 3 (premium budget) or rule 15 (net exposure) is at watch or
	// act, naming those rules. Advisory; it never changes submit eligibility.
	SellOnly risk.RuleSellOnly `json:"sell_only"`
	// BreachCounts summarizes row counts by status for compact surfaces.
	BreachCounts map[string]int `json:"breach_counts,omitempty"`
	// InputHealth is the result-level gate: when positions or account are
	// pending/stale/absent every portfolio-dependent row is unknown, never
	// pass. Canonical snapshots carry exactly one entry for account,
	// positions, earnings, regime_stage, and tape.
	InputHealth []SourceHealth `json:"input_health,omitempty"`
	Earnings    []EarningsInfo `json:"earnings,omitempty"`
	// Policy provenance, mirroring proposals/Stress.
	PolicyID          string       `json:"policy_id"`
	PolicyVersion     int          `json:"policy_version"`
	PolicyFingerprint *Fingerprint `json:"policy_fingerprint,omitempty"`
	// PolicyStatus says whether the thresholds came from the compiled
	// baseline or the owner's file; Policy carries every effective threshold
	// and mode so a reader can show the limits beside the verdicts.
	PolicyStatus *RulebookPolicyStatus `json:"policy_status,omitempty"`
	Policy       *risk.RulebookPolicy  `json:"policy,omitempty"`
	// TerminalEvidence reports the terminal-evidence authority rules 6-8
	// read and whether its configured startup import was applied.
	TerminalEvidence *TerminalEvidenceStatus `json:"terminal_evidence,omitempty"`
	// BaseCurrency scopes every *_base impact figure.
	BaseCurrency string `json:"base_currency,omitempty"`
}
