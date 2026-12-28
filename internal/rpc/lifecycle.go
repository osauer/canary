// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"time"
)

// Lifecycle stages, timing classes, and fingerprint stability are the stable
// vocabulary used by regime and Stress monitor projections.
const (
	LifecycleQuiet           = "quiet"
	LifecycleEarlyWarning    = "early_warning"
	LifecycleConfirmedStress = "confirmed_stress"
	LifecyclePanic           = "panic"
	LifecycleStabilization   = "stabilization"
	LifecycleOpportunity     = "opportunity"
	LifecycleDataQuality     = "data_quality"

	LifecycleTimingForwardWarning = "forward_warning"
	LifecycleTimingContemporary   = "contemporaneous"
	LifecycleTimingRecovery       = "recovery"
	LifecycleTimingDataQuality    = "data_quality"

	FingerprintStabilitySemanticBuckets = "semantic_buckets_only"
)

// Source-health statuses distinguish complete observations from partial,
// stale, unknown, and degraded evidence.
const (
	SourceStatusOK       = "ok"
	SourceStatusPartial  = "partial"
	SourceStatusStale    = "stale"
	SourceStatusUnknown  = "unknown"
	SourceStatusDegraded = "degraded"
	// SourceStatusNotApplicable is a source this broker does not serve: never stale.
	SourceStatusNotApplicable = "not_applicable"
)

// Regime tones are presentation classifications derived from lifecycle state.
const (
	RegimeToneNormal      = "normal"
	RegimeToneWatch       = "watch"
	RegimeToneStress      = "stress"
	RegimeToneRiskOff     = "risk_off"
	RegimeToneDataQuality = "data_quality"
)

// LifecycleState is the stable monitor/orchestration surface for regime and
// Stress payloads. Stage is intentionally a small state machine, while
// Evidence preserves weak/unconfirmed inputs without letting them dominate the
// trigger.
type LifecycleState struct {
	Stage       string              `json:"stage,omitempty"`
	Scope       string              `json:"scope,omitempty"`
	Severity    string              `json:"severity,omitempty"`
	Readiness   string              `json:"readiness,omitempty"`
	Timing      string              `json:"timing,omitempty"`
	Confidence  string              `json:"confidence,omitempty"`
	Evidence    []LifecycleEvidence `json:"evidence,omitempty"`
	ConfirmedBy []string            `json:"confirmed_by,omitempty"`
	Unconfirmed []string            `json:"unconfirmed,omitempty"`
	Suppressed  []string            `json:"suppressed,omitempty"`
	RejectedBy  []string            `json:"rejected_by,omitempty"`
	// Governors discloses every policy downgrade applied after stage
	// selection (provenance gate, evidence-keyed quality cap). Nothing is
	// silently weakened: when severity reads lower than the stage suggests,
	// this is where the reason lives.
	Governors    []GovernorAction `json:"governors,omitempty"`
	Fingerprint  Fingerprint      `json:"fingerprint,omitzero"`
	NotExecution string           `json:"not_execution,omitempty"`
}

// GovernorAction is one disclosed policy downgrade. Reasons are stable
// tokens: "pending_backtest_no_tape_cosign" (heuristic threshold sets
// confirmed the stage but no fresh tape co-signature was present) and
// "confirming_cluster_quality" (a confirming cluster's data quality is
// stale/partial/degraded).
type GovernorAction struct {
	Action   string   `json:"action"`
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Clusters []string `json:"clusters,omitempty"`
}

