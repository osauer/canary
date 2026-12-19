// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"time"
)

// Opportunity method names and allowlisted policy, snapshot, action, state,
// position-effect, and risk-change values form a stable wire vocabulary.
const (
	MethodOpportunitiesStatus          = "opportunities.status"
	MethodOpportunitiesSnapshot        = "opportunities.snapshot"
	MethodOpportunitiesRefresh         = "opportunities.refresh"
	MethodOpportunitiesPreviewExercise = "opportunities.preview_exercise"
	MethodOpportunitiesSubmitExercise  = "opportunities.submit_exercise"
	MethodOpportunitiesIgnore          = "opportunities.ignore"

	// OpportunityPolicyFingerprintVersion identifies a semantic fingerprint projection.
	OpportunityPolicyFingerprintVersion = "opportunity-policy-fp-v1"

	OpportunityPolicyStatusActive   = "active"
	OpportunityPolicyStatusDefault  = "default"
	OpportunityPolicyStatusDrift    = "drift"
	OpportunityPolicyStatusError    = "error"
	OpportunityPolicyStatusDisabled = "disabled"

	OpportunitySnapshotKind = "ibkr.opportunity_snapshot"
	// OpportunitySnapshotSchemaVersion identifies a stable wire schema.
	OpportunitySnapshotSchemaVersion = "opportunity-snapshot-v1"
	OpportunityStatusKind            = "ibkr.opportunity_status"

	OpportunityBucketOptionExercise = "option_exercise"

	OpportunityStateGenerated = "generated"
	OpportunityStateBlocked   = "blocked"

	OpportunityActionExercise = "EXERCISE"

	ExerciseActionExercise = 1
	ExerciseActionLapse    = 2

	ExercisePositionEffectClose    = "close"
	ExercisePositionEffectReduce   = "reduce"
	ExercisePositionEffectOpen     = "open"
	ExercisePositionEffectIncrease = "increase"
	ExercisePositionEffectFlip     = "flip"
	ExercisePositionEffectUnknown  = "unknown"

	ExerciseRiskChangeClosed    = "closed"
	ExerciseRiskChangeReduced   = "reduced"
	ExerciseRiskChangeOpened    = "opened"
	ExerciseRiskChangeIncreased = "increased"
	ExerciseRiskChangeFlipped   = "flipped"
	ExerciseRiskChangeUnknown   = "unknown"
)

// OpportunityPolicyStatus reports the loaded policy identity and blockers. A
// status of active is required before absence of blockers is meaningful.
type OpportunityPolicyStatus struct {
	Kind                 string             `json:"kind,omitempty"`
	Status               string             `json:"status"`
	PolicyID             string             `json:"policy_id,omitempty"`
	PolicyVersion        int                `json:"policy_version,omitempty"`
	Profile              string             `json:"profile,omitempty"`
	Fingerprint          Fingerprint        `json:"fingerprint,omitzero"`
	EffectiveFingerprint Fingerprint        `json:"effective_fingerprint,omitzero"`
	Diagnostics          []PolicyDiagnostic `json:"diagnostics,omitempty"`
	Source               string             `json:"source,omitempty"`
	Path                 string             `json:"path,omitempty"`
	// Review is PolicyReviewUnreviewed while the file is Canary's default
	// template that nobody has reviewed yet.
	Review        string           `json:"review,omitempty"`
	LoadedAt      time.Time        `json:"loaded_at,omitzero"`
	LastCheckedAt time.Time        `json:"last_checked_at,omitzero"`
	Message       string           `json:"message,omitempty"`
	Blockers      []TradingBlocker `json:"blockers,omitempty"`
}

// OpportunityStatus combines opportunity-policy and trading readiness. It is
// status evidence only and does not authorize exercise submission.
type OpportunityStatus struct {
	Kind           string                  `json:"kind,omitempty"`
	AsOf           time.Time               `json:"as_of,omitzero"`
	Enabled        bool                    `json:"enabled"`
	HotReload      bool                    `json:"hot_reload"`
	ReloadInterval string                  `json:"reload_interval,omitempty"`
	RefreshCadence string                  `json:"refresh_cadence,omitempty"`
	Policy         OpportunityPolicyStatus `json:"policy"`
	Trading        TradingStatus           `json:"trading"`
	Blocked        bool                    `json:"blocked"`
	Blockers       []TradingBlocker        `json:"blockers,omitempty"`
}

// OpportunitySourceFingerprints carries optional semantic identities for the
// account and position snapshots used to derive an opportunity revision.
type OpportunitySourceFingerprints struct {
	Account   *Fingerprint `json:"account,omitempty"`
	Positions *Fingerprint `json:"positions,omitempty"`
}

// OpportunitySnapshot is one daemon-authored, account-and-mode-scoped revision.
// LoadedFromState identifies retained output; callers must still honor status
// and blockers rather than treating persistence as freshness.
type OpportunitySnapshot struct {
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker        string    `json:"broker,omitempty"`
	Kind          string    `json:"kind"`
	SchemaVersion string    `json:"schema_version"`
	AsOf          time.Time `json:"as_of"`
	Revision      string    `json:"revision"`
	// EffectiveRevision proves equivalence when an existing public revision is retained across a fingerprint-format upgrade.
	EffectiveRevision          string                        `json:"effective_revision,omitempty"`
	AccountID                  string                        `json:"account_id,omitempty"`
	AccountMode                string                        `json:"account_mode,omitempty"`
	PolicyID                   string                        `json:"policy_id,omitempty"`
	PolicyVersion              int                           `json:"policy_version,omitempty"`
	PolicyFingerprint          Fingerprint                   `json:"policy_fingerprint,omitzero"`
	EffectivePolicyFingerprint Fingerprint                   `json:"effective_policy_fingerprint,omitzero"`
	PolicyStatus               OpportunityPolicyStatus       `json:"policy_status"`
	Status                     OpportunityStatus             `json:"status"`
	Trading                    TradingStatus                 `json:"trading"`
	SourceFingerprints         OpportunitySourceFingerprints `json:"source_fingerprints,omitzero"`
	Opportunities              []Opportunity                 `json:"opportunities"`
	Counts                     OpportunityCounts             `json:"counts"`
	Blockers                   []TradingBlocker              `json:"blockers,omitempty"`
	LoadedFromState            bool                          `json:"loaded_from_state,omitempty"`
}

// OpportunityCounts summarizes the opportunities in the enclosing revision.
type OpportunityCounts struct {
	Total                int     `json:"total"`
	Actionable           int     `json:"actionable"`
	Blocked              int     `json:"blocked"`
	OptionExercise       int     `json:"option_exercise"`
	ExpectedGain         float64 `json:"expected_gain,omitempty"`
	ExpectedGainCurrency string  `json:"expected_gain_currency,omitempty"`
}

// Opportunity is an advisory exercise candidate bound to its key and revision.
// It is not a preview token or exercise authorization.
type Opportunity struct {
	Key                      string                        `json:"key"`
	Revision                 string                        `json:"revision"`
	State                    string                        `json:"state"`
	Bucket                   string                        `json:"bucket"`
	Rank                     int                           `json:"rank"`
	Symbol                   string                        `json:"symbol"`
	SecType                  string                        `json:"sec_type"`
	Action                   string                        `json:"action"`
	ExerciseAction           int                           `json:"exercise_action"`
	Quantity                 int                           `json:"quantity"`
	MaxQuantity              int                           `json:"max_quantity"`
	PositionQuantity         float64                       `json:"position_quantity"`
	PositionEffect           string                        `json:"position_effect"`
	UnderlyingQuantityBefore float64                       `json:"underlying_quantity_before"`
	UnderlyingQuantityAfter  float64                       `json:"underlying_quantity_after"`
	UnderlyingShareChange    float64                       `json:"underlying_share_change"`
	PostExerciseRisk         *OpportunityPostExerciseRisk  `json:"post_exercise_risk,omitempty"`
	Contract                 ContractParams                `json:"contract"`
	Instrument               InstrumentID                  `json:"instrument,omitzero"`
	UnderlyingContract       ContractParams                `json:"underlying_contract"`
	ExpectedGain             float64                       `json:"expected_gain,omitempty"`
	ExpectedGainCurrency     string                        `json:"expected_gain_currency,omitempty"`
	RequiredCash             float64                       `json:"required_cash,omitempty"`
	RequiredCashCurrency     string                        `json:"required_cash_currency,omitempty"`
	IntrinsicValue           float64                       `json:"intrinsic_value,omitempty"`
	CloseValue               float64                       `json:"close_value,omitempty"`
	OptionBid                *float64                      `json:"option_bid,omitempty"`
	UnderlyingBid            *float64                      `json:"underlying_bid,omitempty"`
	UnderlyingAsk            *float64                      `json:"underlying_ask,omitempty"`
	Reason                   string                        `json:"reason"`
	Details                  []string                      `json:"details,omitempty"`
	Score                    float64                       `json:"score,omitempty"`
	PolicyID                 string                        `json:"policy_id,omitempty"`
	PolicyVersion            int                           `json:"policy_version,omitempty"`
	PolicyFingerprint        Fingerprint                   `json:"policy_fingerprint,omitzero"`
	SourceFingerprints       OpportunitySourceFingerprints `json:"source_fingerprints,omitzero"`
	Blockers                 []TradingBlocker              `json:"blockers,omitempty"`
	CreatedAt                time.Time                     `json:"created_at,omitzero"`
	// PortfolioGeneration and PortfolioAccount are daemon-only execution
	// authority. They are never serialized into advisory snapshots.
	PortfolioGeneration uint64 `json:"-"`
	PortfolioAccount    string `json:"-"`
}

// OpportunityPostExerciseRisk is advisory context for what exercising a long
// option would do to the underlying stock/ETF exposure. It does not authorize
// or block submit; preview/submit gates remain daemon-owned and broker-gated.
type OpportunityPostExerciseRisk struct {
	Underlying                      string   `json:"underlying,omitempty"`
	BeforeQuantity                  float64  `json:"before_quantity"`
	AfterQuantity                   float64  `json:"after_quantity"`
	ShareChange                     float64  `json:"share_change"`
	PositionEffect                  string   `json:"position_effect,omitempty"`
	RiskChange                      string   `json:"risk_change,omitempty"`
	RiskOpened                      bool     `json:"risk_opened,omitempty"`
	RiskIncreased                   bool     `json:"risk_increased,omitempty"`
	RiskFlipped                     bool     `json:"risk_flipped,omitempty"`
	ProtectionReviewNeeded          bool     `json:"protection_review_needed"`
	ProtectionReviewReason          string   `json:"protection_review_reason,omitempty"`
	ProtectionCoverageState         string   `json:"protection_coverage_state,omitempty"`
	CurrentProtectedQuantity        float64  `json:"current_protected_quantity,omitempty"`
	CurrentUnprotectedQuantity      float64  `json:"current_unprotected_quantity,omitempty"`
	CurrentUnprotectedNotionalBase  *float64 `json:"current_unprotected_notional_base,omitempty"`
	UnprotectedNotionalBaseCurrency string   `json:"unprotected_notional_base_currency,omitempty"`
	WarningCodes                    []string `json:"warning_codes,omitempty"`
}

// OpportunitySnapshotParams controls adapter rendering only; Show does not
// expand daemon authority or eligibility.
type OpportunitySnapshotParams struct {
	Show bool `json:"show,omitempty"`
}

// OpportunityRefreshParams requests recomputation; Show controls rendering.
type OpportunityRefreshParams struct {
	Show bool `json:"show,omitempty"`
}

// OpportunityExercisePreviewParams identifies an exact candidate revision for
// gated broker preview. Origin is audit evidence, not authority by itself.
type OpportunityExercisePreviewParams struct {
	Key       string `json:"key"`
	Revision  string `json:"revision"`
	Quantity  int    `json:"quantity,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
	Origin    string `json:"origin,omitempty"`
}

// OpportunityExercisePreviewResult reports daemon and broker eligibility. The
// raw one-shot token is returned only to the requesting client; TokenID is its
// non-authorizing audit identifier.
type OpportunityExercisePreviewResult struct {
	Accepted              bool             `json:"accepted"`
	Opportunity           Opportunity      `json:"opportunity"`
	PreviewToken          string           `json:"preview_token,omitempty"`
	PreviewTokenID        string           `json:"preview_token_id,omitempty"`
	TokenMinted           bool             `json:"token_minted"`
	PreviewTokenExpiresAt time.Time        `json:"preview_token_expires_at,omitzero"`
	SubmitEligible        bool             `json:"submit_eligible"`
	Blockers              []TradingBlocker `json:"blockers,omitempty"`
	AsOf                  time.Time        `json:"as_of"`
}

// OpportunityExerciseSubmitParams requests gated exercise of an exact revision.
// The daemon revalidates current authority; prior preview is not submit consent.
type OpportunityExerciseSubmitParams struct {
	Key          string `json:"key"`
	Revision     string `json:"revision"`
	Quantity     int    `json:"quantity,omitempty"`
	PreviewToken string `json:"preview_token"`
	TimeoutMs    int    `json:"timeout_ms,omitempty"`
	Origin       string `json:"origin,omitempty"`
}

// OpportunityExerciseSubmitResult reports the terminal outcome of a gated
// submission request. Accepted is false when blockers prevented submission.
type OpportunityExerciseSubmitResult struct {
	Accepted       bool                              `json:"accepted"`
	Opportunity    Opportunity                       `json:"opportunity"`
	Preview        *OpportunityExercisePreviewResult `json:"preview,omitempty"`
	PreviewTokenID string                            `json:"preview_token_id,omitempty"`
	OrderRef       string                            `json:"order_ref,omitempty"`
	Blockers       []TradingBlocker                  `json:"blockers,omitempty"`
	Message        string                            `json:"message,omitempty"`
	AsOf           time.Time                         `json:"as_of"`
}

// OpportunityIgnoreParams dismisses an advisory candidate revision; it does
// not alter positions or broker orders.
type OpportunityIgnoreParams struct {
	Key      string `json:"key"`
	Revision string `json:"revision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// OpportunityIgnoreResult reports whether the advisory dismissal was accepted.
type OpportunityIgnoreResult struct {
	Accepted bool      `json:"accepted"`
	Key      string    `json:"key"`
	Revision string    `json:"revision,omitempty"`
	Message  string    `json:"message,omitempty"`
	AsOf     time.Time `json:"as_of"`
}

// Trade-proposal method names and allowlisted policy, snapshot, bucket, and
// proposal-state values form a stable daemon wire vocabulary.
const (
	MethodAutoTradeStatus        = "auto_trade.status"
	MethodTradeProposalsSnapshot = "trade_proposals.snapshot"
	MethodTradeProposalsRefresh  = "trade_proposals.refresh"
	MethodTradeProposalsPreview  = "trade_proposals.preview"
	MethodTradeProposalsSubmit   = "trade_proposals.submit"
	MethodTradeProposalsIgnore   = "trade_proposals.ignore"
	// MethodTradeProposalsVeto stops a pending pre-authorised submission for
	// one proposal key. Human-terminal and paired-device origins only.
	MethodTradeProposalsVeto = "trade_proposals.veto"
	// MethodTradeProposalsVetoWindow applies the same veto with a required
	// notice identity and deadline. Older daemons must refuse the method,
	// never silently discard notification authority fields.
	MethodTradeProposalsVetoWindow = "trade_proposals.veto_window"
	// MethodTradeProposalsRequestStop asks the proposal engine to generate a
	// protective trailing-stop proposal for one named position now. It is a
	// generation verb: the result flows into the ordinary preview/submit gates.
	MethodTradeProposalsRequestStop = "trade_proposals.request_stop"
	// MethodTradeProposalsReducePreview starts a discretionary, user-initiated
	// partial close of an existing
	// holding by a chosen percentage. Unlike the daemon-generated proposals
	// above (keyed by key+revision), it acts directly on a live position, so
	// it carries no proposal key. It reuses the gated order preview/place
	// path and is always close/reduce-only.
	MethodTradeProposalsReducePreview = "trade_proposals.reduce_preview"
	MethodTradeProposalsReduceSubmit  = "trade_proposals.reduce_submit"
	// MethodTradeProposalsReducePortfolioPreview starts the one-tap risk-off
	// sweep: a proportional trim of the
	// whole book by a chosen percentage. It enumerates every eligible position
	// and drives each leg through the same gated order path as the single-position
	// reduce, best-effort. Protective hedges are excluded unless opted in.
	MethodTradeProposalsReducePortfolioPreview = "trade_proposals.reduce_portfolio_preview"
	MethodTradeProposalsReducePortfolioSubmit  = "trade_proposals.reduce_portfolio_submit"

	// ProtectionPolicyFingerprintVersion identifies a semantic fingerprint projection.
	ProtectionPolicyFingerprintVersion = "protection-policy-fp-v1"

	ProtectionPolicyStatusActive   = "active"
	ProtectionPolicyStatusDefault  = "default"
	ProtectionPolicyStatusDrift    = "drift"
	ProtectionPolicyStatusError    = "error"
	ProtectionPolicyStatusDisabled = "disabled"

	TradeProposalSnapshotKind = "ibkr.trade_proposal_snapshot"
	// TradeProposalSnapshotSchemaVersion identifies the account-and-mode-scoped
	// snapshot schema. Persisted snapshots without concrete scope fail closed.
	TradeProposalSnapshotSchemaVersion = "trade-proposal-snapshot-v2"

	TradeProposalBucketThetaHygiene     = "theta_hygiene"
	TradeProposalBucketRiskReduction    = "risk_reduction"
	TradeProposalBucketTrailingStop     = "trailing_stop"
	TradeProposalBucketOptionLossExit   = "option_loss_exit"
	TradeProposalBucketOptionExitReview = "option_exit_review"
	// TradeProposalBucketOptionExpiryClose closes an in-the-money standalone
	// long option inside the Rulebook's expiry window (runway_act_dte) as a
	// full DAY patient limit, so nothing is exercised by accident. It is not
	// pre-authorisable.
	TradeProposalBucketOptionExpiryClose = "option_expiry_close"
	// TradeProposalBucketStrategyExit evaluates a multi-leg unit as one virtual
	// position: net premium paid against net close value at fresh quotes.
	TradeProposalBucketStrategyExit = "strategy_exit"
	// TradeProposalBucketBudgetReduction reduces long option premium to the
	// declared share of the risk constitution's declared risk capital while
	// the drawdown brake is engaged. Rows are close-or-reduce only; in shadow
	// mode they are listed and journaled but never previewable or submittable.
	TradeProposalBucketBudgetReduction = "budget_reduction"
	// TradeProposalBucketMandateReduction is the forced reduction of the
	// mandate risk budget (owner decision 2026-10-14 06:26 CEST, "Protection
	// that acts"): on a budget breach, one reduce-only batch sized back to
	// budget, largest risk contributor first, every row NeverSkipVeto. Rows
	// exist whenever the risk constitution carries [mandate] and the verdict
	// reads reduce, or over on two consecutive fresh verdicts; the daemon
	// places them only when the owner lists mandate_reduction under
	// [authority].pre_authorised.
	TradeProposalBucketMandateReduction = "mandate_reduction"
	// TradeProposalBucketCoreRebalance is the core sleeve's monthly row
	// (internal-docs/design/core-sleeve.md, phase 2): one buy, sell or
	// sale to zero of the core's contract toward the month's frozen target,
	// served while the core is live for the owner's device confirmation.
	// Never pre-authorisable; a buy passes under its own typed exception
	// to close_reduce_only, bound to the row's contract and sized quantity.
	TradeProposalBucketCoreRebalance = "core_rebalance"
	// TradeProposalBucketStrategyRebalance is the monthly row of every
	// other live register entry (internal-docs/design/strategy-register.md,
	// [mandate.strategies.<id>]): the core's row terms on the entry's own
	// line, keyed by the entry's id and sleeve. Never pre-authorisable; a
	// buy passes under the same typed exception, bound to the row.
	TradeProposalBucketStrategyRebalance = "strategy_rebalance"

	// BudgetReductionModeShadow and BudgetReductionModeActive are the two
	// governor modes. Shadow is the policy default.
	BudgetReductionModeShadow = "shadow"
	BudgetReductionModeActive = "active"
	// BudgetBasisDeclaredRiskCapital and BudgetBasisRulebook name what the
	// governor measures against: the owner's caps as shares of the risk
	// constitution's declared risk capital, or the Rulebook's own limits as
	// shares of NLV (the per-line premium act level and rule 3's premium
	// budget).
	BudgetBasisDeclaredRiskCapital = "declared_risk_capital"
	BudgetBasisRulebook            = "rulebook"

	TradeProposalStateGenerated = "generated"
	TradeProposalStateBlocked   = "blocked"

	// TradeProposalAutomaticPending and the states that follow belong to
	// the automatic submission record of a pre-authorised bucket: pending
	// waits for the veto window; deferred was refused by trading.freeze
	// alone and resubmits once the freeze lifts while its revision is
	// current; submitting has persisted its intent and is at the broker; the
	// remaining four are terminal for that key and revision.
	TradeProposalAutomaticPending    = "pending"
	TradeProposalAutomaticDeferred   = "deferred"
	TradeProposalAutomaticSubmitting = "submitting"
	TradeProposalAutomaticVetoed     = "vetoed"
	TradeProposalAutomaticSubmitted  = "submitted"
	TradeProposalAutomaticSuperseded = "superseded"
	TradeProposalAutomaticFailed     = "failed"
)

// TradeProposalAutomatic reports whether the daemon will place this proposal
// itself under the protection policy's pre_authorised list, and the state of
// that automatic submission for this key and revision. PreAuthorised is the
// policy fact; State and the timestamps are the durable record, absent until
// an unblocked proposal creates one. It is read-only on every surface.
type TradeProposalAutomatic struct {
	PreAuthorised bool `json:"pre_authorised"`
	// Bucket is the pre-authorised bucket identifier the policy names
	// (trailing_stop, option_loss_exit, option_profit_trail,
	// budget_reduction, mandate_reduction, cash_sweep); empty for a proposal
	// outside that vocabulary.
	Bucket    string    `json:"bucket,omitempty"`
	State     string    `json:"state,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// NoticeID identifies this veto clock, surviving routine re-sizing and
	// session deferral but changing when a new full window is required.
	NoticeID string `json:"notice_id,omitempty"`
	// SubmitAt is when the daemon submits unless vetoed first; it equals the
	// creation time when the drawdown brake latch skipped the window.
	SubmitAt    time.Time `json:"submit_at,omitzero"`
	NoticedAt   time.Time `json:"noticed_at,omitzero"`
	VetoedAt    time.Time `json:"vetoed_at,omitzero"`
	SubmittedAt time.Time `json:"submitted_at,omitzero"`
	// OrderReference is the journaled order reference once submitted.
	OrderReference     string `json:"order_reference,omitempty"`
	Reason             string `json:"reason,omitempty"`
	LatchSkippedWindow bool   `json:"latch_skipped_window,omitempty"`
	VetoWindow         string `json:"veto_window,omitempty"`
	// DeferredAt is when trading.freeze first deferred the submission;
	// ResubmitAt is the earliest resubmission once the freeze is lifted.
	DeferredAt time.Time `json:"deferred_at,omitzero"`
	ResubmitAt time.Time `json:"resubmit_at,omitzero"`
	// HeldAt is when the settling rule began holding a due submission behind
	// a hand order placed or modified after the record was created that is
	// still working at the broker; Reason says why. The veto window is not
	// restarted by the hold.
	HeldAt time.Time `json:"held_at,omitzero"`
}

// TradeProposalVetoParams stops the pending automatic submission for one
// proposal key. Origin must be a human origin; agent and missing origins are
// refused. The veto holds for the key until its revision changes.
// NoticeID and VetoUntil are optional together: notification requests bind to
// that stored window and must reach the atomic mutation before the deadline.
// A batch's earliest deadline may precede this row's own SubmitAt. An exact
// retry of an already-persisted veto acknowledges it without another mutation.
type TradeProposalVetoParams struct {
	Key       string    `json:"key"`
	Revision  string    `json:"revision,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Origin    string    `json:"origin,omitempty"`
	NoticeID  string    `json:"notice_id,omitempty"`
	VetoUntil time.Time `json:"veto_until,omitzero"`
}

// TradeProposalVetoResult reports whether the veto took effect and the
// resulting automatic record.
type TradeProposalVetoResult struct {
	Accepted  bool                    `json:"accepted"`
	Key       string                  `json:"key"`
	Revision  string                  `json:"revision,omitempty"`
	State     string                  `json:"state,omitempty"`
	Message   string                  `json:"message,omitempty"`
	Automatic *TradeProposalAutomatic `json:"automatic,omitempty"`
	AsOf      time.Time               `json:"as_of"`
}

// ProtectionPolicyStatus reports the loaded policy identity and blockers.
type ProtectionPolicyStatus struct {
	Kind                 string      `json:"kind,omitempty"`
	Status               string      `json:"status"`
	PolicyID             string      `json:"policy_id,omitempty"`
	PolicyVersion        int         `json:"policy_version,omitempty"`
	Profile              string      `json:"profile,omitempty"`
	Fingerprint          Fingerprint `json:"fingerprint,omitzero"`
	EffectiveFingerprint Fingerprint `json:"effective_fingerprint,omitzero"`
	Source               string      `json:"source,omitempty"`
	Path                 string      `json:"path,omitempty"`
	// Review is PolicyReviewUnreviewed while the file is Canary's default
	// template that nobody has reviewed yet; empty once the owner has.
	Review        string    `json:"review,omitempty"`
	LoadedAt      time.Time `json:"loaded_at,omitzero"`
	LastCheckedAt time.Time `json:"last_checked_at,omitzero"`
	Message       string    `json:"message,omitempty"`
	// AutomationPaused says pre-authorised submission is paused because the
	// file drifted or cannot be read. Proposals keep coming from the policy
	// in force and stay previewable and submittable by hand.
	AutomationPaused bool             `json:"automation_paused,omitempty"`
	Blockers         []TradingBlocker `json:"blockers,omitempty"`
}

// PolicyReviewUnreviewed marks a policy file that is still Canary's default
// template: the values are Canary's, not yet the owner's.
const PolicyReviewUnreviewed = "unreviewed"

// AutoTradeStatus combines proposal generation and trading readiness. It is
// observational and does not itself authorize a broker write.
type AutoTradeStatus struct {
	Kind             string                 `json:"kind,omitempty"`
	AsOf             time.Time              `json:"as_of,omitzero"`
	Trading          TradingStatus          `json:"trading"`
	ProposalsEnabled bool                   `json:"proposals_enabled"`
	FastPathEnabled  bool                   `json:"fast_path_enabled"`
	HotReload        bool                   `json:"hot_reload"`
	ReloadInterval   string                 `json:"reload_interval,omitempty"`
	ProposalCadence  string                 `json:"proposal_cadence,omitempty"`
	Policy           ProtectionPolicyStatus `json:"policy"`
	// PreAuthorised lists the buckets the active protection policy lets the
	// daemon submit itself; VetoWindow is the wait between notice and
	// submission; AutomaticPending counts records waiting in that window.
	PreAuthorised []string `json:"pre_authorised,omitempty"`
	// PreAuthorisedDisarmed lists the buckets the policy file names while
	// nothing is armed: the daemon sends none of them, their rows wait for
	// the owner, and PreAuthorised is empty.
	PreAuthorisedDisarmed []string         `json:"pre_authorised_disarmed,omitempty"`
	VetoWindow            string           `json:"veto_window,omitempty"`
	AutomaticPending      int              `json:"automatic_pending"`
	Blocked               bool             `json:"blocked"`
	Blockers              []TradingBlocker `json:"blockers,omitempty"`
	// AutomaticDeferred counts records trading.freeze deferred; each
	// resubmits once the freeze lifts while its revision is current.
	AutomaticDeferred int `json:"automatic_deferred,omitempty"`
}

// TradeProposalSourceFingerprints identifies the snapshots used to derive a
// proposal revision. Nil members mean that source supplied no identity.
type TradeProposalSourceFingerprints struct {
	Account           *Fingerprint `json:"account,omitempty"`
	Positions         *Fingerprint `json:"positions,omitempty"`
	Rulebook          *Fingerprint `json:"rulebook,omitempty"`
	EffectiveRulebook Fingerprint  `json:"effective_rulebook,omitzero"`
	Regime            *Fingerprint `json:"regime,omitempty"`
	MarketEvents      *Fingerprint `json:"market_events,omitempty"`
}

// TradeProposalSnapshot is one daemon-authored, account-and-mode-scoped
// revision. LoadedFromState does not imply that the snapshot is fresh.
type TradeProposalSnapshot struct {
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker string `json:"broker,omitempty"`
	// PlanningEvidence binds the original complete book to a read-only portfolio
	// plan. Old persisted generations have no evidence and cannot admit additions.
	PlanningEvidence          string                `json:"planning_evidence,omitempty"`
	PlanningAuthority         *AccountDataAuthority `json:"planning_authority,omitempty"`
	PlanningPolicyFingerprint string                `json:"planning_policy_fingerprint,omitempty"`
	Kind                      string                `json:"kind"`
	SchemaVersion             string                `json:"schema_version"`
	AsOf                      time.Time             `json:"as_of"`
	// Revision binds the whole list. Preview, submit and ignore take a row's
	// own revision (TradeProposal.Revision), which a neighbour's change leaves standing.
	Revision string `json:"revision"`
	// EffectiveRevision proves equivalence when an existing public revision is retained across a fingerprint-format upgrade.
	EffectiveRevision          string                          `json:"effective_revision,omitempty"`
	AccountID                  string                          `json:"account_id,omitempty"`
	AccountMode                string                          `json:"account_mode,omitempty"`
	PolicyID                   string                          `json:"policy_id,omitempty"`
	PolicyVersion              int                             `json:"policy_version,omitempty"`
	PolicyFingerprint          Fingerprint                     `json:"policy_fingerprint,omitzero"`
	EffectivePolicyFingerprint Fingerprint                     `json:"effective_policy_fingerprint,omitzero"`
	PolicyStatus               ProtectionPolicyStatus          `json:"policy_status"`
	AutoTrade                  AutoTradeStatus                 `json:"auto_trade"`
	Trading                    TradingStatus                   `json:"trading"`
	SourceFingerprints         TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	MarketEvents               *MarketEventsResult             `json:"market_events,omitempty"`
	Proposals                  []TradeProposal                 `json:"proposals"`
	// IndexLoss is served, never persisted: the mandate's index stress on
	// the book now and with every actionable row (no blockers, not shadow,
	// not a stop or trail, not a cash or currency row) filled together;
	// BaseCurrency names its currency.
	IndexLoss    *IndexLoss `json:"index_loss,omitempty"`
	BaseCurrency string     `json:"base_currency,omitempty"`
	// OptionHedges lists the held long options the exit engine holds as
	// portfolio protection. They are standing facts, not work: no exit rule
	// applies to them and no order follows from them. A hedge the whole-book
	// classifier measures as directional leaves this list and appears as an
	// exit review among Proposals instead.
	OptionHedges []OptionHedge       `json:"option_hedges,omitempty"`
	Counts       TradeProposalCounts `json:"counts"`
	// BudgetReduction is the premium budget governor's typed status for this
	// generation: why it generated nothing, or what it measured. Absent when
	// the bucket is not enabled in the protection policy.
	BudgetReduction *TradeProposalBudgetStatus `json:"budget_reduction,omitempty"`
	// MandateReduction is the mandate's forced reduction for this
	// generation: the verdict it read, whether it proposed, held or withdrew
	// rows, and the batch. Absent while the constitution carries no [mandate].
	MandateReduction *TradeProposalMandateStatus `json:"mandate_reduction,omitempty"`
	// CoreRebalance is the core sleeve's row status for this generation.
	// Absent while the constitution carries no [mandate.core].
	CoreRebalance *TradeProposalCoreStatus `json:"core_rebalance,omitempty"`
	// StrategyRebalance is every other register entry's row status for this
	// generation, by id; absent while the register carries no other entry.
	StrategyRebalance []TradeProposalCoreStatus `json:"strategy_rebalance,omitempty"`
	Blockers          []TradingBlocker          `json:"blockers,omitempty"`
	LoadedFromState   bool                      `json:"loaded_from_state,omitempty"`
	// CashSweep is the cash sweep's typed status for this generation: per
	// currency, the band figures and why it invests, redeems, holds or
	// generates nothing. Absent while the bucket is not enabled.
	CashSweep *TradeProposalCashSweepStatus `json:"cash_sweep,omitempty"`
	// CurrencyLeveling is currency leveling's typed status for this
	// generation: per currency, the trade-date cash and why it converts,
	// holds or stays. Absent while the bucket is not enabled.
	CurrencyLeveling *TradeProposalCurrencyLevelingStatus `json:"currency_leveling,omitempty"`
}

// Budget governor states. The first four explain an empty generation; the
// last three describe a measurement.
const (
	BudgetStateConstitutionUnapproved = "constitution_unapproved"
	BudgetStateEnforcementShadow      = "enforcement_shadow"
	BudgetStateNotLatched             = "not_latched"
	BudgetStateCurrencyMismatch       = "currency_mismatch"
	BudgetStateUnmeasurable           = "unmeasurable"
	BudgetStateWithinBudget           = "within_budget"
	BudgetStateOverBudget             = "over_budget"
	BudgetStateAccountUnavailable     = "account_unavailable"
	// BudgetStateNeedsYourNumber: the bucket is enabled but a number only the
	// owner can choose (a cap or the order size) is not written yet, so the
	// governor stays off and names what it needs.
	BudgetStateNeedsYourNumber = "needs_your_number"
)

// TradeProposalBudgetStatus is the premium budget governor's account of one
// generation. Money fields are base currency; nil means unavailable, never
// zero. Rows counts the proposals the governor emitted in this generation.
type TradeProposalBudgetStatus struct {
	Mode   string `json:"mode"`
	Shadow bool   `json:"shadow"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Basis says which limits were measured (BudgetBasis*).
	Basis string `json:"basis"`
	// Rulebook basis: the limits as shares of NLV — the per-line act level
	// and rule 3's premium budget of the regime set in force (the total pass
	// triggers at its act level and cuts back to its watch level) — the
	// account values they were measured against, the book's premium at risk
	// as a share of NLV, and the premium at risk above the watch level once
	// the act level is reached. Available funds are context only.
	PerLinePctOfNLV       float64  `json:"per_line_pct_of_nlv,omitempty"`
	PremiumBudgetWatchPct float64  `json:"premium_budget_watch_pct,omitempty"`
	PremiumBudgetActPct   float64  `json:"premium_budget_act_pct,omitempty"`
	PremiumBudgetSet      string   `json:"premium_budget_set,omitempty"`
	PremiumPctOfNLV       *float64 `json:"premium_pct_of_nlv,omitempty"`
	NLVBase               *float64 `json:"nlv_base,omitempty"`
	AvailableFundsBase    *float64 `json:"available_funds_base,omitempty"`
	PremiumExcessBase     *float64 `json:"premium_excess_base,omitempty"`
	// The caps as written in the protection policy.
	PremiumAtRiskPctOfRiskCapital float64 `json:"premium_at_risk_pct_of_risk_capital"`
	PerLinePctOfRiskCapital       float64 `json:"per_line_pct_of_risk_capital"`
	// What the governor measured, once the gates are open.
	DeclaredRiskCapitalBase  *float64 `json:"declared_risk_capital_base,omitempty"`
	MeasuredPremiumBase      *float64 `json:"measured_premium_base,omitempty"`
	MeasuredPctOfRiskCapital *float64 `json:"measured_pct_of_risk_capital,omitempty"`
	TotalExcessBase          *float64 `json:"total_excess_base,omitempty"`
	// IncludedLegs were measured; ProtectionLegs were left out as protection;
	// ExcludedLegs had no base market value and could not be measured.
	IncludedLegs   int    `json:"included_legs"`
	ProtectionLegs int    `json:"protection_legs"`
	ExcludedLegs   int    `json:"excluded_legs"`
	Rows           int    `json:"rows"`
	BaseCurrency   string `json:"base_currency,omitempty"`
	// ShadowReason is empty: since the review gate's removal (owner
	// decision 2026-09-30 12:35 CEST) Mode alone explains Shadow. It stays
	// for readers of the earlier contract.
	ShadowReason string `json:"shadow_reason,omitempty"`
	// RulebookReview names, under basis rulebook, the review state of the
	// Rulebook policy the governor sells against (BudgetRulebook*). It is
	// advisory: the configured mode applies in every state, and each row
	// carries the matching detail line unless the state is reviewed.
	RulebookReview string `json:"rulebook_review,omitempty"`
	// Candidates are the lines the total pass sells from, in its order, at
	// most three; Plan is every order the measurement needs across cycles
	// (amendment 2026-09-30). RankingWithoutRulebook says no current
	// Rulebook result was held, so no line was credited with relief.
	Candidates             []TradeProposalBudgetCandidate `json:"candidates,omitempty"`
	Plan                   []TradeProposalBudgetPlanOrder `json:"plan,omitempty"`
	RankingWithoutRulebook bool                           `json:"ranking_without_rulebook,omitempty"`
}

// The review states rulebook_review reports under basis rulebook: an owner
// file in force, read cleanly, without Canary's review marker (reviewed);
// the file still carries Canary's defaults (unreviewed); no file, so the
// compiled baseline applies (no_file); the file on disk is not the one in
// force (drift); or it could not be read (error). Advisory since owner
// decision 2026-09-30 12:35 CEST: none of them holds the governor back.
const (
	BudgetRulebookReviewed   = "reviewed"
	BudgetRulebookUnreviewed = "unreviewed"
	BudgetRulebookNoFile     = "no_file"
	BudgetRulebookDrift      = "drift"
	BudgetRulebookError      = "error"
)

// TradeProposalBudgetCandidate is one line the governor's total pass may
// sell, ranked by what the sale fixes: the open Rulebook rules it relieves,
// then its time-value share, then its unrealised loss, then its value.
type TradeProposalBudgetCandidate struct {
	Rank int `json:"rank"`
	// Contract carries the display fields: con_id, symbol, sec_type, expiry,
	// strike and right.
	Contract      ContractParams `json:"contract"`
	Contracts     int            `json:"contracts"`
	UnitValueBase float64        `json:"unit_value_base"`
	// Relief lists the Rulebook rules at watch or act (1, 2, 4, 5, 13, 16,
	// 18) on which this line or its issuer is an offender, in rulebook order.
	Relief []string `json:"relief,omitempty"`
	// TimeValuePct is extrinsic value as a percent of the line's value; nil
	// when the underlying price or the mark is missing.
	TimeValuePct      *float64 `json:"time_value_pct,omitempty"`
	UnrealizedPnLBase *float64 `json:"unrealized_pnl_base,omitempty"`
	// Why is the ranking in one line, e.g. "offends 3 open rules; 51% time
	// value; unrealised −2.1k".
	Why string `json:"why"`
}

// TradeProposalBudgetPlanOrder is one order of the governor's plan. Cycle 1
// is this refresh; 2 and later are the remainder max_order_notional holds
// back, which each later cycle re-measures from the position as it then is.
type TradeProposalBudgetPlanOrder struct {
	// Rank is the line's place in the candidate ranking; the plan lists one
	// line's orders together, lines in rank order.
	Rank       int            `json:"rank"`
	Contract   ContractParams `json:"contract"`
	Contracts  int            `json:"contracts"`
	RaisesBase float64        `json:"raises_base"`
	Cycle      int            `json:"cycle"`
}

// Mandate reduction states (TradeProposalMandateStatus.State).
const (
	// MandateReductionNoVerdict: [mandate] is written but no verdict has been
	// measured for the policy in force yet.
	MandateReductionNoVerdict = "no_verdict"
	// MandateReductionUnknown: the verdict cannot be measured (or is too old
	// to trust); nothing is sized blind. Standing rows are held, not sent.
	MandateReductionUnknown = "unknown"
	// MandateReductionBookChanged: the held positions differ from the book
	// the verdict measured (a fill, a hand trade); nothing is sized on it.
	// Standing rows are held until a verdict on the book as it is.
	MandateReductionBookChanged = "book_changed"
	// MandateReductionWithin: the risk is within budget; unsent rows were
	// withdrawn, orders already at the broker are untouched.
	MandateReductionWithin = "within"
	// MandateReductionWatching: one verdict read over; a second consecutive
	// one starts the batch.
	MandateReductionWatching = "watching"
	// MandateReductionReducing: the batch is proposed.
	MandateReductionReducing = "reducing"
	// MandateReductionHeld: standing rows wait for a fresh verdict.
	MandateReductionHeld = "held"
	// MandateReductionNothingReducible: the verdict calls for a reduction,
	// but no leg can be reduced (every candidate is protection, part of a
	// multi-leg unit, ignored, or not held any more).
	MandateReductionNothingReducible = "nothing_reducible"
)

// Mandate reduction phases: why a row is in the batch.
const (
	// MandatePhaseExpiry: an in-the-money long option within three sessions
	// of expiry whose exercise would put the book over budget; reduced first.
	MandatePhaseExpiry = "expiry"
	// MandatePhaseGap: a leg of an underlying whose one-name gap loss is over
	// its cap.
	MandatePhaseGap = "gap"
	// MandatePhasePremium: the premium at risk left, cheapest relief first
	// (the most of the loss measure per unit of value given up), until the
	// loss measure fits the loss room (owner
	// 2026-10-27 19:50 CET and 2026-11-03 10:51 CET).
	MandatePhasePremium = "premium"
	// MandatePhaseHedge: the buy-back of a held index hedge that has passed
	// neutral as what it hedged went; it keeps its own veto clock, outside the
	// batch's send order.
	MandatePhaseHedge = "hedge"
	// MandatePhaseRisk: the largest contributor to the simulated variance,
	// the phase of batches sized before the loss measure headlined; kept for
	// rows a reader may still hold.
	MandatePhaseRisk = "risk"
	// MandatePhaseStop: the largest contributor left in the owner's sleeve,
	// cut for the sleeve's own drawdown stop while the book is inside the
	// budget (mandate-risk-budget.md, "The forced reduction").
	MandatePhaseStop = "stop"
)

// TradeProposalMandateStatus is the mandate's forced reduction, one
// generation: the verdict it was sized on, the target, the batch and what
// happened to standing rows. Money is base currency a year.
type TradeProposalMandateStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// VerdictStatus, VerdictAt and VerdictFingerprint identify the verdict
	// the batch was sized on (the standing one while rows are held).
	VerdictStatus      string    `json:"verdict_status,omitempty"`
	VerdictAt          time.Time `json:"verdict_at,omitzero"`
	VerdictFingerprint string    `json:"verdict_fingerprint,omitempty"`
	// ConsecutiveOver counts the consecutive scheduled verdicts, at least
	// five minutes apart, reading over or reduce; the batch starts at two,
	// or at one for a gap-cap breach.
	ConsecutiveOver int `json:"consecutive_over,omitempty"`
	// Episode names the breach from the batch's first verdict until a
	// verdict reads within; empty while none runs.
	Episode string `json:"episode,omitempty"`
	// LossBase is the verdict's loss measure (premium at risk plus the loss
	// to armed stops), LossRoomBase the loss the mandate still allows and
	// LossTargetBase the figure the batch sizes to (0.95 × the room, so the
	// next verdict reads within). ProjectedLossBase is the measure once the
	// whole batch has filled, as sized; nil while nothing is sized.
	LossBase          float64  `json:"loss_base,omitempty"`
	LossRoomBase      float64  `json:"loss_room_base,omitempty"`
	LossTargetBase    float64  `json:"loss_target_base,omitempty"`
	ProjectedLossBase *float64 `json:"projected_loss_base,omitempty"`
	// RiskAnnualBase is the measured volatility and BudgetAnnualSD the
	// volatility budget, reported beside the loss measure; TargetAnnualSD and
	// ProjectedRiskAnnualBase are the volatility the batch sized to and left
	// while the volatility was the headline, carried for readers of that
	// contract (the volatility after the batch is still measured).
	RiskAnnualBase          float64  `json:"risk_annual_base,omitempty"`
	BudgetAnnualSD          float64  `json:"budget_annual_sd_base,omitempty"`
	TargetAnnualSD          float64  `json:"target_annual_sd_base,omitempty"`
	ProjectedRiskAnnualBase *float64 `json:"projected_risk_annual_base,omitempty"`
	// TargetReached says the batch, filled as sized, meets the target; false
	// when nothing reduces further.
	TargetReached bool `json:"target_reached,omitempty"`
	// Rows counts the batch; Withdrawn the unsent rows this generation
	// withdrew because the verdict reads within.
	Rows      int `json:"rows"`
	Withdrawn int `json:"withdrawn,omitempty"`
	// Held says the rows wait for a fresh verdict, and why.
	Held       bool   `json:"held,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
	// Plan is the batch in dispatch order.
	Plan []TradeProposalMandatePlanOrder `json:"plan,omitempty"`
	// LeftOut names held legs the batch may not touch, with the reason.
	LeftOut      []string `json:"left_out,omitempty"`
	BaseCurrency string   `json:"base_currency,omitempty"`
}

// TradeProposalMandatePlanOrder is one order of the mandate batch.
type TradeProposalMandatePlanOrder struct {
	Rank     int            `json:"rank"`
	Contract ContractParams `json:"contract"`
	Action   string         `json:"action"`
	// Units is the whole cut the plan asks for (contracts or shares);
	// Quantity is this cycle's order, held to the order caps; Waits says
	// why it is lower (zero: no row this cycle), such as shares that cover
	// short calls until the buyback has filled.
	Units    int    `json:"units"`
	Quantity int    `json:"quantity"`
	Waits    string `json:"waits,omitempty"`
	// Phase says why (MandatePhase*); LossBase the leg's part of the loss
	// measure on the verdict and LossCutBase what the cut takes off it;
	// ContributionPct the leg's share of the variance and RiskCutAnnualBase
	// the volatility the cut removes.
	Phase             string  `json:"phase"`
	LossBase          float64 `json:"loss_base,omitempty"`
	LossCutBase       float64 `json:"loss_cut_base,omitempty"`
	ContributionPct   float64 `json:"contribution_pct"`
	RiskCutAnnualBase float64 `json:"risk_cut_annual_base"`
	// Sleeve is the allocation the line is placed in (mandate.Sleeve*).
	Sleeve string `json:"sleeve,omitempty"`
}

// TradeProposalMandate is one mandate_reduction row's arithmetic: its place
// in the batch, what selected it, the verdict it was sized on and the risk
// the batch takes the book to. Base currency a year.
type TradeProposalMandate struct {
	// Rank is the row's place in the batch, which the daemon dispatches in
	// rank order; BatchRows the batch's size.
	Rank      int    `json:"rank"`
	BatchRows int    `json:"batch_rows"`
	Phase     string `json:"phase"`
	// ContributionPct is the leg's Euler share of the variance on the
	// verdict it was sized on; GapLossBase and GapCapBase the one-name gap
	// figures for a gap row; SessionsToExpiry for an expiry row.
	ContributionPct  float64  `json:"contribution_pct"`
	GapLossBase      *float64 `json:"gap_loss_base,omitempty"`
	GapCapBase       *float64 `json:"gap_cap_base,omitempty"`
	SessionsToExpiry *int     `json:"sessions_to_expiry,omitempty"`
	// Units is the plan's whole cut for this leg; the row's quantity is at
	// most that, held to the order caps, and the next cycle measures the
	// remainder from the position as it then is. Lot is the step the cut
	// moves in (one contract, or 1, 10 or 100 shares).
	Units int `json:"units"`
	Lot   int `json:"lot,omitempty"`
	// LossBase and LossRoomBase are the verdict's loss measure and the loss
	// room; LossTargetBase what the batch sizes to; LegLossBase the leg's part
	// of the measure; LossCutBase what this cut takes off it in its place in
	// the batch; LossAfterBase the measure once the whole batch has filled.
	LossBase       float64 `json:"loss_base,omitempty"`
	LossRoomBase   float64 `json:"loss_room_base,omitempty"`
	LossTargetBase float64 `json:"loss_target_base,omitempty"`
	LegLossBase    float64 `json:"leg_loss_base,omitempty"`
	LossCutBase    float64 `json:"loss_cut_base,omitempty"`
	LossAfterBase  float64 `json:"loss_after_base,omitempty"`
	// RiskAnnualBase and BudgetAnnualSD are the verdict's volatility figures,
	// reported beside the loss measure; TargetAnnualSD the volatility target
	// of batches sized before the loss measure headlined; RiskCutAnnualBase
	// the volatility this cut removes in its place in the batch;
	// RiskAfterAnnualBase the volatility once the whole batch has filled.
	RiskAnnualBase      float64 `json:"risk_annual_base"`
	BudgetAnnualSD      float64 `json:"budget_annual_sd_base"`
	TargetAnnualSD      float64 `json:"target_annual_sd_base"`
	RiskCutAnnualBase   float64 `json:"risk_cut_annual_base"`
	RiskAfterAnnualBase float64 `json:"risk_after_annual_base"`
	// VerdictStatus, VerdictAt and VerdictFingerprint name the verdict the
	// row was sized on: every generation sizes the batch afresh.
	VerdictStatus      string    `json:"verdict_status"`
	VerdictAt          time.Time `json:"verdict_at,omitzero"`
	VerdictFingerprint string    `json:"verdict_fingerprint"`
	// Episode names the breach the row belongs to, from the batch's first
	// verdict until a verdict reads within: a row re-sized inside one episode
	// by at most one lot above the size its notice carried keeps its veto
	// clock (proposal_automatic.go). Session is the trading date (New York)
	// of the verdict it was sized on: part of the row's revision, so a DAY
	// order that expired unfilled is proposed afresh the next session.
	Episode string `json:"episode,omitempty"`
	Session string `json:"session,omitempty"`
	// Sleeve is the allocation the line is placed in (mandate.Sleeve*); the
	// stop phase cuts the owner's sleeve alone.
	Sleeve string `json:"sleeve,omitempty"`
	// Held says the row waits: the verdict cannot be measured right now, so
	// the sizing cannot be confirmed; HoldReason says why. A held row is not
	// sent, by the scheduler or by hand, and keeps its veto window.
	Held         bool   `json:"held,omitempty"`
	HoldReason   string `json:"hold_reason,omitempty"`
	BaseCurrency string `json:"base_currency,omitempty"`
}

// CloneProposalMandate deep-copies a row's mandate block.
func CloneProposalMandate(in *TradeProposalMandate) *TradeProposalMandate {
	if in == nil {
		return nil
	}
	out := *in
	if in.GapLossBase != nil {
		v := *in.GapLossBase
		out.GapLossBase = &v
	}
	if in.GapCapBase != nil {
		v := *in.GapCapBase
		out.GapCapBase = &v
	}
	if in.SessionsToExpiry != nil {
		v := *in.SessionsToExpiry
		out.SessionsToExpiry = &v
	}
	return &out
}

// CloneMandateStatus deep-copies the snapshot's mandate status.
func CloneMandateStatus(in *TradeProposalMandateStatus) *TradeProposalMandateStatus {
	if in == nil {
		return nil
	}
	out := *in
	if in.ProjectedRiskAnnualBase != nil {
		v := *in.ProjectedRiskAnnualBase
		out.ProjectedRiskAnnualBase = &v
	}
	out.Plan = append([]TradeProposalMandatePlanOrder(nil), in.Plan...)
	out.LeftOut = append([]string(nil), in.LeftOut...)
	return &out
}

// TradeProposalBudget is one governor row's arithmetic: which cap selected the
// line, what was measured, the excess, and the row's place in the reduction
// order. Base currency throughout.
type TradeProposalBudget struct {
	Mode  string `json:"mode"`
	Basis string `json:"basis"`
	// Rulebook basis: the line's premium at risk (the higher of price paid
	// and value) as a share of NLV against the per-line limit, the book's
	// premium at risk as a share of NLV against rule 3's premium budget, and
	// the premium at risk above the budget's watch level before this row.
	LineAtRiskBase        float64  `json:"line_at_risk_base,omitempty"`
	LinePctOfNLV          float64  `json:"line_pct_of_nlv,omitempty"`
	PerLinePctOfNLV       float64  `json:"per_line_pct_of_nlv,omitempty"`
	PremiumBudgetWatchPct float64  `json:"premium_budget_watch_pct,omitempty"`
	PremiumBudgetActPct   float64  `json:"premium_budget_act_pct,omitempty"`
	PremiumPctOfNLV       float64  `json:"premium_pct_of_nlv,omitempty"`
	PremiumExcessBase     *float64 `json:"premium_excess_base,omitempty"`
	// Cap is per_line, total, or per_line+total when both passes trimmed the
	// same line.
	Cap                           string  `json:"cap"`
	PremiumAtRiskPctOfRiskCapital float64 `json:"premium_at_risk_pct_of_risk_capital"`
	PerLinePctOfRiskCapital       float64 `json:"per_line_pct_of_risk_capital"`
	DeclaredRiskCapitalBase       float64 `json:"declared_risk_capital_base"`
	// Line figures: the measured line value, its share of declared risk
	// capital, and the excess over the per-line cap (nil when the per-line
	// cap did not select it).
	LineMarketValueBase  float64  `json:"line_market_value_base"`
	LinePctOfRiskCapital float64  `json:"line_pct_of_risk_capital"`
	LineExcessBase       *float64 `json:"line_excess_base,omitempty"`
	// Total figures: the measured total across every non-protection leg, its
	// share, and the excess over the total cap (nil when within the cap).
	TotalMeasuredBase     float64  `json:"total_measured_base"`
	TotalPctOfRiskCapital float64  `json:"total_pct_of_risk_capital"`
	TotalExcessBase       *float64 `json:"total_excess_base,omitempty"`
	// Order is the row's place in the total-cap reduction order (1 = first);
	// zero when only the per-line cap selected it.
	Order int `json:"order,omitempty"`
	// ContractsPerLine and ContractsTotal split the row's quantity by the cap
	// that asked for it; the sum is the proposal quantity before the order
	// notional cap.
	ContractsPerLine  int      `json:"contracts_per_line,omitempty"`
	ContractsTotal    int      `json:"contracts_total,omitempty"`
	UnrealizedPnLBase *float64 `json:"unrealized_pnl_base,omitempty"`
	BaseCurrency      string   `json:"base_currency,omitempty"`
}

// OptionHedge role evidence values. Measured means the Rulebook's whole-book
// classification confirmed the protection role; structural means the option
// covers a holding of its own underlying and no measurement is involved;
// unmeasured means the classifier could not reach a verdict (Detail says why);
// closed_market means the measurement was deferred to the next session.
const (
	OptionHedgeEvidenceMeasured     = "measured"
	OptionHedgeEvidenceStructural   = "structural"
	OptionHedgeEvidenceUnmeasured   = "unmeasured"
	OptionHedgeEvidenceClosedMarket = "closed_market"
)

// OptionHedge is a held long option kept as portfolio protection. It carries
// what the option covers and how that role was established; it carries no
// exit threshold, premium return or order terms, because none applies.
type OptionHedge struct {
	Symbol   string         `json:"symbol"`
	SecType  string         `json:"sec_type"`
	Contract ContractParams `json:"contract"`
	Quantity float64        `json:"quantity"`
	// Purpose is always "protection" here; the field is explicit so a consumer
	// never has to infer it from the list the record sits in.
	Purpose string `json:"purpose"`
	// Covers is "book" for a hedge-listed index option, otherwise the
	// underlying symbol whose stock holding the option covers.
	Covers string `json:"covers"`
	// Role is the Rulebook verdict for a hedge-listed put ("protection" or
	// "unclassified"); a structural hedge reports "protection".
	Role         string `json:"role"`
	RoleEvidence string `json:"role_evidence"`
	DTE          int    `json:"dte"`
	// CostBasisPremium is the average cost per contract unit (avg_cost divided
	// by the multiplier), the same figure an exit review would start from.
	CostBasisPremium  float64  `json:"cost_basis_premium"`
	Mark              float64  `json:"mark,omitempty"`
	MarketValueBase   *float64 `json:"market_value_base,omitempty"`
	MarketValuePctNLV *float64 `json:"market_value_pct_nlv,omitempty"`
	Detail            string   `json:"detail"`
}

// TradeProposalCounts summarizes proposals and their currency-qualified money
// values for the enclosing snapshot.
type TradeProposalCounts struct {
	Total      int `json:"total"`
	Actionable int `json:"actionable"`
	// Covered counts rows blocked only because another row for the same exact
	// contract and side stands for them (covered_by_proposal). They are in
	// Total, never in Actionable.
	Covered int `json:"covered,omitempty"`
	// Queued counts rows a live queued authorisation covers: the owner queued
	// the contract and side for the open, so Canary's executor sends it. They
	// are in Total, never in Actionable, and are not counted blocked.
	Queued           int `json:"queued,omitempty"`
	ThetaHygiene     int `json:"theta_hygiene"`
	RiskReduction    int `json:"risk_reduction"`
	TrailingStop     int `json:"trailing_stop"`
	OptionLossExit   int `json:"option_loss_exit"`
	OptionExitReview int `json:"option_exit_review"`
	// OptionExpiryClose counts the in-the-money expiry closes.
	OptionExpiryClose int `json:"option_expiry_close,omitempty"`
	StrategyExit      int `json:"strategy_exit,omitempty"`
	// OptionHedges counts the standing protection records beside the
	// proposals; they are not included in Total or Actionable.
	OptionHedges int `json:"option_hedges,omitempty"`
	// BudgetReduction counts the premium budget governor's rows;
	// BudgetReductionShadow is the subset generated in shadow mode, which are
	// counted in Total but never in Actionable.
	BudgetReduction       int `json:"budget_reduction,omitempty"`
	BudgetReductionShadow int `json:"budget_reduction_shadow,omitempty"`
	// MandateReduction counts the mandate's forced-reduction rows.
	MandateReduction            int     `json:"mandate_reduction,omitempty"`
	CoreRebalance               int     `json:"core_rebalance,omitempty"`
	StrategyRebalance           int     `json:"strategy_rebalance,omitempty"`
	MarketFlags                 int     `json:"market_flags,omitempty"`
	ThetaPerDay                 float64 `json:"theta_per_day"`
	RiskReductionExcessNotional float64 `json:"risk_reduction_excess_notional,omitempty"`
	RiskReductionExcessCurrency string  `json:"risk_reduction_excess_currency,omitempty"`
	// ThetaPerDayCurrency labels the ThetaPerDay sum. Omitted when the
	// contributing proposals span more than one contract currency — the raw
	// sum is kept for legacy renderers, but a currency label would lie.
	ThetaPerDayCurrency string `json:"theta_per_day_currency,omitempty"`
	// Base-currency twins of the money aggregates, converted per proposal
	// at build time. Nil means unavailable (some contributor lacked an FX
	// rate), never zero. BaseCurrency labels both.
	ThetaPerDayBase                 *float64 `json:"theta_per_day_base,omitempty"`
	RiskReductionExcessNotionalBase *float64 `json:"risk_reduction_excess_notional_base,omitempty"`
	BaseCurrency                    string   `json:"base_currency,omitempty"`
	// CashSweep counts the cash sweep's rows; CashSweepShadow is the subset
	// generated in shadow mode. Both are in Total, never in Actionable.
	CashSweep       int `json:"cash_sweep,omitempty"`
	CashSweepShadow int `json:"cash_sweep_shadow,omitempty"`
	// CurrencyLeveling counts the conversion rows; they are in Total, and in
	// Actionable while unblocked.
	CurrencyLeveling int `json:"currency_leveling,omitempty"`
}

// TradeProposal is an advisory action bound to a key and revision. It is not a
// preview token or submit authorization.
type TradeProposal struct {
	Key string `json:"key"`
	// Revision binds this row's key, size, effect and bucket bindings with the
	// policy, account and position evidence; a neighbour's change leaves it
	// standing. A cash-sweep row carries the list revision instead.
	Revision           string                           `json:"revision"`
	State              string                           `json:"state"`
	Bucket             string                           `json:"bucket"`
	Rank               int                              `json:"rank"`
	Symbol             string                           `json:"symbol"`
	SecType            string                           `json:"sec_type"`
	Action             string                           `json:"action"`
	Quantity           int                              `json:"quantity"`
	MaxQuantity        int                              `json:"max_quantity"`
	PositionQuantity   float64                          `json:"position_quantity"`
	PositionEffect     string                           `json:"position_effect"`
	OrderType          string                           `json:"order_type"`
	Trail              *OrderTrailSpec                  `json:"trail,omitempty"`
	TrailSizing        *TradeProposalTrailSizing        `json:"trail_sizing,omitempty"`
	OptionExit         *TradeProposalOptionExit         `json:"option_exit,omitempty"`
	Unit               *TradeProposalUnit               `json:"unit,omitempty"`
	ExecutionSemantics *TradeProposalExecutionSemantics `json:"execution_semantics,omitempty"`
	StopRisk           *TradeProposalStopRisk           `json:"stop_risk,omitempty"`
	StopLadder         []TradeProposalStopLadderStep    `json:"stop_ladder,omitempty"`
	TriggerMethod      int                              `json:"trigger_method,omitempty"`
	TIF                string                           `json:"tif"`
	OutsideRTH         bool                             `json:"outside_rth"`
	Contract           ContractParams                   `json:"contract"`
	Instrument         InstrumentID                     `json:"instrument,omitzero"`
	Reason             string                           `json:"reason"`
	Details            []string                         `json:"details,omitempty"`
	Score              float64                          `json:"score,omitempty"`
	ThetaPerDay        float64                          `json:"theta_per_day,omitempty"`
	Notional           float64                          `json:"notional,omitempty"`
	RiskExcessNotional float64                          `json:"risk_excess_notional,omitempty"`
	RiskExcessCurrency string                           `json:"risk_excess_currency,omitempty"`
	// Base-currency twins of ThetaPerDay / RiskExcessNotional, converted
	// from the position row's FX rate at build time. Nil means the FX rate
	// was unavailable, never zero.
	ThetaPerDayBase        *float64 `json:"theta_per_day_base,omitempty"`
	RiskExcessNotionalBase *float64 `json:"risk_excess_notional_base,omitempty"`
	MarketValuePctNLV      *float64 `json:"market_value_pct_nlv,omitempty"`
	// Issuer, IssuerLossPctNLV, IssuerLossAfterPctNLV and IssuerTargetPctNLV
	// describe a risk_reduction trim on the Rulebook's measure: the issuer's
	// worst-case loss (every leg netted) before and after the trim, and the
	// rule 1 watch level it trims back to, all as percent of NLV.
	Issuer                string   `json:"issuer,omitempty"`
	IssuerLossPctNLV      *float64 `json:"issuer_loss_pct_nlv,omitempty"`
	IssuerLossAfterPctNLV *float64 `json:"issuer_loss_after_pct_nlv,omitempty"`
	IssuerTargetPctNLV    *float64 `json:"issuer_target_pct_nlv,omitempty"`
	// Holding-level decision context: the full exposure being acted on, not
	// the order size. PositionMarketValue is in Contract.Currency;
	// MarketValuePctNLV is its share of net liquidation. PositionDayChange* is
	// today's P&L move on the held position (money in PositionDayChangeCurrency,
	// plus a percent) so a human can see whether the name is up or down today.
	PositionMarketValue       float64                         `json:"position_market_value,omitempty"`
	PositionDayChangeMoney    *float64                        `json:"position_day_change_money,omitempty"`
	PositionDayChangeCurrency string                          `json:"position_day_change_currency,omitempty"`
	PositionDayChangePct      *float64                        `json:"position_day_change_pct,omitempty"`
	MarketFlags               []MarketEventFlag               `json:"market_flags,omitempty"`
	LimitPrice                *float64                        `json:"limit_price,omitempty"`
	PolicyID                  string                          `json:"policy_id,omitempty"`
	PolicyVersion             int                             `json:"policy_version,omitempty"`
	PolicyFingerprint         Fingerprint                     `json:"policy_fingerprint,omitzero"`
	SourceFingerprints        TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	Blockers                  []TradingBlocker                `json:"blockers,omitempty"`
	CreatedAt                 time.Time                       `json:"created_at,omitzero"`
	// Shadow marks a row generated under a shadow-mode bucket: listed and
	// journaled for observation, refused by preview and submit with
	// shadow_mode, and never eligible for automatic placement.
	Shadow bool `json:"shadow,omitempty"`
	// NeverSkipVeto tells the pre-authorisation scheduler that this row must
	// wait its full veto window even when the drawdown brake is latched. A
	// reduction to budget is a discretionary-scale action, not a stop.
	NeverSkipVeto bool `json:"never_skip_veto,omitempty"`
	// Budget is the premium budget governor's arithmetic for a
	// budget_reduction row; nil on every other bucket.
	Budget *TradeProposalBudget `json:"budget,omitempty"`
	// Mandate is the forced reduction's arithmetic for a mandate_reduction
	// row; nil on every other bucket.
	Mandate *TradeProposalMandate `json:"mandate,omitempty"`
	// Automatic is served, never persisted: the daemon decorates each row
	// with its pre-authorisation and automatic-submission record at read time.
	Automatic *TradeProposalAutomatic `json:"automatic,omitempty"`
	// Readiness is served, never persisted: the daemon classifies each row
	// against its market's session at read time.
	Readiness *TradeProposalReadiness `json:"readiness,omitempty"`
	// IndexLoss is served, never persisted: the mandate's index stress on
	// the book now and with this row filled, read against the kept
	// evaluation. Absent on cash sweep and currency leveling rows, which
	// carry no equity risk. A stop or trail reads unknown: it fills only
	// when the market reaches it.
	IndexLoss *IndexLoss `json:"index_loss,omitempty"`
	// Queued is served, never persisted: the live queued authorisation for
	// this row's contract and side, read at serve time. Surfaces keep such a
	// row out of approvals; only the queued executor may send it.
	Queued *TradeProposalQueued `json:"queued,omitempty"`
	// Covers lists the other buckets' rows for this exact contract and side
	// that this row stands for, each with its own reason, so one proposal
	// carries every reason. A covered row is served blocked with
	// covered_by_proposal and names this row in CoveredBy. An entry with
	// Automatic set is not covered: it is a pre-authorised row Canary will
	// still place itself beside this one, and whichever order works first
	// blocks the other until it fills or is cancelled.
	Covers []TradeProposalCoverage `json:"covers,omitempty"`
	// CoveredBy is the key of the row that covers this one; set only while
	// this row is blocked with covered_by_proposal.
	CoveredBy string `json:"covered_by,omitempty"`
	// CashSweep is the cash sweep's arithmetic for a cash_sweep row; nil on
	// every other bucket.
	CashSweep *TradeProposalCashSweep `json:"cash_sweep,omitempty"`
	// CurrencyLeveling is a conversion row's arithmetic for a
	// currency_leveling row; nil on every other bucket.
	CurrencyLeveling *TradeProposalCurrencyLeveling `json:"currency_leveling,omitempty"`
	// Core is the core sleeve's arithmetic for a core_rebalance row; nil on
	// every other bucket.
	Core *TradeProposalCore `json:"core,omitempty"`
}

// TradeProposalCore is the core's month on a core_rebalance row: the
// decision it rests on, the target and the holding it was sized between,
// the band test, the session it is for and the order terms.
type TradeProposalCore struct {
	Decision string `json:"decision"`
	TrendOn  bool   `json:"trend_on"`
	// Kind is buy, sell or sell_all; Target and Held the frozen target
	// (lowered to today's capital) and the confirmed holding; Diff their
	// difference and BandShares the no-trade band; HeadroomCut says a buy
	// was cut to the mandate's headroom.
	Kind        string  `json:"kind"`
	Target      int     `json:"target_shares"`
	Held        int     `json:"held_shares"`
	Diff        int     `json:"diff"`
	BandShares  float64 `json:"band_shares"`
	HeadroomCut bool    `json:"headroom_cut,omitempty"`
	ScalePct    float64 `json:"scale_pct"`
	// ConID and Currency bind the row to the core's contract; DecisionClose
	// is the decision day's close, which a limit may not leave by more than
	// the rule's distance.
	ConID         int     `json:"con_id"`
	Currency      string  `json:"currency"`
	DecisionClose float64 `json:"decision_close"`
	// VerdictStatus and VerdictAt name the mandate verdict the row was
	// sized on; every generation sizes it afresh.
	VerdictStatus string    `json:"verdict_status,omitempty"`
	VerdictAt     time.Time `json:"verdict_at,omitzero"`
	// Session is the exchange session the row is for, part of its revision,
	// so a DAY order that expired unfilled is proposed afresh the next
	// session; Sleeve and Stage are the register's.
	Session string       `json:"session"`
	Sleeve  string       `json:"sleeve"`
	Stage   string       `json:"stage"`
	Terms   CoreRowTerms `json:"terms"`
	// Strategy is the register entry's id on a strategy_rebalance row and
	// Rule its compiled rule; both empty on the core's own row, whose id
	// and rule are the core's.
	Strategy string `json:"strategy,omitempty"`
	Rule     string `json:"rule,omitempty"`
	// OwnerReview says the row goes to the owner for review: the entry
	// holds (a data hold, the kill rule) and only the sale to zero its
	// frozen month wants is served. "For your review" means the owner's, on
	// the device: the standing mandate never sends such a row, and the
	// submit path refuses it under the mandate (owner, 2026-10-19).
	OwnerReview bool `json:"owner_review,omitempty"`
}

// StrategyRowBucket reports whether a bucket is a register entry's monthly
// row: the core's core_rebalance or another entry's strategy_rebalance.
// Both carry TradeProposal.Core, the same terms, the same typed exception
// and the same due time.
func StrategyRowBucket(bucket string) bool {
	return bucket == TradeProposalBucketCoreRebalance || bucket == TradeProposalBucketStrategyRebalance
}

// TradeProposalCoreStatus is the core sleeve's row status for a
// generation: the stage it runs in, the month's decision and whether a row
// is served, held or none is due, and why.
type TradeProposalCoreStatus struct {
	// Strategy and Sleeve name the register entry on another entry's
	// status; both empty on the core's.
	Strategy string `json:"strategy,omitempty"`
	Sleeve   string `json:"sleeve,omitempty"`
	// State is the register's effective stage (live, shadow, suspended,
	// hold) or inactive.
	State string `json:"state"`
	// Decision is the month decided; Kind, Quantity and Why the rule's
	// action on the holding this generation.
	Decision string `json:"decision,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Quantity int    `json:"quantity,omitempty"`
	Why      string `json:"why,omitempty"`
	// Served says a row is in this generation (RowKey); Window the sessions
	// it is served for; Reasons why none is, or what blocks it.
	Served  bool     `json:"served"`
	RowKey  string   `json:"row_key,omitempty"`
	Window  []string `json:"window,omitempty"`
	Reasons []string `json:"reasons,omitempty"`
}

// TradeProposalCoverage is another bucket's requirement on the same exact
// contract and side, as its own row states it.
type TradeProposalCoverage struct {
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	Quantity  int    `json:"quantity"`
	OrderType string `json:"order_type,omitempty"`
	Reason    string `json:"reason"`
	Automatic bool   `json:"automatic,omitempty"`
}

// AutomaticEligible is the predicate the pre-authorisation scheduler calls
// before it may place a proposal without a per-order instruction: never a
// shadow row, never a row with blockers. It is a necessary condition only —
// the scheduler's own veto window, the bucket authority in the protection
// policy, and every broker-write gate still apply, and NeverSkipVeto must be
// honoured on top of it.
func (p TradeProposal) AutomaticEligible() bool {
	return !p.Shadow && len(p.Blockers) == 0
}

// TradeProposalOptionExit explains an option exit or blocked review. Intent
// is directional only for a current exact-contract declaration; unconfirmed
// leaves purpose unresolved. Values are daemon-authored from cost basis and
// a fresh executable bid; adapters render them without re-evaluating thresholds.
type TradeProposalOptionExit struct {
	// Readiness is ready, waiting, or blocked. Ready is advisory eligibility,
	// never broker-write authority. Snapshot blockers always take precedence.
	Readiness string `json:"readiness,omitempty"`
	// EconomicEvidence binds the measured role to an exact complete book.
	EconomicEvidence *OptionExitEconomicEvidence `json:"economic_evidence,omitempty"`
	Kind             string                      `json:"kind"`
	Intent           string                      `json:"intent"`
	EconomicRole     string                      `json:"economic_role,omitempty"`
	// ExitManagement is standalone, independent (operator-declared), or
	// grouped_or_unresolved. It never grants economic-role or order authority.
	ExitManagement string `json:"exit_management,omitempty"`
	DTE            int    `json:"dte"`
	// MinDTE is the profit trail's floor; the loss exit and the expiry close
	// apply below it, until expiry.
	MinDTE int `json:"min_dte,omitempty"`
	// ExpiryCloseDTE is the Rulebook expiry act level (runway_act_dte) the
	// row was evaluated against: at this many calendar days to expiry or
	// fewer an in-the-money long option is closed.
	ExpiryCloseDTE int `json:"expiry_close_dte,omitempty"`
	// UnderlyingPrice is the fresh underlying price the expiry window judged
	// moneyness on, from the refresh's exact-contract risk evidence.
	UnderlyingPrice *float64 `json:"underlying_price,omitempty"`
	// HighWaterPerShare is the profit trail's high-water bid: the trail and
	// its stop are measured from it, and the next refresh carries it while
	// the leg's cost basis and quantity are unchanged.
	HighWaterPerShare    *float64 `json:"high_water_per_share,omitempty"`
	CostBasisPremium     *float64 `json:"cost_basis_premium,omitempty"`
	ReferencePrice       *float64 `json:"reference_price,omitempty"`
	ReturnPct            *float64 `json:"return_pct,omitempty"`
	LossExitPct          float64  `json:"loss_exit_pct,omitempty"`
	ProfitArmGainPct     float64  `json:"profit_arm_gain_pct,omitempty"`
	LockedGainPct        float64  `json:"locked_gain_pct,omitempty"`
	InitialLockedGainPct *float64 `json:"initial_locked_gain_pct,omitempty"`
	ProfitTrailPct       float64  `json:"profit_trail_pct,omitempty"`
	MinTrailPct          float64  `json:"min_trail_pct,omitempty"`
	MaxTrailPct          float64  `json:"max_trail_pct,omitempty"`
	MaxSpreadPctOfMid    float64  `json:"max_spread_pct_of_mid,omitempty"`
	MinTrailAbs          float64  `json:"min_trail_abs,omitempty"`
	SpreadMultiple       float64  `json:"spread_multiple,omitempty"`
	Method               string   `json:"method,omitempty"`
}

// TradeProposalUnit describes a multi-leg unit evaluated as one virtual
// position: every current strategy, whatever its source, and every ambiguous
// underlying. Legs are exact contracts with their ratio per unit. Money values
// are per unit (multiplier-inclusive) and per share in the legs' currency. It
// grants no order authority: a unit closes through the strategy workflow or at
// the broker, never through a single-leg proposal order.
type TradeProposalUnit struct {
	StrategyID         string                 `json:"strategy_id,omitempty"`
	StrategyRevision   int64                  `json:"strategy_revision,omitempty"`
	Underlying         string                 `json:"underlying"`
	Kind               string                 `json:"kind,omitempty"`
	Name               string                 `json:"name,omitempty"`
	Source             string                 `json:"source"`
	Units              int                    `json:"units"`
	Legs               []TradeProposalUnitLeg `json:"legs"`
	NetDebitPerUnit    float64                `json:"net_debit_per_unit"`
	CostPerShare       float64                `json:"cost_per_share"`
	CloseValuePerShare *float64               `json:"close_value_per_share,omitempty"`
	HighWaterPerShare  *float64               `json:"high_water_per_share,omitempty"`
	ProfitTrailStop    *float64               `json:"profit_trail_stop_per_share,omitempty"`
	ComboRoute         bool                   `json:"combo_route"`
	Route              string                 `json:"route"`
}

// TradeProposalUnitLeg is one exact leg of a unit with its fresh quote.
type TradeProposalUnitLeg struct {
	Contract ContractParams `json:"contract"`
	Quantity float64        `json:"quantity"`
	Ratio    int            `json:"ratio"`
	AvgCost  float64        `json:"avg_cost"`
	Bid      *float64       `json:"bid,omitempty"`
	Ask      *float64       `json:"ask,omitempty"`
	DTE      int            `json:"dte"`
}

// OptionExitEconomicEvidence identifies daemon-validated exact risk receipts.
// Scope is stable for one physical session/account/portfolio generation;
// Fingerprint identifies the newer measurements used for this evaluation.
type OptionExitEconomicEvidence struct {
	TerminalFingerprint string    `json:"terminal_fingerprint,omitempty"`
	Scope               string    `json:"scope"`
	Fingerprint         string    `json:"fingerprint"`
	AsOf                time.Time `json:"as_of"`
	PortfolioGeneration uint64    `json:"portfolio_generation"`
}

// TradeProposalTrailSizing is the daemon-owned explanation for a protective
// trail. Percent fields use human units (10.0 means 10%), matching the
// protection policy TOML and OrderTrailSpec's broker percent convention.
type TradeProposalTrailSizing struct {
	Method            string    `json:"method,omitempty"`
	Version           string    `json:"version,omitempty"`
	DataQuality       string    `json:"data_quality,omitempty"`
	SelectedBy        string    `json:"selected_by,omitempty"`
	Fallback          bool      `json:"fallback,omitempty"`
	Capped            bool      `json:"capped,omitempty"`
	ReferencePrice    *float64  `json:"reference_price,omitempty"`
	ReferenceSource   string    `json:"reference_source,omitempty"`
	ReferenceAsOf     time.Time `json:"reference_as_of,omitzero"`
	PolicyMinPct      float64   `json:"policy_min_pct,omitempty"`
	PolicyDefaultPct  float64   `json:"policy_default_pct,omitempty"`
	PolicyFallbackPct float64   `json:"policy_fallback_pct,omitempty"`
	PolicyMaxPct      float64   `json:"policy_max_pct,omitempty"`
	ChosenPct         float64   `json:"chosen_pct,omitempty"`
	ChosenAmount      *float64  `json:"chosen_amount,omitempty"`
	InitialStopPrice  *float64  `json:"initial_stop_price,omitempty"`
	ATR14             *float64  `json:"atr_14,omitempty"`
	ATRPct            *float64  `json:"atr_pct,omitempty"`
	ATRMultiplier     *float64  `json:"atr_multiplier,omitempty"`
	ATRCandidatePct   *float64  `json:"atr_candidate_pct,omitempty"`
	SpreadPct         *float64  `json:"spread_pct,omitempty"`
	SpreadMultiplier  *float64  `json:"spread_multiplier,omitempty"`
	SpreadFloorPct    *float64  `json:"spread_floor_pct,omitempty"`
	MissingReasons    []string  `json:"missing_reasons,omitempty"`
	AsOf              time.Time `json:"as_of,omitzero"`
}

// TradeProposalExecutionSemantics explains how a protective stop is expected
// to behave at the broker. It is disclosure only; broker WhatIf/order status
// remains authoritative for placement and lifecycle state.
type TradeProposalExecutionSemantics struct {
	ReferenceSide      string    `json:"reference_side,omitempty"`
	ReferencePrice     *float64  `json:"reference_price,omitempty"`
	ReferenceAsOf      time.Time `json:"reference_as_of,omitzero"`
	TriggerMethod      int       `json:"trigger_method,omitempty"`
	TriggerMethodLabel string    `json:"trigger_method_label,omitempty"`
	TriggerSource      string    `json:"trigger_source,omitempty"`
	TriggerEffect      string    `json:"trigger_effect,omitempty"`
	PriceGuarantee     string    `json:"price_guarantee,omitempty"`
}

// TradeProposalStopRisk estimates the near-stop account impact from the
// proposal's current reference price. It is not a fill guarantee and must not
// be treated as a broker promise: stop orders can gap or slip.
type TradeProposalStopRisk struct {
	ReferencePrice      *float64                  `json:"reference_price,omitempty"`
	StopPrice           *float64                  `json:"stop_price,omitempty"`
	Distance            *float64                  `json:"distance,omitempty"`
	DistancePct         *float64                  `json:"distance_pct,omitempty"`
	Quantity            int                       `json:"quantity,omitempty"`
	Multiplier          int                       `json:"multiplier,omitempty"`
	EstimatedLoss       *float64                  `json:"estimated_loss_ccy,omitempty"`
	Currency            string                    `json:"currency,omitempty"`
	EstimatedLossBase   *float64                  `json:"estimated_loss_base,omitempty"`
	BaseCurrency        string                    `json:"base_currency,omitempty"`
	EstimatedLossPctNLV *float64                  `json:"estimated_loss_pct_nlv,omitempty"`
	GapScenario         *TradeProposalStopRiskGap `json:"gap_scenario,omitempty"`
	WarningCodes        []string                  `json:"warning_codes,omitempty"`
}

// TradeProposalStopRiskGap describes one modeled gap scenario. Pointer values
// remain nil when the estimate is unavailable rather than meaning zero loss.
type TradeProposalStopRiskGap struct {
	Label                 string   `json:"label,omitempty"`
	GapPct                float64  `json:"gap_pct,omitempty"`
	AssumedExecutionPrice *float64 `json:"assumed_execution_price,omitempty"`
	EstimatedLoss         *float64 `json:"estimated_loss_ccy,omitempty"`
	EstimatedLossBase     *float64 `json:"estimated_loss_base,omitempty"`
	EstimatedLossPctNLV   *float64 `json:"estimated_loss_pct_nlv,omitempty"`
}

// TradeProposalStopLadderStep is one modeled stop-distance scenario and is not
// a broker fill guarantee.
type TradeProposalStopLadderStep struct {
	Label               string   `json:"label"`
	Kind                string   `json:"kind,omitempty"`
	Percent             *float64 `json:"percent,omitempty"`
	StopPrice           *float64 `json:"stop_price,omitempty"`
	EstimatedLoss       *float64 `json:"estimated_loss_ccy,omitempty"`
	EstimatedLossBase   *float64 `json:"estimated_loss_base,omitempty"`
	EstimatedLossPctNLV *float64 `json:"estimated_loss_pct_nlv,omitempty"`
	ReferencePrice      *float64 `json:"reference_price,omitempty"`
}

// TradeProposalSnapshotParams controls rendering of the current revision.
type TradeProposalSnapshotParams struct {
	Show bool `json:"show,omitempty"`
}

// TradeProposalRefreshParams requests daemon recomputation; Show affects only
// the returned presentation.
type TradeProposalRefreshParams struct {
	Show bool `json:"show,omitempty"`
}

// TradeProposalPreviewParams identifies an exact candidate revision for gated
// broker preview.
type TradeProposalPreviewParams struct {
	Key       string `json:"key"`
	Revision  string `json:"revision"`
	Quantity  int    `json:"quantity,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
	FastPath  bool   `json:"fast_path,omitempty"`
}

// TradeProposalPreviewResult reports broker and daemon eligibility. A token ID
// is an audit identifier; the raw authorizing token remains private.
type TradeProposalPreviewResult struct {
	Accepted              bool                       `json:"accepted"`
	Proposal              TradeProposal              `json:"proposal"`
	PreviewTokenID        string                     `json:"preview_token_id,omitempty"`
	PreviewTokenExpiresAt time.Time                  `json:"preview_token_expires_at,omitzero"`
	SubmitEligible        bool                       `json:"submit_eligible"`
	Preview               *TradeProposalOrderPreview `json:"preview,omitempty"`
	Blockers              []TradingBlocker           `json:"blockers,omitempty"`
	// Readiness classifies a refusal; it is nil when the preview was accepted.
	Readiness *TradeProposalReadiness `json:"readiness,omitempty"`
	AsOf      time.Time               `json:"as_of"`
}

// TradeProposalOrderPreview is the sanitized broker WhatIf and order preview.
// SubmitEligible is informative until the daemon revalidates at submission.
type TradeProposalOrderPreview struct {
	CashSweepEconomics    *CashSweepEconomics              `json:"cash_sweep_economics,omitempty"`
	PreviewTokenID        string                           `json:"preview_token_id,omitempty"`
	PreviewTokenScope     string                           `json:"preview_token_scope,omitempty"`
	PreviewTokenExpiresAt time.Time                        `json:"preview_token_expires_at,omitzero"`
	TokenMinted           bool                             `json:"token_minted"`
	SubmitEligible        bool                             `json:"submit_eligible"`
	Mode                  string                           `json:"mode"`
	Account               string                           `json:"account"`
	Endpoint              string                           `json:"endpoint"`
	ClientID              int                              `json:"client_id"`
	Draft                 OrderDraft                       `json:"draft"`
	Quote                 OrderQuoteSnapshot               `json:"quote"`
	Position              OrderPositionImpact              `json:"position"`
	ExecutionSemantics    *TradeProposalExecutionSemantics `json:"execution_semantics,omitempty"`
	StopRisk              *TradeProposalStopRisk           `json:"stop_risk,omitempty"`
	Notional              float64                          `json:"notional"`
	MaxNotional           float64                          `json:"max_notional,omitempty"`
	WhatIf                OrderWhatIfResult                `json:"what_if"`
	Warnings              []DataWarning                    `json:"warnings,omitempty"`
	AsOf                  time.Time                        `json:"as_of"`
}

// TradeProposalSubmitParams requests gated submission of an exact revision.
// Origin and any earlier preview are evidence, not submit authority by themselves.
type TradeProposalSubmitParams struct {
	// PreparedRef selects the exact persisted preview; quantity overrides are forbidden.
	PreparedRef string `json:"prepared_ref,omitempty"`
	Key         string `json:"key"`
	Revision    string `json:"revision"`
	Quantity    int    `json:"quantity,omitempty"`
	FastPath    bool   `json:"fast_path,omitempty"`
	TimeoutMs   int    `json:"timeout_ms,omitempty"`
	Origin      string `json:"origin,omitempty"`
}

// TradeProposalSubmitResult reports the outcome of a gated submission request.
type TradeProposalSubmitResult struct {
	// Leg, Key and Outcome name one conversion of a repayment bundle in
	// send order and what became of it (BundleOutcome*); empty for a single
	// proposal.
	Leg            int                        `json:"leg,omitempty"`
	Key            string                     `json:"key,omitempty"`
	Outcome        string                     `json:"outcome,omitempty"`
	Preparation    *TradeProposalPreparation  `json:"preparation,omitempty"`
	Order          *OrderStatusResult         `json:"order,omitempty"`
	Accepted       bool                       `json:"accepted"`
	Proposal       TradeProposal              `json:"proposal"`
	Preview        *TradeProposalOrderPreview `json:"preview,omitempty"`
	Place          *OrderPlaceResult          `json:"place,omitempty"`
	PreviewTokenID string                     `json:"preview_token_id,omitempty"`
	OrderRef       string                     `json:"order_ref,omitempty"`
	Blockers       []TradingBlocker           `json:"blockers,omitempty"`
	// Readiness classifies a refusal; it is nil when nothing blocked.
	Readiness *TradeProposalReadiness `json:"readiness,omitempty"`
	Message   string                  `json:"message,omitempty"`
	AsOf      time.Time               `json:"as_of"`
}

// TradeProposalIgnoreParams dismisses an advisory revision without touching
// broker orders or positions.
type TradeProposalIgnoreParams struct {
	Key      string `json:"key"`
	Revision string `json:"revision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// TradeProposalIgnoreResult reports whether the advisory dismissal was accepted.
type TradeProposalIgnoreResult struct {
	Accepted bool      `json:"accepted"`
	Key      string    `json:"key"`
	Revision string    `json:"revision,omitempty"`
	Message  string    `json:"message,omitempty"`
	AsOf     time.Time `json:"as_of"`
}

// TradeProposalRequestStopParams names a held stock/ETF position for an
// on-demand protective trailing-stop proposal. ConID is the unambiguous key;
// a bare Symbol is accepted only when it matches exactly one stock position.
// The verb regenerates the advisory snapshot and clears a prior advisory
// dismissal for that position's stop; it never places, previews, or
// authorizes a broker order.
type TradeProposalRequestStopParams struct {
	ConID  int    `json:"con_id,omitempty"`
	Symbol string `json:"symbol,omitempty"`
	Show   bool   `json:"show,omitempty"`
}

// TradeProposalRequestStopResult reports the outcome of an on-demand
// protective-stop generation. Accepted means an unblocked trailing-stop
// proposal for the named position exists in the returned snapshot revision;
// it is not a preview token or submit eligibility. The proposal flows into
// the ordinary trade_proposals.preview / trade_proposals.submit gates.
type TradeProposalRequestStopResult struct {
	Accepted bool   `json:"accepted"`
	ConID    int    `json:"con_id,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	SecType  string `json:"sec_type,omitempty"`
	// ProposalKey/Revision address the generated proposal for preview/submit.
	ProposalKey string         `json:"proposal_key,omitempty"`
	Revision    string         `json:"revision,omitempty"`
	Proposal    *TradeProposal `json:"proposal,omitempty"`
	// Snapshot is the full refreshed proposal snapshot the key/revision are
	// bound to, so callers can render the current list without a racing
	// second refresh.
	Snapshot *TradeProposalSnapshot `json:"snapshot,omitempty"`
	// IgnoreCleared discloses that a prior advisory ignore for this stop was
	// cleared by this explicit request.
	IgnoreCleared bool             `json:"ignore_cleared,omitempty"`
	Blockers      []TradingBlocker `json:"blockers,omitempty"`
	Message       string           `json:"message,omitempty"`
	AsOf          time.Time        `json:"as_of"`
}

// TradeProposalReduceParams is a discretionary partial reduce of an existing
// holding by a chosen percentage (the daemon accepts 1 to 100). The holding is
// identified by ConID; Symbol is a convenience for a unique stock when ConID is
// unknown. SELL reduces a long; BUY-to-cover reduces a short. The percentage is
// resolved to an integer quantity server-side and is always clamped to the held
// size, so the order is close/reduce-only and can never flip or open exposure.
//
// IncludeHedges defaults false: a holding that carries short (bearish) delta —
// a long put, short call, or short stock used as a protective hedge — is
// excluded from the reduce workflow so the user cannot accidentally trim a
// hedge. Set IncludeHedges true to act on such a holding deliberately.
type TradeProposalReduceParams struct {
	ConID         int    `json:"con_id,omitempty"`
	Symbol        string `json:"symbol,omitempty"`
	Percent       int    `json:"percent"`
	IncludeHedges bool   `json:"include_hedges,omitempty"`
	// AdaptivePriority asks for the IBKR Adaptive algorithm on the limit:
	// Normal, Patient or Urgent, or "none" for a plain limit. Empty means
	// Normal where the contract supports Adaptive (a US stock or ETF routed
	// SMART); elsewhere the preview sends a plain limit at the mid and says
	// so in its terms. Preview only; a tokened submit carries it in the token.
	AdaptivePriority string `json:"adaptive_priority,omitempty"`
	TimeoutMs        int    `json:"timeout_ms,omitempty"`
	// Origin identifies who is asking (OrderOrigin*) for audit and the
	// live-origin write gate; submit only.
	Origin string `json:"origin,omitempty"`
	// PreviewToken, on submit, places exactly the terms a reduce preview
	// returned and nothing else: the daemon never re-sizes or re-prices a
	// tokened reduction. Without it, submit previews the holding at the live
	// book and places that (the human CLI path).
	PreviewToken string `json:"preview_token,omitempty"`
	// RequestRef, on submit, names this one submission so a retry with the
	// same reference replays the recorded result instead of sending again.
	RequestRef string `json:"request_ref,omitempty"`
}

// TradeProposalReduceTerms are the exact terms one reduce preview token
// binds: the contract, side, quantity, order type, limit, time in force and
// algorithm the broker will receive, verbatim, when the token is submitted.
// PriceBound is the only thing a tokened submit re-checks against the
// market: the current mid must lie within it, or the submit refuses and
// asks for a new preview. The limit itself never moves.
type TradeProposalReduceTerms struct {
	PreviewTokenID string         `json:"preview_token_id"`
	ExpiresAt      time.Time      `json:"expires_at"`
	Contract       ContractParams `json:"contract"`
	Action         string         `json:"action"`
	Quantity       int            `json:"quantity"`
	OrderType      string         `json:"order_type"`
	LimitPrice     float64        `json:"limit_price"`
	TIF            string         `json:"tif"`
	// Algo is "Adaptive" when the order carries the IBKR Adaptive algorithm
	// with AdaptivePriority; empty for a plain limit, with AlgoNote saying
	// why when Adaptive was asked for or expected.
	Algo             string                        `json:"algo,omitempty"`
	AdaptivePriority string                        `json:"adaptive_priority,omitempty"`
	AlgoNote         string                        `json:"algo_note,omitempty"`
	PriceBound       TradeProposalReducePriceBound `json:"price_bound"`
}

// TradeProposalReducePriceBound is the worst price a reduction trades at
// (owner decision 2026-10-22 15:26 CEST): the limit sits AllowancePct beyond
// the touch it was priced from (Side "bid" for a sale, "ask" for a
// purchase), and a tokened submit refuses to send it when the current bid
// is already below it (a sale) or the ask above it (a purchase). A market
// that moved the other way is no reason to refuse: the broker fills a
// marketable limit at the best price available. ReferenceMid is the mid at
// preview, for the review.
type TradeProposalReducePriceBound struct {
	Side         string  `json:"side"`
	Reference    float64 `json:"reference"`
	ReferenceMid float64 `json:"reference_mid"`
	AllowancePct float64 `json:"allowance_pct"`
	WorstPrice   float64 `json:"worst_price"`
}

// TradeProposalReduceResult is returned by both reduce_preview and
// reduce_submit. Preview carries the signed PreviewToken with its exact
// Terms, the sanitized order preview and SubmitEligible; a tokened submit
// echoes the token's terms and the place outcome. When the holding is a
// hedge the caller has not opted into, Blockers carries hedge_excluded and
// no token is minted.
type TradeProposalReduceResult struct {
	Accepted         bool    `json:"accepted"`
	ConID            int     `json:"con_id,omitempty"`
	Symbol           string  `json:"symbol,omitempty"`
	SecType          string  `json:"sec_type,omitempty"`
	Action           string  `json:"action,omitempty"`
	Percent          int     `json:"percent"`
	PositionQuantity float64 `json:"position_quantity"`
	ReduceQuantity   int     `json:"reduce_quantity"`
	// CommittedQuantity is what Canary's own working orders already sell of
	// the holding; the percentage applied to the rest.
	CommittedQuantity     float64                    `json:"committed_quantity,omitempty"`
	HedgeLike             bool                       `json:"hedge_like,omitempty"`
	PreviewToken          string                     `json:"preview_token,omitempty"`
	PreviewTokenID        string                     `json:"preview_token_id,omitempty"`
	PreviewTokenExpiresAt time.Time                  `json:"preview_token_expires_at,omitzero"`
	Terms                 *TradeProposalReduceTerms  `json:"terms,omitempty"`
	SubmitEligible        bool                       `json:"submit_eligible"`
	Preview               *TradeProposalOrderPreview `json:"preview,omitempty"`
	Place                 *OrderPlaceResult          `json:"place,omitempty"`
	OrderRef              string                     `json:"order_ref,omitempty"`
	RequestRef            string                     `json:"request_ref,omitempty"`
	Replayed              bool                       `json:"replayed,omitempty"`
	Blockers              []TradingBlocker           `json:"blockers,omitempty"`
	Message               string                     `json:"message,omitempty"`
	AsOf                  time.Time                  `json:"as_of"`
}

// TradeProposalReducePortfolioParams is the one-tap portfolio risk-off sweep.
// In the default net mode it trims positions by Percent, where Percent is the
// share of NET portfolio delta-adjusted risk to remove (not a flat
// per-position quantity cut). The daemon computes net portfolio dollar-delta,
// derives a target dollar amount from Percent, then sizes each contributing
// position proportionally to its own share of that risk. Positions whose
// delta is opposite-signed to net exposure (protective hedges — long puts,
// short calls, short stock) are never selected in net mode: trimming them
// would increase net risk, not reduce it, so the sign-matched ranking
// structurally excludes them. Mode chooses the other sweeps and plans.
// RequestRef is a client-generated idempotency key: a repeat submit with the
// same ref places nothing and replays the prior result.
type TradeProposalReducePortfolioParams struct {
	Percent int `json:"percent"`
	// AdaptivePriority applies to every leg as in TradeProposalReduceParams.
	AdaptivePriority string `json:"adaptive_priority,omitempty"`
	TimeoutMs        int    `json:"timeout_ms,omitempty"`
	Origin           string `json:"origin,omitempty"`
	RequestRef       string `json:"request_ref,omitempty"`
	// PreviewTokens, on submit, are the legs' tokens from a portfolio preview:
	// each is placed on its own at exactly its reviewed terms, and a refused
	// leg never holds the others. Without them, submit sizes the sweep from
	// the live book (the paired app's path).
	PreviewTokens []string `json:"preview_tokens,omitempty"`
	// Mode chooses the lines: "" or "net" trims unlocked lines in the net
	// delta direction of the book without its locked hedges, a locked core
	// line counted but never traded; "longs" sells Percent of every
	// long-delta line;
	// "all" cuts Percent of every line, selling longs and buying back
	// shorts. Locked holdings are never selected in any mode.
	Mode string `json:"mode,omitempty"`
	// Sectors and MinBeta narrow a "longs" or "all" sweep to lines in one of
	// the GICS sectors, or whose underlying's beta to the index is at least
	// MinBeta. Both empty means every line the mode selects.
	Sectors []string `json:"sectors,omitempty"`
	MinBeta float64  `json:"min_beta,omitempty"`
	// PlanOnly sizes the legs and measures the index loss without broker
	// previews: no tokens, nothing submit-eligible. It lets a console show
	// what each choice would do before one is reviewed.
	PlanOnly bool `json:"plan_only,omitempty"`
	// ProposalKeys, on a plan, names Canary's own proposals to price instead
	// of a sweep: each named row becomes a leg at its own size, and the
	// index loss is the book with every named row filled (mode "proposals").
	// A console prices exactly the rows it would send, which no sweep scope
	// and no snapshot total can name (owner, 2026-10-28 06:41 CET). Mode,
	// Sectors, MinBeta and Percent do not apply.
	ProposalKeys []string `json:"proposal_keys,omitempty"`
}

// Reduce modes for TradeProposalReducePortfolioParams.Mode.
const (
	ReduceModeNet   = "net"
	ReduceModeLongs = "longs"
	ReduceModeAll   = "all"
	// ReduceModeProposals is a plan of named proposals (ProposalKeys).
	ReduceModeProposals = "proposals"
	// ReduceModeHedge is a plan that sells Micro E-mini S&P 500 futures,
	// the front quarterly contract, until a 10% index fall leaves the whole
	// book about even, in whole contracts rounded toward less hedge (owner
	// decisions 2026-10-28 13:17 CET: instrument MES, size to neutral).
	// A preview (not PlanOnly) prices the leg through the order path and
	// carries its signed token, submitted as a basket's tokens are; placing
	// needs [mandate.index_hedge] max_contracts. Percent, Sectors and MinBeta
	// do not apply.
	ReduceModeHedge = "hedge"
)

// TradeProposalReduceKept is a held line the sweep left alone, and why.
type TradeProposalReduceKept struct {
	ConID  int    `json:"con_id,omitempty"`
	Symbol string `json:"symbol"`
	// Reason is "locked" (the owner's keep list), "short" (a longs sweep
	// keeps short-delta lines) or "out_of_scope" (outside Sectors/MinBeta).
	Reason string `json:"reason"`
	Role   string `json:"role,omitempty"`
}

// TradeProposalReduceLeg is one position's slice of a portfolio sweep. On
// preview it carries the sized order + per-leg eligibility; on submit it adds
// Place/OrderRef/Placed. DollarDelta is this leg's signed delta-adjusted
// exposure before the trim; RiskContributionCut is the (always positive)
// dollar-delta this leg's ReduceQuantity removes. A leg submitted from a
// preview token leaves both zero. PositionUnrealizedPnL(Base)
// is basis context only — annotation, never an input to sizing or selection.
// Notional is in the contract currency; NotionalBase is nil when no FX rate
// was available.
type TradeProposalReduceLeg struct {
	ConID            int     `json:"con_id,omitempty"`
	Symbol           string  `json:"symbol,omitempty"`
	SecType          string  `json:"sec_type,omitempty"`
	Action           string  `json:"action,omitempty"`
	PositionQuantity float64 `json:"position_quantity"`
	ReduceQuantity   int     `json:"reduce_quantity"`
	// CommittedQuantity is what Canary's own working orders already sell of
	// the holding; the leg sells at most the rest.
	CommittedQuantity         float64                    `json:"committed_quantity,omitempty"`
	DollarDelta               float64                    `json:"dollar_delta,omitempty"`
	RiskContributionCut       float64                    `json:"risk_contribution_cut,omitempty"`
	Notional                  float64                    `json:"notional,omitempty"`
	NotionalCurrency          string                     `json:"notional_currency,omitempty"`
	NotionalBase              *float64                   `json:"notional_base,omitempty"`
	PositionUnrealizedPnL     float64                    `json:"position_unrealized_pnl_ccy,omitempty"`
	PositionUnrealizedPnLBase *float64                   `json:"position_unrealized_pnl_base,omitempty"`
	PreviewToken              string                     `json:"preview_token,omitempty"`
	PreviewTokenID            string                     `json:"preview_token_id,omitempty"`
	Terms                     *TradeProposalReduceTerms  `json:"terms,omitempty"`
	SubmitEligible            bool                       `json:"submit_eligible"`
	Preview                   *TradeProposalOrderPreview `json:"preview,omitempty"`
	Place                     *OrderPlaceResult          `json:"place,omitempty"`
	Placed                    bool                       `json:"placed,omitempty"`
	OrderRef                  string                     `json:"order_ref,omitempty"`
	Blockers                  []TradingBlocker           `json:"blockers,omitempty"`
	Message                   string                     `json:"message,omitempty"`
	// Contract is the exact contract a hedge leg sells (its month and
	// multiplier); a sweep leg names its held line by ConID alone.
	Contract *ContractParams `json:"contract,omitempty"`
	// Sector and Beta are the facts a scoped sweep selected the line on.
	Sector string   `json:"sector,omitempty"`
	Beta   *float64 `json:"beta,omitempty"`
}

// TradeProposalReduceUntouchedPosition explains a held contract left unchanged
// by the eligible preview orders. It does not change sweep selection or sizing.
type TradeProposalReduceUntouchedPosition struct {
	Contract         ContractParams `json:"contract"`
	PositionQuantity float64        `json:"position_quantity"`
	Code             string         `json:"code"`
	Reason           string         `json:"reason"`
}

// IndexLoss is the mandate's index stress (the index falls IndexShockPct
// and every name follows with its beta, options repriced) on the book now
// and with a set of orders filled, in the account base currency, and its
// other side: the index rising IndexRisePct, the same shock (owner,
// 2026-10-28 13:13 CET: a plan is scored on both sides). A negative loss is
// a gain. The before and after figures are nil, with the unknown field
// saying why, when the mandate cannot measure the book or price the
// orders. The same shape serves the portfolio reduce plan (its top-level
// fields), each proposal (index_loss) and the proposal snapshot
// (index_loss, every actionable proposal filled together), so a reader
// prices Canary's own proposals exactly as a planned sweep.
type IndexLoss struct {
	IndexShockPct           float64  `json:"index_shock_pct,omitempty"`
	IndexLossBeforeBase     *float64 `json:"index_loss_before_base,omitempty"`
	IndexLossAfterBase      *float64 `json:"index_loss_after_base,omitempty"`
	IndexLossUnknown        string   `json:"index_loss_unknown,omitempty"`
	IndexRisePct            float64  `json:"index_rise_pct,omitempty"`
	IndexRiseLossBeforeBase *float64 `json:"index_rise_loss_before_base,omitempty"`
	IndexRiseLossAfterBase  *float64 `json:"index_rise_loss_after_base,omitempty"`
	IndexRiseLossUnknown    string   `json:"index_rise_loss_unknown,omitempty"`
}

// PlanLossMeasure is the mandate's loss measure (premium at
// risk on every bought option plus the cash loss to every armed share stop)
// on the book now and with a plan's orders filled, against the loss room
// the mandate still allows, in the account base currency (owner, 2026-10-28
// 13:13 CET: a plan is scored against the loss limit). Locked lines count
// and are never traded. The three figures are nil, with
// LossMeasureUnknown saying why, when the mandate cannot measure the book,
// its loss room or the orders.
type PlanLossMeasure struct {
	LossMeasureBeforeBase *float64 `json:"loss_measure_before_base,omitempty"`
	LossMeasureAfterBase  *float64 `json:"loss_measure_after_base,omitempty"`
	LossRoomBase          *float64 `json:"loss_room_base,omitempty"`
	LossMeasureUnknown    string   `json:"loss_measure_unknown,omitempty"`
}

// TradeProposalReducePortfolioResult is the basket preview/submit envelope.
// Accepted means at least one leg is submit-eligible (preview) or placed
// (submit) and no leg is blocked. NetDollarDeltaBefore is the signed net
// portfolio dollar-delta the target was derived from; NetDeltaIncomplete is
// true when a stale holding, or one with no computable delta or FX rate, left
// that sum unmeasured, and the net sweep then blocks with
// net_delta_incomplete. TargetDollarDelta is
// abs(NetDollarDeltaBefore)*Percent/100; AchievedDollarDelta is the sum of
// RiskContributionCut over legs that are eligible (preview) or placed
// (submit) — it can be less than TargetDollarDelta when the eligible
// same-sign book can't fully supply the target (disclosed via
// AchievedPctOfTarget, not an error). TotalNotional is the base-currency sum
// over eligible legs; FXIncomplete flags any eligible leg whose notional
// could not be converted (never fabricated). Replayed marks a dedupe hit.
// Basket-level Blockers (write-gate, positions_unavailable, too_many_legs,
// net_delta_incomplete, net_delta_immaterial and the like) mean zero legs
// were touched.
type TradeProposalReducePortfolioResult struct {
	Accepted             bool                     `json:"accepted"`
	Percent              int                      `json:"percent"`
	Mode                 string                   `json:"mode,omitempty"`
	NetDollarDeltaBefore float64                  `json:"net_dollar_delta_before,omitempty"`
	NetDeltaIncomplete   bool                     `json:"net_delta_incomplete,omitempty"`
	TargetDollarDelta    float64                  `json:"target_dollar_delta,omitempty"`
	AchievedDollarDelta  float64                  `json:"achieved_dollar_delta,omitempty"`
	AchievedPctOfTarget  *float64                 `json:"achieved_pct_of_target,omitempty"`
	Legs                 []TradeProposalReduceLeg `json:"legs"`
	LegCount             int                      `json:"leg_count"`
	EligibleCount        int                      `json:"eligible_count"`
	BlockedCount         int                      `json:"blocked_count"`
	TotalNotional        float64                  `json:"total_notional,omitempty"`
	BaseCurrency         string                   `json:"base_currency,omitempty"`
	FXIncomplete         bool                     `json:"fx_incomplete,omitempty"`
	RequestRef           string                   `json:"request_ref,omitempty"`
	Replayed             bool                     `json:"replayed,omitempty"`
	Blockers             []TradingBlocker         `json:"blockers,omitempty"`
	Message              string                   `json:"message,omitempty"`
	AsOf                 time.Time                `json:"as_of"`
	// Kept lists the held lines the sweep left alone.
	Kept []TradeProposalReduceKept `json:"kept,omitempty"`
	// IndexLoss is the mandate's index stress, fall and rise, on the book
	// now and with every planned leg filled; its fields are the result's own
	// (index_shock_pct, index_loss_*, index_rise_pct, index_rise_loss_*).
	IndexLoss
	// PlanLossMeasure is the loss measure now and with every planned leg
	// filled, against the loss room; its fields are the result's own
	// (loss_measure_*, loss_room_base).
	PlanLossMeasure
	// TradeCostBase is what the planned legs give up to the market: half the
	// quoted bid-ask spread times units times multiplier on each, in base
	// currency. Nil, with TradeCostUnknown naming the line, when any leg's
	// line has no two-sided quote or no base rate: a partial cost would read
	// as the plan's. Commissions are not in it.
	TradeCostBase    *float64 `json:"trade_cost_base,omitempty"`
	TradeCostUnknown string   `json:"trade_cost_unknown,omitempty"`
	PlanOnly         bool     `json:"plan_only,omitempty"`
	// RollDue, on a hedge plan or preview, is set from ten days before a
	// held Micro S&P contract's expiry; RollDueMessage names the contract
	// and the date. HedgeNotNeeded is set while a hedge is held and the book
	// without it reads within the mandate; HedgeNotNeededMessage says so
	// with the loss measure. Both are for the owner, who rolls and unwinds
	// by hand (owner decision 2026-10-28 20:07 CET); nothing acts on them.
	RollDue               bool   `json:"roll_due,omitempty"`
	RollDueMessage        string `json:"roll_due_message,omitempty"`
	HedgeNotNeeded        bool   `json:"hedge_not_needed,omitempty"`
	HedgeNotNeededMessage string `json:"hedge_not_needed_message,omitempty"`
	// NetDollarDeltaAfter estimates signed exposure after all eligible preview
	// legs fill at current Greeks/prices. Nil means unavailable, not zero.
	NetDollarDeltaAfter *float64 `json:"net_dollar_delta_after,omitempty"`
	// UntouchedPositions, on a net preview, names every held contract the
	// eligible orders leave unchanged and why, locked lines included (owner,
	// 2026-10-19). An empty list is a complete review with none; null means
	// this response carries no such projection (a scoped sweep reports Kept).
	UntouchedPositions []TradeProposalReduceUntouchedPosition `json:"untouched_positions"`
}