// LifecycleEvidence is one classified input to a lifecycle decision. Confirmed
// distinguishes qualifying evidence from context retained for explanation.
type LifecycleEvidence struct {
	Source    string `json:"source,omitempty"`
	Signal    string `json:"signal,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Timing    string `json:"timing,omitempty"`
	Severity  string `json:"severity,omitempty"`
	Confirmed bool   `json:"confirmed,omitempty"`
}

// SourceHealth is the source-level freshness and confidence contract for
// scheduled monitors. FingerprintStability says why downstream dedupe should
// key off Fingerprint rather than wall-clock AsOf churn.
type SourceHealth struct {
	Source               string       `json:"source"`
	Status               string       `json:"status"`
	AsOf                 time.Time    `json:"as_of,omitzero"`
	AgeSeconds           int64        `json:"age_seconds,omitempty"`
	MaxAgeSeconds        int64        `json:"max_age_seconds,omitempty"`
	Confidence           string       `json:"confidence,omitempty"`
	Fingerprint          *Fingerprint `json:"fingerprint,omitempty"`
	FingerprintStability string       `json:"fingerprint_stability,omitempty"`
	// RefreshState separates source scheduling from evidence quality. A
	// source can be not_due with no current negative, or stale because a due
	// fetch failed and is waiting for its bounded retry.
	RefreshState string `json:"refresh_state,omitempty"`
	// Applicability is set only by a producer that verified the requested scope.
	// A not_relevant scope does not establish access or successful acquisition.
	Applicability string     `json:"applicability,omitempty"`
	NextAttempt   *time.Time `json:"next_attempt,omitempty"`
	// LastFailure is a redacted, allowlisted machine-readable failure. Raw
	// transport, provider, and parser text must never cross the RPC boundary.
	LastFailure *SourceFailure `json:"last_failure,omitempty"`
	Notes       []string       `json:"notes,omitempty"`
	// DerivedFrom names the upstream inputs whose degraded health this
	// aggregate row inherits. Empty means the status is the row's own leaf
	// observation. Consumers must not count a derived row as an independent
	// failure alongside the leaves it names.
	DerivedFrom []string `json:"derived_from,omitempty"`
}

// SourceFailure identifies where and how the most recent source attempt
// failed without carrying untrusted upstream text. FailedAt and Retryable are
// scheduling context; Code and Stage are stable semantic values suitable for
// persistence, rendering, and fingerprints.
type SourceFailure struct {
	Code      string    `json:"code"`
	Stage     string    `json:"stage"`
	FailedAt  time.Time `json:"failed_at"`
	Retryable bool      `json:"retryable"`
}

// Source-failure codes and stages are the allowlisted cross-surface vocabulary
// for redacted transport, parser, provider, and authority failures.
const (
	SourceFailureTimeout                = "timeout"
	SourceFailureDNSFailed              = "dns_failed"
	SourceFailureConnectionRefused      = "connection_refused"
	SourceFailureTransportFailed        = "transport_failed"
	SourceFailureProtocolRejected       = "protocol_rejected"
	SourceFailureAuthenticationRejected = "authentication_rejected"
	SourceFailureInvalidPayload         = "invalid_payload"
	SourceFailureAuthorityWriteFailed   = "authority_write_failed"
	SourceFailureNotEntitled            = "not_entitled"
	SourceFailureGatewayUnavailable     = "gateway_unavailable"
	SourceFailureNoData                 = "no_data"
	SourceFailurePacing                 = "pacing"
	SourceFailureContractUnavailable    = "contract_unavailable"

	SourceFailureStageFTPControlConnect    = "ftp_control_connect"
	SourceFailureStageFTPGreeting          = "ftp_greeting"
	SourceFailureStageFTPAuthenticate      = "ftp_authenticate"
	SourceFailureStageFTPPassiveNegotiate  = "ftp_passive_negotiate"
	SourceFailureStageFTPPassiveConnect    = "ftp_passive_connect"
	SourceFailureStageFTPRetrieve          = "ftp_retrieve"
	SourceFailureStageBorrowParse          = "borrow_parse"
	SourceFailureStageNasdaqRequest        = "nasdaq_request"
	SourceFailureStageNasdaqDecode         = "nasdaq_decode"
	SourceFailureStageNasdaqSchema         = "nasdaq_schema"
	SourceFailureStageWSHContractResolve   = "wsh_contract_resolve"
	SourceFailureStageWSHMetadata          = "wsh_metadata"
	SourceFailureStageWSHEvent             = "wsh_event"
	SourceFailureStageWSHDecode            = "wsh_decode"
	SourceFailureStageHistoricalFeeRequest = "historical_fee_request"
	SourceFailureStageHistoricalFeeDecode  = "historical_fee_decode"
	SourceFailureStageAuthorityPersist     = "authority_persist"
	SourceFailureStagePublicSourceRequest  = "public_source_request"
	SourceFailureStagePublicSourceParse    = "public_source_parse"
)

// ValidSourceFailure enforces the shared allowlist. Persistence and adapters
// call this before accepting a failure so upstream prose cannot masquerade as
// a typed code or stage.
func ValidSourceFailure(f *SourceFailure) bool {
	if f == nil {
		return true
	}
	validCode := false
	switch f.Code {
	case SourceFailureTimeout, SourceFailureDNSFailed, SourceFailureConnectionRefused,
		SourceFailureTransportFailed, SourceFailureProtocolRejected,
		SourceFailureAuthenticationRejected, SourceFailureInvalidPayload,
		SourceFailureAuthorityWriteFailed, SourceFailureNotEntitled,
		SourceFailureGatewayUnavailable, SourceFailureNoData,
		SourceFailurePacing, SourceFailureContractUnavailable:
		validCode = true
	}
	if !validCode {
		return false
	}
	switch f.Stage {
	case SourceFailureStageFTPControlConnect, SourceFailureStageFTPGreeting,
		SourceFailureStageFTPAuthenticate, SourceFailureStageFTPPassiveNegotiate,
		SourceFailureStageFTPPassiveConnect, SourceFailureStageFTPRetrieve,
		SourceFailureStageBorrowParse, SourceFailureStageNasdaqRequest,
		SourceFailureStageNasdaqDecode, SourceFailureStageNasdaqSchema,
		SourceFailureStageWSHContractResolve, SourceFailureStageWSHMetadata,
		SourceFailureStageWSHEvent, SourceFailureStageWSHDecode,
		SourceFailureStageHistoricalFeeRequest, SourceFailureStageHistoricalFeeDecode,
		SourceFailureStageAuthorityPersist, SourceFailureStagePublicSourceRequest,
		SourceFailureStagePublicSourceParse:
		return true
	default:
		return false
	}
}

// Source-refresh states describe scheduler progress separately from the
// observation's evidence quality.
const (
	SourceRefreshCurrent            = "current"
	SourceRefreshNotDue             = "not_due"
	SourceRefreshPending            = "pending"
	SourceRefreshFetchFailed        = "fetch_failed"
	SourceRefreshFetchFailedBackoff = "fetch_failed_backoff"
)

// RegimeConfirmedByTape is the confirmed_by entry of a stress stage that the
// tape confirmed while no cluster did.
const RegimeConfirmedByTape = "tape"

// RegimeSourceMaxAgeSeconds is the served per-cluster staleness policy for
// the cluster's weakest-leg as_of: older than this is unambiguously overdue.
// Wall-clock documentation values sized to each cluster's slowest native
// cadence (VVIX daily close over a weekend, FRED publication lag, a Friday
// gamma compute read on Monday pre-open); the binding eligibility gate uses
// trading-date logic daemon-side. Served so renderers derive their stale
// badges from the wire instead of hardcoding twins. No holiday is sized in:
// a scheduled VVIX close or gamma reading is bounded by its due time instead
// (RegimeScheduledUntil).
func RegimeSourceMaxAgeSeconds(source string) int64 {
	const day = int64(24 * 60 * 60)
	switch source {
	case "vol":
		return 4 * day
	case "credit":
		return 7 * day
	case "funding":
		return 7 * day
	case "fx":
		return 4 * day
	case "gamma":
		return 3 * day
	case "breadth":
		return 4 * day
	default:
		return 0
	}
}

// Early-warning arms, as RegimeWarningOpeners names them. A provisional
// witness is a witness red that does not confirm and carries its cluster:
// "provisional_witness:vol". Cash credit widening has its own arm because it
// warns without a red: the credit cluster can hold the proxy's red, a
// co-sign, at the same time, and a shared name would call that red the
// warning.
const (
	RegimeWarningEligibleRed        = "eligible_red"
	RegimeWarningProvisionalWitness = "provisional_witness"
	RegimeWarningCashWidening       = "cash_widening"
	RegimeWarningThreeYellows       = "three_yellows"
	// RegimeWarningWitnessUnavailable is a stress witness nobody can read
	// beside a co-sign at yellow or red.
	RegimeWarningWitnessUnavailable = "witness_unavailable"
	RegimeWarningSPYTape            = "spy_tape"
	RegimeWarningVIXTape            = "vix_tape"
)

// regimeWarningArm names the early-warning arm that cluster i's evidence
// opens, or "". Only a stress witness opens one: a red that confirms (a
// SourceAgeSeconds returns the whole seconds from asOf to now. It returns 0
// when either time is missing or asOf lies in the future.
func SourceAgeSeconds(now, asOf time.Time) int64 {
	if now.IsZero() || asOf.IsZero() {
		return 0
	}
	age := now.Sub(asOf)
	if age < 0 {
		return 0
	}
	return int64(age.Seconds())
}
