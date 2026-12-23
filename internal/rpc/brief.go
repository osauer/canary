// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Brief constants define the daemon methods and the bounded status, kind,
// monthly-pulse, and acknowledgement vocabularies carried on the wire.
const (
	// MethodBriefSnapshot composes the operator's daily brief. It is a pure
	// read: callers do not supply an origin and the daemon must not stamp,
	// journal, or advance any runtime clock while serving it.
	MethodBriefSnapshot = "brief.snapshot"
	// BriefStatusOK is the normal member of the brief row status vocabulary.
	// Brief row statuses separate risk conditions from data conditions:
	// attention means the underlying VALUES describe a state a trader must
	// look at (latched drawdown, breached tier, active override); degraded
	// and unavailable describe input quality only and must never be used to
	// signal a risk condition, nor vice versa.
	BriefStatusOK          = "ok"
	BriefStatusAttention   = "attention"
	BriefStatusDegraded    = "degraded"
	BriefStatusUnavailable = "unavailable"

	// BriefKindMorning identifies the pre-trade morning brief.
	BriefKindMorning = "morning"
	// BriefKindEOD identifies the end-of-day brief.
	BriefKindEOD = "eod"
	// BriefKindMonthly identifies the monthly governance pulse.
	BriefKindMonthly = "monthly"

	// BriefMonthlyPulseNotDue means the monthly pulse has no current action.
	BriefMonthlyPulseNotDue = "not_due"
	// BriefMonthlyPulseCompleted means the current pulse has valid evidence.
	BriefMonthlyPulseCompleted = "completed"
	// BriefMonthlyPulseBlocked means completion prerequisites are unavailable.
	BriefMonthlyPulseBlocked = "blocked"
)

// BriefSnapshotParams is deliberately empty. In particular it carries no
// origin: reads never gain write authority from their caller.
type BriefSnapshotParams struct{}

// BriefRowState is embedded by every brief row and section. Detail is
// human-facing disclosure; Status is one of ok, attention, degraded, or
// unavailable. Sections roll up their worst child (attention outranks
// degraded) and state completeness in Detail.
type BriefRowState struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// BriefMarketSection groups broad-market and Stress rows.
type BriefMarketSection struct {
	BriefRowState
	Regime  BriefRegimeRow  `json:"regime"`
	Breadth BriefBreadthRow `json:"breadth"`
	Gamma   BriefGammaRow   `json:"gamma"`
	Stress  BriefStressRow  `json:"stress"`
}

// BriefRegimeRow summarizes the current regime lifecycle and verdict.
type BriefRegimeRow struct {
	BriefRowState
	Stage   string `json:"stage,omitempty"`
	Verdict string `json:"verdict,omitempty"`
}

// BriefBreadthRow summarizes breadth values and their observation time. Nil
// metrics mean unavailable, not zero.
type BriefBreadthRow struct {
	BriefRowState
	MemberCount       int       `json:"member_count"`
	Coverage50        int       `json:"coverage_50"`
	Coverage200       int       `json:"coverage_200"`
	CoverageHighsLows int       `json:"coverage_highs_lows"`
	PctAbove50DMA     *float64  `json:"pct_above_50dma,omitempty"`
	PctAbove200DMA    *float64  `json:"pct_above_200dma,omitempty"`
	NetNewHighsPct    *float64  `json:"net_new_highs_pct,omitempty"`
	AsOf              time.Time `json:"as_of,omitzero"`
	DataType          string    `json:"data_type,omitempty"`
}

// BriefGammaRow summarizes the current zero-gamma relationship. Nil values
// mean unavailable, not zero.
type BriefGammaRow struct {
	BriefRowState
	Underlying     string               `json:"underlying,omitempty"`
	Regime         string               `json:"regime,omitempty"`
	Insight        *GammaInsight        `json:"insight,omitempty"`
	Quality        *GammaSignalQuality  `json:"quality,omitempty"`
	WarningDetails []GammaWarningDetail `json:"warning_details,omitempty"`
	ProfileMetrics *GammaProfileMetrics `json:"profile_metrics,omitempty"`
	Spot           *float64             `json:"spot,omitempty"`
	ZeroGamma      *float64             `json:"zero_gamma,omitempty"`
	GapPct         *float64             `json:"gap_pct,omitempty"`
	GammaSign      string               `json:"gamma_sign,omitempty"`
	AsOf           time.Time            `json:"as_of,omitzero"`
}

// BriefStressRow summarizes the current advisory action and severity.
type BriefStressRow struct {
	BriefRowState
	Action   string `json:"action,omitempty"`
	Severity string `json:"severity,omitempty"`
	Summary  string `json:"summary,omitempty"`
}

// BriefCalendarSection groups session and held-name event context.
type BriefCalendarSection struct {
	BriefRowState
	Session      BriefSessionRow       `json:"session"`
	MarketEvents []BriefMarketEventRow `json:"market_events"`
}

// BriefSessionRow reports the official market session and next opening time.
type BriefSessionRow struct {
	BriefRowState
	Market   string    `json:"market,omitempty"`
	State    string    `json:"state,omitempty"`
	IsOpen   bool      `json:"is_open"`
	Open     time.Time `json:"open,omitzero"`
	Close    time.Time `json:"close,omitzero"`
	NextOpen time.Time `json:"next_open,omitzero"`
}

// BriefMarketEventRow summarizes one approved held-name event family.
type BriefMarketEventRow struct {
	BriefRowState
	Kind    string   `json:"kind"` // earnings | halt | ssr | borrow
	Count   int      `json:"count"`
	Symbols []string `json:"symbols,omitempty"`
}

// BriefPortfolioSection groups account, attribution, option-money, and order
// observations.
type BriefPortfolioSection struct {
	BriefRowState
	Account       BriefAccountRow       `json:"account"`
	Movers        BriefMoversRow        `json:"movers"`
	PremiumAtRisk BriefMoneyCoverageRow `json:"premium_at_risk"`
	HedgeCost     BriefMoneyCoverageRow `json:"hedge_cost"`
	WorkingOrders BriefCountRow         `json:"working_orders"`
	// Cash is the cash-like row, present while the cash sweep is enabled.
	Cash *BriefCashRow `json:"cash,omitempty"`
}

// BriefAccountRow reports base-currency equity and P&L. Nil amounts mean the
// observation is unavailable.
type BriefAccountRow struct {
	BriefRowState
	EquityBase   *float64  `json:"equity_base,omitempty"`
	DailyPnLBase *float64  `json:"daily_pnl_base,omitempty"`
	BaseCurrency string    `json:"base_currency,omitempty"`
	AsOf         time.Time `json:"as_of,omitzero"`
}

// BriefMover is one underlying's base-currency daily P&L contribution.
type BriefMover struct {
	Symbol       string  `json:"symbol"`
	DailyPnLBase float64 `json:"daily_pnl_base"`
}

// BriefMoversRow aggregates daily P&L by underlying (stock plus option legs
// per name — the same basis as the Underlyings panel) so the two surfaces
// reconcile. OtherPnLBase/OtherCount carry the residual beyond the top rows
// so the row's implied total matches the account daily P&L attribution.
type BriefMoversRow struct {
	BriefRowState
	Rows         []BriefMover `json:"rows"`
	OtherPnLBase *float64     `json:"other_daily_pnl_base,omitempty"`
	OtherCount   int          `json:"other_count,omitempty"`
}

// BriefMoneyCoverageRow reports a base-currency aggregate and explicit leg
// coverage. AmountBase sums the included legs only; it is nil when every
// candidate leg is excluded.
type BriefMoneyCoverageRow struct {
	BriefRowState
	AmountBase   *float64 `json:"amount_base,omitempty"`
	BaseCurrency string   `json:"base_currency,omitempty"`
	IncludedLegs int      `json:"included_legs"`
	ExcludedLegs int      `json:"excluded_legs"`
	// PctOfRiskCapital is AmountBase as a percentage of the constitution's
	// declared risk capital. Served on the premium-at-risk row only, and nil
	// whenever either side is missing: no amount, no constitution, or an
	// unapproved capital section. Nil is unavailable, never zero.
	PctOfRiskCapital *float64 `json:"pct_of_risk_capital,omitempty"`
}

// BriefCountRow reports an optional count; nil means unavailable, not zero.
type BriefCountRow struct {
	BriefRowState
	Count *int `json:"count,omitempty"`
}

// BriefRiskSection groups capital, latch, override, and policy-drift evidence.
type BriefRiskSection struct {
	BriefRowState
	Capital     BriefCapitalRow     `json:"capital"`
	Latch       BriefLatchRow       `json:"latch"`
	Overrides   BriefOverridesRow   `json:"overrides"`
	PolicyDrift BriefPolicyDriftRow `json:"policy_drift"`
	// Config is present only while part of config.toml runs on defaults.
	Config *BriefConfigRow `json:"config,omitempty"`
}

// BriefConfigRow reports the parts of config.toml the daemon could not read.
// Each runs on Canary's default; only unreadable account-identity pins stop
// the daemon. The row is absent while every part
// reads.
type BriefConfigRow struct {
	BriefRowState
	// Issues names each unreadable part and what is wrong with it.
	Issues []string `json:"issues,omitempty"`
	// AutomationPaused is set while [trading], [auto_trade] or [rulebook]
	// runs on defaults: pre-authorised submission pauses; manual exits,
	// trims and reads continue.
	AutomationPaused bool `json:"automation_paused,omitempty"`
}

// BriefCapitalRow reports drawdown capacity and peak provenance. Pointer
// amounts remain nil when unavailable.
type BriefCapitalRow struct {
	BriefRowState
	Tier             string   `json:"tier,omitempty"`
	Enforcement      string   `json:"enforcement,omitempty"`
	ConsumedPct      *float64 `json:"consumed_pct,omitempty"`
	DrawdownBase     *float64 `json:"drawdown_base,omitempty"`
	AdjustedPeakBase *float64 `json:"adjusted_peak_base,omitempty"`
	// PeakAsOf is when the current adjusted peak was observed. Provenance,
	// not decoration: a peak stamped during a closed session or a reconnect
	// window is the tell that exposes a poisoned observation.
	PeakAsOf     time.Time `json:"peak_as_of,omitzero"`
	BaseCurrency string    `json:"base_currency,omitempty"`
	// The constitution's own figures, so a reader of the row can place the
	// consumed share against the ladder and the budget without opening the
	// policy file. All nil when no constitution is active or its capital
	// section is unapproved; a nil here is "not decided", never zero.
	WarnPct                 *float64 `json:"warn_pct,omitempty"`
	BlockPct                *float64 `json:"block_pct,omitempty"`
	ProtectedFloorBase      *float64 `json:"protected_floor_base,omitempty"`
	DeclaredRiskCapitalBase *float64 `json:"declared_risk_capital_base,omitempty"`
	// EffectiveRiskCapitalBase is the money at risk (max):
	// min(declared_risk_capital, equity − protected_floor). Nil also when
	// no usable equity observation exists.
	EffectiveRiskCapitalBase *float64 `json:"effective_risk_capital_base,omitempty"`
	// RemainingToWarnPct, RemainingToBlockPct and RemainingToBlockBase give
	// pre-cliff drawdown headroom (> 0 before breach, 0 at threshold, < 0 past
	// threshold). All nil unless the constitution is approved and ConsumedPct
	// is measured.
	RemainingToWarnPct   *float64 `json:"remaining_to_warn_pct,omitempty"`
	RemainingToBlockPct  *float64 `json:"remaining_to_block_pct,omitempty"`
	RemainingToBlockBase *float64 `json:"remaining_to_block_base,omitempty"`
}

// BriefLatchRow reports drawdown-latch state and its original trigger.
type BriefLatchRow struct {
	BriefRowState
	Latched bool      `json:"latched"`
	At      time.Time `json:"latched_at,omitzero"`
	// Provisional means the broker statement covering the latch day has not
	// yet confirmed the latch or dissolved it.
	Provisional bool `json:"provisional,omitempty"`
	// Release is how an engaged brake clears: manual (only canary policy
	// reset-drawdown) or automatic (also fresh verified recovery below the
	// block threshold). Empty when no risk policy is loaded.
	Release string `json:"release,omitempty"`
	AgeDays *int   `json:"age_days,omitempty"`
	// ConsumedPctAtLatch is the consumed share recorded when the latch
	// engaged, so later data glitches cannot rewrite why it fired.
	ConsumedPctAtLatch *float64  `json:"consumed_pct_at_latch,omitempty"`
	ReportCoverageTo   time.Time `json:"report_coverage_to,omitzero"`
	ReportCheckedAt    time.Time `json:"report_checked_at,omitzero"`
}

// BriefOverride identifies one active control override and expiry.
type BriefOverride struct {
	Control   string    `json:"control"`
	ExpiresAt time.Time `json:"expires_at"`
}

// BriefOverridesRow lists active overrides; an empty list is conclusive only
// when the embedded row state is OK.
type BriefOverridesRow struct {
	BriefRowState
	Rows []BriefOverride `json:"rows"`
}

// BriefPolicyDriftRow lists sibling-policy pin status.
type BriefPolicyDriftRow struct {
	BriefRowState
	Rows []PolicyPinStatus `json:"rows"`
	// SignoffRequired mirrors inventory.require_signoff; when false the rows
	// are informational disclosure, not blockers.
	SignoffRequired bool `json:"signoff_required,omitempty"`
	// PolicyID and PolicyVersion identify the risk constitution in force,
	// the policy the sibling pins above hang from. A reader comparing two
	// briefs sees a policy_version bump here; both are absent while no
	// constitution is loaded.
	PolicyID      string `json:"policy_id,omitempty"`
	PolicyVersion int    `json:"policy_version,omitempty"`
}

// BriefProcessSection groups reconciliation and recurring process evidence.
type BriefProcessSection struct {
	BriefRowState
	Reconcile    BriefReconcileRow     `json:"reconcile"`
	AutoExtend   BriefAutoExtendRow    `json:"auto_extend"`
	Rules        BriefRulesRow         `json:"rules"`
	MonthlyPulse *BriefMonthlyPulseRow `json:"monthly_pulse,omitempty"`
}

// BriefMonthlyPulseRow has its own status vocabulary rather than embedding
// BriefRowState (whose status is ok|degraded|unavailable). It remains optional
// until the later daemon composition lands, preserving current brief identity.
type BriefMonthlyPulseRow struct {
	Status      string    `json:"status"` // not_due | completed | blocked
	Month       string    `json:"month,omitempty"`
	DueAt       time.Time `json:"due_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
}

// BriefReconcileRow reports the latest reconciliation and its next deadline.
type BriefReconcileRow struct {
	BriefRowState
	LastReconciledAt time.Time `json:"last_reconciled_at,omitzero"`
	Source           string    `json:"source,omitempty"`
	Deadline         time.Time `json:"deadline,omitzero"`
	DaysRemaining    *int      `json:"days_remaining,omitempty"`
}

// BriefAutoExtendRow reports clean-report automatic extension evidence.
type BriefAutoExtendRow struct {
	BriefRowState
	ReportID string    `json:"report_id,omitempty"`
	At       time.Time `json:"at,omitzero"`
}

// BriefRulesRow summarizes current policy adherence. It deliberately uses no
// per-rule identifiers: status counts are the whole payload.
type BriefRulesRow struct {
	BriefRowState
	Pass         int `json:"pass"`
	Info         int `json:"info"`
	Watch        int `json:"watch"`
	Act          int `json:"act"`
	Track        int `json:"track"`
	Unknown      int `json:"unknown"`
	NotEvaluated int `json:"not_evaluated"`
}

// BriefProposalsRow reports how many protection proposals were offered versus
// acted on; no proposal keys, symbols, order references, or tokens reach the wire.
type BriefProposalsRow struct {
	BriefRowState
	Day     string `json:"day,omitempty"`
	Offered int    `json:"offered"`
	Acted   int    `json:"acted"`
}

// BriefReadyProposalsRow reports how many protection proposals the daemon
// currently ranks as actionable for the session ahead, read-only from the
// live proposal snapshot. It is the pre-trade twin of BriefProposalsRow's
// post-trade journal counts, and it carries counts only: no proposal keys,
// symbols, contracts, order references, or preview tokens reach the wire.
// Stating that work is staged is not authority to place it — every submit
// keeps its own gating.
type BriefReadyProposalsRow struct {
	BriefRowState
	// Actionable is the served count of proposals with no blockers; Covered
	// counts those another proposal for the same contract and side stands
	// for; Blocked is the remainder of Total. Zero is a measured zero only
	// when the embedded row state is OK.
	Actionable int `json:"actionable"`
	Blocked    int `json:"blocked"`
	Covered    int `json:"covered,omitempty"`
	// Queued counts the proposals a queued authorisation covers: queued for
	// the open, never ready to act.
	Queued int `json:"queued,omitempty"`
	Total  int `json:"total"`
}

// BriefCapitalEventsRow frames the drawdown latch and adjusted-peak provenance
// as post-trade capital events for the Review movement. The fields mirror the
// existing latch/peak facts; nothing new is invented.
type BriefCapitalEventsRow struct {
	BriefRowState
	Latched            bool      `json:"latched"`
	LatchedAt          time.Time `json:"latched_at,omitzero"`
	LatchProvisional   bool      `json:"latch_provisional,omitempty"`
	LatchAgeDays       *int      `json:"latch_age_days,omitempty"`
	ConsumedPctAtLatch *float64  `json:"consumed_pct_at_latch,omitempty"`
	AdjustedPeakBase   *float64  `json:"adjusted_peak_base,omitempty"`
	PeakAsOf           time.Time `json:"peak_as_of,omitzero"`
	BaseCurrency       string    `json:"base_currency,omitempty"`
	ReportCoverageTo   time.Time `json:"report_coverage_to,omitzero"`
	ReportCheckedAt    time.Time `json:"report_checked_at,omitzero"`
}

// BriefLastSessionRow is the daemon's close capture of the last completed
// session's account Daily P&L: the reqPnL account frame observed at (or on
// the first frame after) that session's official close, keyed by session
// date. Unlike SessionPnL it never moves on off-session marks. Nil
// DailyPnLBase with a populated SessionDate means that close was not captured
// — the daemon was not running and connected inside the capture window — and
// surfaces must say so rather than substitute a drifted running value.
type BriefLastSessionRow struct {
	BriefRowState
	SessionDate  string    `json:"session_date,omitempty"`
	DailyPnLBase *float64  `json:"daily_pnl_base,omitempty"`
	BaseCurrency string    `json:"base_currency,omitempty"`
	SessionClose time.Time `json:"session_close,omitzero"`
	CapturedAt   time.Time `json:"captured_at,omitzero"`
}

// BriefEdgeRow is the compact discovery surface for the latest retrospective
// Edge finding. Detail lives behind edge.snapshot; the daily brief carries no
// execution controls and does not recalculate the finding.
type BriefEdgeRow struct {
	BriefRowState
	State              string   `json:"state"`
	Headline           string   `json:"headline,omitempty"`
	ChangeID           string   `json:"change_id,omitempty"`
	Symbol             string   `json:"symbol,omitempty"`
	Action             string   `json:"action,omitempty"`
	HorizonSessions    int      `json:"horizon_sessions,omitempty"`
	DecisionImpactBase *float64 `json:"decision_impact_base,omitempty"`
	BaseCurrency       string   `json:"base_currency,omitempty"`
	Fingerprint        string   `json:"fingerprint,omitempty"`
}

// BriefReviewSection is the post-trade movement since the last regular close.
// Its rows are a regrouping of existing brief facts (plus the read-only
// proposals-offered-vs-acted derivation, the last-session close capture and
// the latest Edge finding); the section rolls up its worst child like every
// other brief section, except that the Edge row never degrades it.
type BriefReviewSection struct {
	BriefRowState
	SessionPnL    BriefAccountRow       `json:"session_pnl"`
	LastSession   BriefLastSessionRow   `json:"last_session"`
	Edge          BriefEdgeRow          `json:"edge"`
	Attribution   BriefMoversRow        `json:"attribution"`
	Proposals     BriefProposalsRow     `json:"proposals"`
	Overrides     BriefOverridesRow     `json:"overrides"`
	CapitalEvents BriefCapitalEventsRow `json:"capital_events"`
	Rules         BriefRulesRow         `json:"rules"`
	Reconcile     BriefReconcileRow     `json:"reconcile"`
	AutoExtend    BriefAutoExtendRow    `json:"auto_extend"`
	WorkingOrders BriefCountRow         `json:"working_orders"`
}

// BriefReadySection is the pre-trade movement for today. Its rows regroup the
// existing market, calendar, risk-capacity, and desk-readiness facts.
type BriefReadySection struct {
	BriefRowState
	Regime        BriefRegimeRow         `json:"regime"`
	Breadth       BriefBreadthRow        `json:"breadth"`
	Gamma         BriefGammaRow          `json:"gamma"`
	Stress        BriefStressRow         `json:"stress"`
	Session       BriefSessionRow        `json:"session"`
	MarketEvents  []BriefMarketEventRow  `json:"market_events"`
	Capital       BriefCapitalRow        `json:"capital"`
	Latch         BriefLatchRow          `json:"latch"`
	PremiumAtRisk BriefMoneyCoverageRow  `json:"premium_at_risk"`
	HedgeCost     BriefMoneyCoverageRow  `json:"hedge_cost"`
	Proposals     BriefReadyProposalsRow `json:"proposals"`
	PolicyDrift   BriefPolicyDriftRow    `json:"policy_drift"`
	MonthlyPulse  *BriefMonthlyPulseRow  `json:"monthly_pulse,omitempty"`
	// Config is present, at attention, only while part of config.toml runs
	// on Canary's defaults.
	Config *BriefConfigRow `json:"config,omitempty"`
	// Ranked lists every row key present on this section (the BriefReadyRow*
	// JSON names) in Canary's severity order, so a consumer that decodes the
	// section as a map renders it in this order and never sorts it itself.
	// Attention rows come first, then degraded, unavailable and ok rows;
	// a status this build does not know ranks with degraded. Capital (the
	// drawdown tier) and then the latch lead their status group; other ties
	// keep section order. market_events ranks
	// by its worst event row and monthly_pulse by its rollup state.
	Ranked []string `json:"ranked"`
	// Cash is cash and cash equivalents per currency, present while the cash
	// sweep is enabled (BriefReadyRowCash).
	Cash *BriefCashRow `json:"cash,omitempty"`
}

// Ready row keys are the JSON names of BriefReadySection's rows: the
// vocabulary of BriefReadySection.Ranked, and, behind the "ready." prefix, of
// BriefResult.AttentionOrder.
const (
	BriefReadyRowRegime        = "regime"
	BriefReadyRowBreadth       = "breadth"
	BriefReadyRowGamma         = "gamma"
	BriefReadyRowStress        = "stress"
	BriefReadyRowSession       = "session"
	BriefReadyRowMarketEvents  = "market_events"
	BriefReadyRowCapital       = "capital"
	BriefReadyRowLatch         = "latch"
	BriefReadyRowPremiumAtRisk = "premium_at_risk"
	BriefReadyRowHedgeCost     = "hedge_cost"
	BriefReadyRowProposals     = "proposals"
	BriefReadyRowPolicyDrift   = "policy_drift"
	BriefReadyRowMonthlyPulse  = "monthly_pulse"
	BriefReadyRowConfig        = "config"

	// BriefAttentionReadyPrefix and BriefAttentionRulePrefix qualify
	// AttentionOrder entries by family: "ready.<row key>" names a Ready row
	// and "rules.<rule id>" names a Rulebook row in rules.snapshot.
	BriefAttentionReadyPrefix = "ready."
	BriefAttentionRulePrefix  = "rules."
)

// Brief narrative run roles. A run carries text plus at most one role, and a
// role is a claim about the underlying row, not a styling hint: figure marks a
// first-class served number, watch and act may appear only on clauses whose
// own row status or served severity is watch- or act-class. Surfaces map the
// roles to their own register and must never re-derive them.
const (
	BriefRunRoleFigure = "figure"
	BriefRunRoleWatch  = "watch"
	BriefRunRoleAct    = "act"
)

// BriefRun is one typed span of composed narrative text. Runs are text, never
// markup. AccountSensitive marks account-derived monetary figures that the SPA
// must hide with the account-value visibility control. Topic, when set, names
// the closed brief-topic slug the run refers to, so a renderer can navigate to
// the surface that owns the row; it never carries symbols or account data.
type BriefRun struct {
	Text             string `json:"text"`
	Role             string `json:"role,omitempty"`
	AccountSensitive bool   `json:"account_sensitive,omitempty"`
	Topic            string `json:"topic,omitempty"`
}

// BriefParagraph is one composed paragraph as an ordered run sequence.
type BriefParagraph struct {
	Runs []BriefRun `json:"runs,omitempty"`
}

// BriefOverview is the daemon-authored reading order for the compact Brief.
// Runs preserve privacy and severity; observation dates are never inferred from
// the brief generation time. Full rows and narrative remain available as detail.
type BriefOverview struct {
	Assessment []BriefRun       `json:"assessment,omitempty"`
	Attention  []BriefParagraph `json:"attention,omitempty"`
	Context    []BriefParagraph `json:"context,omitempty"`
	Coverage   []BriefParagraph `json:"coverage,omitempty"`
}

// BriefNarrative contains the compact overview and the full daemon-composed prose.
// Presentation revisions do not change the row-derived brief fingerprint.
type BriefNarrative struct {
	Overview *BriefOverview   `json:"overview,omitempty"`
	Lead     []BriefRun       `json:"lead,omitempty"`
	Review   []BriefParagraph `json:"review,omitempty"`
	Ready    []BriefParagraph `json:"ready,omitempty"`
	Coda     []BriefRun       `json:"coda,omitempty"`
}

// BriefResult is the complete typed daily brief, composed as two process
// movements: Review (post-trade since the last regular close) and Ready
// (pre-trade for today). BriefFingerprint hashes the two composed movements,
// bound to the constitution's policy identity when that constitution turns on
// process reminders; AsOf, AttentionOrder and Narrative are deliberately
// outside the content identity. The daemon composes both movements; surfaces
// render them verbatim.
type BriefResult struct {
	AsOf             time.Time          `json:"as_of"`
	BriefFingerprint string             `json:"brief_fingerprint"`
	Review           BriefReviewSection `json:"review"`
	Ready            BriefReadySection  `json:"ready"`
	// AttentionOrder is Canary's one severity order across the Ready rows and
	// the Rulebook, listing only what needs
	// attention: "ready.capital" (the drawdown tier), then "ready.latch", then
	// "rules.<id>" for each alert-mode rule at act in the Rulebook's ranked
	// order, then every other Ready row at attention in Ready.Ranked order.
	// Track-mode rules at act are left out, as they are from the brief's act
	// count. Empty means nothing needs attention, not that inputs are clean.
	// Like the narrative it is an ordering, not part of brief_fingerprint.
	AttentionOrder []string        `json:"attention_order"`
	Narrative      *BriefNarrative `json:"narrative,omitempty"`
}

const (
	// MethodNudgesSnapshot returns the current redacted advisory snapshot.
	MethodNudgesSnapshot = "nudges.snapshot"
)

// Nudge candidate kinds, states, severities, destinations, and the blocking
// drawdown tier mirror the pure risk contract.
const (
	NudgeKindReconcileDue       = risk.NudgeKindReconcileDue
	NudgeKindReconcileException = risk.NudgeKindReconcileException
	NudgeKindShadowWouldBlock   = risk.NudgeKindShadowWouldBlock
	NudgeKindDrawdownLatched    = risk.NudgeKindDrawdownLatched
	NudgeKindPolicyDrift        = risk.NudgeKindPolicyDrift
	NudgeKindConfirmedFlow      = risk.NudgeKindConfirmedFlow
	NudgeKindMonthlyPulse       = risk.NudgeKindMonthlyPulse

	NudgeStateDueSoon  = risk.NudgeStateDueSoon
	NudgeStateOverdue  = risk.NudgeStateOverdue
	NudgeStateOpen     = risk.NudgeStateOpen
	NudgeStateObserved = risk.NudgeStateObserved
	NudgeStateDue      = risk.NudgeStateDue

	NudgeSeverityWatch = risk.NudgeSeverityWatch
	NudgeSeverityAct   = risk.NudgeSeverityAct

	NudgeDestinationMonitor = risk.NudgeDestinationMonitor
	NudgeDestinationAlerts  = risk.NudgeDestinationAlerts
	NudgeDestinationBrief   = risk.NudgeDestinationBrief

	NudgeDrawdownTierBlock = risk.CapitalTierBlock
)

// Nudge input and aggregate health values distinguish ready evidence from
// inactive, suppressed, stale, unavailable, and erroneous inputs.
const (
	NudgeInputStatusOK          = "ok"
	NudgeInputStatusInactive    = "inactive"
	NudgeInputStatusUnapproved  = "unapproved"
	NudgeInputStatusStale       = "stale"
	NudgeInputStatusUnavailable = "unavailable"
	NudgeInputStatusError       = "error"

	NudgeAggregateReady      = "ready"
	NudgeAggregateSuppressed = "suppressed"
	NudgeAggregateDegraded   = "degraded"
)

// Nudge source-health reasons are allowlisted tokens. Raw errors, paths,
// upstream fingerprints, and broker text do not belong on this contract.
const (
	NudgeHealthReasonNone                       = ""
	NudgeHealthReasonPolicyUnapproved           = "policy_unapproved"
	NudgeHealthReasonCadenceUnapproved          = "cadence_unapproved"
	NudgeHealthReasonEvidenceStale              = "evidence_stale"
	NudgeHealthReasonSourceUnavailable          = "source_unavailable"
	NudgeHealthReasonEvaluationError            = "evaluation_error"
	NudgeHealthReasonCoverageUnavailable        = "coverage_unavailable"
	NudgeHealthReasonProcessRemindersNotEnabled = "process_reminders_not_enabled"
	NudgeHealthReasonInvalid                    = "invalid_health"
)

// NudgesSnapshotParams is empty because nudges.snapshot is a
// gateway-independent, side-effect-free read.
type NudgesSnapshotParams struct{}

// MarshalJSON emits the canonical empty object and never JSON null.
func (NudgesSnapshotParams) MarshalJSON() ([]byte, error) {
	return []byte("{}"), nil
}

// UnmarshalJSON accepts only an exact empty object.
func (params *NudgesSnapshotParams) UnmarshalJSON(data []byte) error {
	type wire NudgesSnapshotParams
	var decoded wire
	if err := decodeExactNudgeJSONObject(data, nil, &decoded); err != nil {
		return err
	}
	*params = NudgesSnapshotParams(decoded)
	return nil
}

func decodeExactNudgeJSONObject(data []byte, allowedKeys []string, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := opening.(json.Delim); !ok || delimiter != '{' {
		return errors.New("nudge JSON value must be an object")
	}

	allowed := make(map[string]struct{}, len(allowedKeys))
	for _, key := range allowedKeys {
		allowed[key] = struct{}{}
	}
	seen := make(map[string]struct{}, len(allowedKeys))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("nudge JSON object contains a non-string key")
		}
		if _, ok := allowed[key]; !ok {
			return fmt.Errorf("nudge JSON object contains unknown key %q", key)
		}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("nudge JSON object contains duplicate key %q", key)
		}
		seen[key] = struct{}{}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return err
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return fmt.Errorf("nudge JSON object key %q must not be null", key)
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return errors.New("nudge JSON object is not closed")
	}
	for _, key := range allowedKeys {
		if _, ok := seen[key]; !ok {
			return fmt.Errorf("nudge JSON object is missing key %q", key)
		}
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing nudge JSON value")
		}
		return err
	}
	return json.Unmarshal(data, destination)
}

// NudgeCandidate is intentionally lockscreen-safe. Its title and body are
// daemon-authored enum templates; Fingerprint is an opaque semantic identity.
type NudgeCandidate struct {
	Fingerprint string    `json:"fingerprint"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	Severity    string    `json:"severity"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	OccurredAt  time.Time `json:"occurred_at,omitzero"`
	DueAt       time.Time `json:"due_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	Destination string    `json:"destination"`
}

// NudgeInputHealth reports one input's allowlisted status and reason. A zero
// AsOf is invalid and is normalized to error rather than treated as current.
type NudgeInputHealth struct {
	Status string    `json:"status"` // ok | unapproved | stale | unavailable | error
	Reason string    `json:"reason,omitempty"`
	AsOf   time.Time `json:"as_of,omitzero"`
}

// NudgeSourceHealth is separate from app polling/relay health. Fixed fields
// prevent generic notes, raw fingerprints, or unknown source names from
// widening the wire contract.
type NudgeSourceHealth struct {
	Aggregate      string           `json:"aggregate"` // ready | suppressed | degraded
	Policy         NudgeInputHealth `json:"policy"`
	Reconciliation NudgeInputHealth `json:"reconciliation"`
	Capital        NudgeInputHealth `json:"capital"`
	Pins           NudgeInputHealth `json:"pins"`
	Cadence        NudgeInputHealth `json:"cadence"`
	ConfirmedFlow  NudgeInputHealth `json:"confirmed_flow"`
}

type nudgeHealthSource uint8

const (
	nudgeHealthSourcePolicy nudgeHealthSource = iota
	nudgeHealthSourceReconciliation
	nudgeHealthSourceCapital
	nudgeHealthSourcePins
	nudgeHealthSourceCadence
	nudgeHealthSourceConfirmedFlow
)

// NormalizeNudgeSourceHealth is the mandatory wire boundary. It removes raw
// or incoherent status/reason values, preserves missing timestamps as missing,
// and derives Aggregate rather than trusting caller-provided state.
func NormalizeNudgeSourceHealth(health NudgeSourceHealth, candidateCount int) NudgeSourceHealth {
	health.Policy = normalizeNudgeInputHealth(health.Policy, nudgeHealthSourcePolicy)
	health.Reconciliation = normalizeNudgeInputHealth(health.Reconciliation, nudgeHealthSourceReconciliation)
	health.Capital = normalizeNudgeInputHealth(health.Capital, nudgeHealthSourceCapital)
	health.Pins = normalizeNudgeInputHealth(health.Pins, nudgeHealthSourcePins)
	health.Cadence = normalizeNudgeInputHealth(health.Cadence, nudgeHealthSourceCadence)
	health.ConfirmedFlow = normalizeNudgeInputHealth(health.ConfirmedFlow, nudgeHealthSourceConfirmedFlow)
	health.Aggregate = aggregateNormalizedNudgeSourceHealth(health, candidateCount)
	return health
}

func normalizeNudgeInputHealth(health NudgeInputHealth, source nudgeHealthSource) NudgeInputHealth {
	validPair := false
	if !health.AsOf.IsZero() {
		switch health.Status {
		case NudgeInputStatusOK:
			validPair = health.Reason == NudgeHealthReasonNone
		case NudgeInputStatusInactive:
			validPair = (source == nudgeHealthSourcePolicy || source == nudgeHealthSourceCadence || source == nudgeHealthSourceConfirmedFlow) &&
				health.Reason == NudgeHealthReasonProcessRemindersNotEnabled
		case NudgeInputStatusUnapproved:
			validPair = health.Reason == NudgeHealthReasonPolicyUnapproved ||
				health.Reason == NudgeHealthReasonCadenceUnapproved
		case NudgeInputStatusStale:
			validPair = health.Reason == NudgeHealthReasonEvidenceStale
		case NudgeInputStatusUnavailable:
			validPair = health.Reason == NudgeHealthReasonSourceUnavailable ||
				health.Reason == NudgeHealthReasonCoverageUnavailable
		case NudgeInputStatusError:
			validPair = health.Reason == NudgeHealthReasonEvaluationError || health.Reason == NudgeHealthReasonInvalid
		}
	}
	if !validPair {
		health.Status = NudgeInputStatusError
		health.Reason = NudgeHealthReasonInvalid
	}
	return health
}

func aggregateNormalizedNudgeSourceHealth(health NudgeSourceHealth, candidateCount int) string {
	inputs := [...]NudgeInputHealth{
		health.Policy,
		health.Reconciliation,
		health.Capital,
		health.Pins,
		health.Cadence,
		health.ConfirmedFlow,
	}
	allReady := true
	for _, input := range inputs {
		if input.Status != NudgeInputStatusOK &&
			!(input.Status == NudgeInputStatusInactive && input.Reason == NudgeHealthReasonProcessRemindersNotEnabled) {
			allReady = false
			break
		}
	}
	if allReady {
		return NudgeAggregateReady
	}
	if candidateCount <= 0 {
		return NudgeAggregateSuppressed
	}
	return NudgeAggregateDegraded
}

type nudgeSourceHealthWire NudgeSourceHealth

// MarshalJSON prevents standalone source-health values from carrying a false
// ready aggregate. Without result candidate context, partial health is
// conservatively suppressed.
func (health NudgeSourceHealth) MarshalJSON() ([]byte, error) {
	normalized := NormalizeNudgeSourceHealth(health, 0)
	return json.Marshal(nudgeSourceHealthWire(normalized))
}

// NudgesSnapshotResult is the daemon-authored advisory nudge snapshot. An
// empty Candidates slice is reassuring only when SourceHealth is ready.
type NudgesSnapshotResult struct {
	AsOf                  time.Time                   `json:"as_of"`
	Candidates            []NudgeCandidate            `json:"candidates"`
	SourceHealth          NudgeSourceHealth           `json:"source_health"`
	Reconciliation        *ReconAutomationStatus      `json:"reconciliation,omitempty"`
	ConfirmedFlowCoverage *NudgeConfirmedFlowCoverage `json:"confirmed_flow_coverage,omitempty"`
	Context               *NudgeSnapshotContext       `json:"context,omitempty"`
}

// NudgeSnapshotContext is visible snapshot detail, never candidate or push
// copy. Its concrete summaries deliberately admit no arbitrary display text.
type NudgeSnapshotContext struct {
	Shadow   *NudgeShadowSummary   `json:"shadow,omitempty"`
	Drawdown *NudgeDrawdownSummary `json:"drawdown,omitempty"`
}

// NudgeShadowSummary reports the redacted number of shadow findings.
type NudgeShadowSummary struct {
	Count int `json:"count"`
}

// NudgeDrawdownSummary reports the active tier and optional consumption. A nil
// percentage means the value is unavailable, not zero.
type NudgeDrawdownSummary struct {
	Tier        string   `json:"tier"`
	ConsumedPct *float64 `json:"consumed_pct"`
}

// NudgeConfirmedFlowCoverage discloses the redacted observation boundary.
type NudgeConfirmedFlowCoverage struct {
	CoverageFrom time.Time `json:"coverage_from"`
}

// MarshalJSON validates and canonicalizes health and candidates before
// encoding the snapshot.
func (result NudgesSnapshotResult) MarshalJSON() ([]byte, error) {
	normalizedHealth, candidates, err := validateNudgeSnapshot(result)
	if err != nil {
		return nil, err
	}
	wire := struct {
		AsOf                  time.Time                   `json:"as_of"`
		Candidates            []NudgeCandidate            `json:"candidates"`
		SourceHealth          nudgeSourceHealthWire       `json:"source_health"`
		Reconciliation        *ReconAutomationStatus      `json:"reconciliation,omitempty"`
		ConfirmedFlowCoverage *NudgeConfirmedFlowCoverage `json:"confirmed_flow_coverage,omitempty"`
		Context               *NudgeSnapshotContext       `json:"context,omitempty"`
	}{
		AsOf:                  result.AsOf,
		Candidates:            candidates,
		SourceHealth:          nudgeSourceHealthWire(normalizedHealth),
		Reconciliation:        result.Reconciliation,
		ConfirmedFlowCoverage: result.ConfirmedFlowCoverage,
		Context:               result.Context,
	}
	return json.Marshal(wire)
}

// IsCleanEmpty reports whether the snapshot is valid, fully covered, and has
// neither candidates nor contextual findings.
func (result NudgesSnapshotResult) IsCleanEmpty() bool {
	normalized, candidates, err := validateNudgeSnapshot(result)
	if err != nil {
		return false
	}
	return len(candidates) == 0 && result.Context == nil && normalized.Aggregate == NudgeAggregateReady
}

func validateNudgeSnapshot(result NudgesSnapshotResult) (NudgeSourceHealth, []NudgeCandidate, error) {
	normalizedHealth := NormalizeNudgeSourceHealth(result.SourceHealth, len(result.Candidates))
	if result.Reconciliation != nil {
		if err := ValidateReconAutomationStatus(*result.Reconciliation); err != nil {
			return NudgeSourceHealth{}, nil, err
		}
	}
	if err := validateNudgeSnapshotConfirmedFlowCoherence(result.AsOf, result.ConfirmedFlowCoverage, normalizedHealth.ConfirmedFlow); err != nil {
		return NudgeSourceHealth{}, nil, err
	}
	if err := validateNudgeSnapshotSourceHealthTimestamps(result.AsOf, normalizedHealth); err != nil {
		return NudgeSourceHealth{}, nil, err
	}
	candidates := make([]NudgeCandidate, len(result.Candidates))
	for i, candidate := range result.Candidates {
		canonical, err := canonicalizeRPCNudgeCandidate(candidate)
		if err != nil {
			return NudgeSourceHealth{}, nil, fmt.Errorf("invalid nudge candidate at index %d: %w", i, err)
		}
		if err := validateNudgeCandidateSnapshotTime(result.AsOf, canonical); err != nil {
			return NudgeSourceHealth{}, nil, fmt.Errorf("invalid nudge candidate at index %d: %w", i, err)
		}
		candidates[i] = canonical
	}
	if err := validateNudgeSnapshotContext(result.Context, candidates); err != nil {
		return NudgeSourceHealth{}, nil, err
	}
	return normalizedHealth, candidates, nil
}

func validateNudgeCandidateSnapshotTime(asOf time.Time, candidate NudgeCandidate) error {
	if candidate.OccurredAt.After(asOf) {
		return errors.New("nudge candidate occurrence time is after snapshot as_of")
	}
	switch {
	case candidate.Kind == NudgeKindReconcileDue && candidate.State == NudgeStateDueSoon:
		if candidate.DueAt.Before(asOf) {
			return errors.New("reconcile due-soon deadline is before snapshot as_of")
		}
	case candidate.Kind == NudgeKindReconcileDue && candidate.State == NudgeStateOverdue:
		if candidate.DueAt.After(asOf) {
			return errors.New("reconcile overdue deadline is after snapshot as_of")
		}
	case candidate.Kind == NudgeKindMonthlyPulse && candidate.State == NudgeStateOpen:
		if candidate.DueAt.After(asOf) {
			return errors.New("monthly pulse deadline is after snapshot as_of")
		}
	}
	return nil
}

func validateNudgeSnapshotContext(context *NudgeSnapshotContext, candidates []NudgeCandidate) error {
	if context != nil && context.Shadow == nil && context.Drawdown == nil {
		return errors.New("nudge snapshot context is empty")
	}
	shadowCandidates := 0
	drawdownCandidates := 0
	for _, candidate := range candidates {
		switch {
		case candidate.Kind == NudgeKindShadowWouldBlock && candidate.State == NudgeStateObserved:
			shadowCandidates++
		case candidate.Kind == NudgeKindDrawdownLatched && candidate.State == NudgeStateOpen:
			drawdownCandidates++
		}
	}
	if shadowCandidates > 1 {
		return errors.New("nudge snapshot has duplicate shadow context candidates")
	}
	if drawdownCandidates > 1 {
		return errors.New("nudge snapshot has duplicate drawdown context candidates")
	}

	var shadow *NudgeShadowSummary
	var drawdown *NudgeDrawdownSummary
	if context != nil {
		shadow = context.Shadow
		drawdown = context.Drawdown
	}
	if (shadowCandidates == 1) != (shadow != nil) {
		return errors.New("nudge snapshot shadow summary and candidate are incoherent")
	}
	if shadow != nil && shadow.Count < 1 {
		return errors.New("nudge snapshot shadow count must be positive")
	}
	if (drawdownCandidates == 1) != (drawdown != nil) {
		return errors.New("nudge snapshot drawdown summary and candidate are incoherent")
	}
	if drawdown != nil {
		if drawdown.Tier != NudgeDrawdownTierBlock {
			return errors.New("nudge snapshot drawdown tier must be block")
		}
		if drawdown.ConsumedPct != nil && (math.IsNaN(*drawdown.ConsumedPct) || math.IsInf(*drawdown.ConsumedPct, 0) || *drawdown.ConsumedPct < 0) {
			return errors.New("nudge snapshot drawdown consumed_pct must be finite and non-negative")
		}
	}
	return nil
}

func validateNudgeSnapshotSourceHealthTimestamps(asOf time.Time, health NudgeSourceHealth) error {
	inputs := [...]struct {
		name string
		asOf time.Time
	}{
		{name: "policy", asOf: health.Policy.AsOf},
		{name: "reconciliation", asOf: health.Reconciliation.AsOf},
		{name: "capital", asOf: health.Capital.AsOf},
		{name: "pins", asOf: health.Pins.AsOf},
		{name: "cadence", asOf: health.Cadence.AsOf},
		{name: "confirmed_flow", asOf: health.ConfirmedFlow.AsOf},
	}
	for _, input := range inputs {
		if !input.asOf.IsZero() && input.asOf.After(asOf) {
			return fmt.Errorf("nudge snapshot %s source health is after as_of", input.name)
		}
	}
	return nil
}

func validateNudgeSnapshotConfirmedFlowCoherence(
	asOf time.Time,
	coverage *NudgeConfirmedFlowCoverage,
	confirmedFlowHealth NudgeInputHealth,
) error {
	if asOf.IsZero() {
		return errors.New("nudge snapshot is missing as_of")
	}
	if coverage == nil {
		if confirmedFlowHealth.Status == NudgeInputStatusOK {
			return errors.New("nudge snapshot has ready confirmed-flow health without coverage")
		}
		return nil
	}
	if coverage.CoverageFrom.IsZero() {
		return errors.New("nudge snapshot confirmed-flow coverage is missing coverage_from")
	}
	if coverage.CoverageFrom.After(asOf) {
		return errors.New("nudge snapshot confirmed-flow coverage is after as_of")
	}
	if !confirmedFlowHealth.AsOf.IsZero() && coverage.CoverageFrom.After(confirmedFlowHealth.AsOf) {
		return errors.New("nudge snapshot confirmed-flow coverage is newer than source health")
	}
	return nil
}

func canonicalizeRPCNudgeCandidate(candidate NudgeCandidate) (NudgeCandidate, error) {
	canonical, err := risk.CanonicalizeNudgeCandidate(risk.NudgeCandidate{
		Fingerprint: candidate.Fingerprint,
		Kind:        candidate.Kind,
		State:       candidate.State,
		Severity:    candidate.Severity,
		Title:       candidate.Title,
		Body:        candidate.Body,
		OccurredAt:  candidate.OccurredAt,
		DueAt:       candidate.DueAt,
		ExpiresAt:   candidate.ExpiresAt,
		Destination: candidate.Destination,
	})
	if err != nil {
		return NudgeCandidate{}, err
	}
	return NudgeCandidate{
		Fingerprint: canonical.Fingerprint,
		Kind:        canonical.Kind,
		State:       canonical.State,
		Severity:    canonical.Severity,
		Title:       canonical.Title,
		Body:        canonical.Body,
		OccurredAt:  canonical.OccurredAt,
		DueAt:       canonical.DueAt,
		ExpiresAt:   canonical.ExpiresAt,
		Destination: canonical.Destination,
	}, nil
}

// Post-trade reconciliation contract (internal-docs/design/post-trade-truth.md).
// recon.snapshot is read-only and works from retained statement files;
// recon.dismiss is a human-only governance write. Nothing here touches
// broker writes, submit eligibility, or the order path.

const (
	// MethodReconSnapshot regenerates and returns the reconciliation
	// report from retained Flex statements and the declared capital-event
	// ledger. Params may request a background statement fetch.
	MethodReconSnapshot = "recon.snapshot"
	// MethodReconCheck requests one broker-report check and returns an
	// immediate, typed receipt. It is broker-read-only and never signs off,
	// dismisses an exception, or changes trading controls.
	MethodReconCheck = "recon.check"
	// MethodReconStatus returns only the redacted daily automation state. It
	// deliberately omits report rows, amounts, account data, and identifiers.
	MethodReconStatus = "recon.status"
	// MethodReconBacktest builds the full-window backtest report: every
	// statement flow labeled for the operator's flow-list review, plus the
	// capital-ladder replay over the statement equity series
	// (accelerated retained-statement replay gate).
	// Measurement only — it changes no matching, sign-off, or enforcement.
	MethodReconBacktest = "recon.backtest"
	// MethodReconDismiss records a human resolution for one exception
	// line: reviewed, explained, deliberately not a ledger event.
	MethodReconDismiss = "recon.dismiss"
)

const (
	// ReconCheckOutcomeStarted means a new asynchronous check was accepted.
	ReconCheckOutcomeStarted = "started"
	// ReconCheckOutcomeAlreadyChecking means an existing check remains active.
	ReconCheckOutcomeAlreadyChecking = "already_checking"
	// ReconCheckOutcomeCooldown means retry is deferred by daemon cadence.
	ReconCheckOutcomeCooldown = "cooldown"
	// ReconCheckOutcomeActionRequired means automation cannot proceed without
	// resolving the redacted status reason.
	ReconCheckOutcomeActionRequired = "action_required"
)

// ReconCheckParams is deliberately an exact empty object. The paired app
// cannot smuggle report, account, policy, or trading instructions into this
// read-only action.
type ReconCheckParams struct{}

// MarshalJSON emits the canonical empty-object request.
func (ReconCheckParams) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

// UnmarshalJSON accepts only an exact empty object.
func (params *ReconCheckParams) UnmarshalJSON(data []byte) error {
	type wire ReconCheckParams
	var decoded wire
	if err := decodeExactNudgeJSONObject(data, nil, &decoded); err != nil {
		return err
	}
	*params = ReconCheckParams(decoded)
	return nil
}

// ReconStatusParams is an exact empty object because status scope is
// daemon-owned and callers cannot request private report detail.
type ReconStatusParams struct{}

// MarshalJSON emits the canonical empty-object request.
func (ReconStatusParams) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

// UnmarshalJSON accepts only an exact empty object.
func (params *ReconStatusParams) UnmarshalJSON(data []byte) error {
	type wire ReconStatusParams
	var decoded wire
	if err := decodeExactNudgeJSONObject(data, nil, &decoded); err != nil {
		return err
	}
	*params = ReconStatusParams(decoded)
	return nil
}

// Daily broker-report automation states. These values are deliberately
// narrow and prose-free so paired surfaces can render their own plain copy
// without exposing broker responses, local paths, or statement contents.
const (
	ReconReportStateWaiting        = "waiting"
	ReconReportStateDue            = "due"
	ReconReportStateChecking       = "checking"
	ReconReportStateCurrent        = "current"
	ReconReportStateRetryScheduled = "retry_scheduled"
	ReconReportStateActionRequired = "action_required"
	ReconReportStateUnavailable    = "unavailable"

	ReconReportReasonNone                 = ""
	ReconReportReasonBeforeDailyWindow    = "before_daily_window"
	ReconReportReasonCoveragePending      = "coverage_pending"
	ReconReportReasonReportNotReady       = "report_not_ready"
	ReconReportReasonServiceBusy          = "service_busy"
	ReconReportReasonRateLimited          = "rate_limited"
	ReconReportReasonNetworkUnavailable   = "network_unavailable"
	ReconReportReasonFlexDisabled         = "flex_disabled"
	ReconReportReasonQueryMissing         = "query_missing"
	ReconReportReasonTokenMissing         = "token_missing"
	ReconReportReasonTokenInvalid         = "token_invalid"
	ReconReportReasonTokenExpired         = "token_expired"
	ReconReportReasonQueryInvalid         = "query_invalid"
	ReconReportReasonIPRestricted         = "ip_restricted"
	ReconReportReasonServiceInactive      = "service_inactive"
	ReconReportReasonResponseInvalid      = "response_invalid"
	ReconReportReasonReportInvalid        = "report_invalid"
	ReconReportReasonStorageFailed        = "storage_failed"
	ReconReportReasonProjectionFailed     = "projection_failed"
	ReconReportReasonAuthorityUnavailable = "authority_unavailable"

	ReconEvaluationStateWaiting           = "waiting"
	ReconEvaluationStateChecking          = "checking"
	ReconEvaluationStateComplete          = "complete"
	ReconEvaluationStateAttentionRequired = "attention_required"
	ReconEvaluationStateFailed            = "failed"

	ReconEvaluationReasonNone                 = ""
	ReconEvaluationReasonReportPending        = "report_pending"
	ReconEvaluationReasonAccountValuePending  = "account_value_pending"
	ReconEvaluationReasonExceptionsNeedReview = "exceptions_need_review"
	ReconEvaluationReasonAccountValueMismatch = "account_value_mismatch"
	ReconEvaluationReasonEvaluationFailed     = "evaluation_failed"
	ReconEvaluationReasonPolicyUnapproved     = "policy_unapproved"
	// ReconEvaluationReasonReportStale: the newest statement, or the day
	// its equity pairs with, is older than recon.max_report_age_days, so a
	// clean report extends nothing until a fresher one lands
	// (attention_required). ReconEvaluationReasonEvaluationPending: the
	// report is clean and not yet extended; Detail says what extends it
	// (waiting). Both read evaluation_failed in older builds.
	ReconEvaluationReasonReportStale       = "report_stale"
	ReconEvaluationReasonEvaluationPending = "evaluation_pending"
)

// Recon report statuses.
const (
	ReconStatusActive      = "active"      // report produced under approved recon keys
	ReconStatusUnapproved  = "unapproved"  // [recon] policy keys missing; no matching possible
	ReconStatusUnavailable = "unavailable" // no retained statements yet
	ReconStatusDegraded    = "degraded"    // report produced but some retained files failed to parse
)

// Recon exception categories.
const (
	ReconMissingFromLedger = "missing_from_ledger"
	ReconLedgerOnly        = "ledger_only"
	ReconAmountMismatch    = "amount_mismatch"
	ReconDateMismatch      = "date_mismatch"
	ReconAmbiguous         = "ambiguous"
	ReconUncategorized     = "uncategorized"
)

// ReconBaseline is not an exception category. It identifies pre-genesis
// statement flows whose one valid treatment is inclusion in the seeded
// baseline.
const ReconBaseline = "baseline"

// ReconConfirmed is a normal v3 statement-authoritative flow. It is
// disclosed and report-id-pinned, but is not an exception or a signature
// target because declarations are optional after the authority flip.
const ReconConfirmed = "confirmed"

// ReconSnapshotParams tunes one snapshot call.
type ReconSnapshotParams struct {
	// Refresh kicks one background statement fetch (single-flight); the
	// returned report is still built from already-retained files.
	Refresh bool `json:"refresh,omitempty"`
}

// ReconException is the shared row shape for an exception or disclosed flow.
// Amounts are base-currency and stay on this local surface.
type ReconException struct {
	LineID      string    `json:"line_id"`
	Category    string    `json:"category"`
	Type        string    `json:"type,omitempty"`
	Description string    `json:"description,omitempty"`
	ValueDate   time.Time `json:"value_date,omitzero"`
	AmountBase  *float64  `json:"amount_base,omitempty"`
	// EventAt/EventAmountBase reference the declared event side of a
	// mismatch or ledger_only exception.
	EventAt         time.Time `json:"event_at,omitzero"`
	EventAmountBase *float64  `json:"event_amount_base,omitempty"`
	// PreGenesis marks a flow value-dated before the runtime capital
	// state's genesis. Such usable statement flows are returned in
	// ReconResult.Baseline when the runtime state is seeded.
	PreGenesis    bool   `json:"pre_genesis,omitempty"`
	Note          string `json:"note,omitempty"`
	Dismissed     bool   `json:"dismissed,omitempty"`
	DismissReason string `json:"dismiss_reason,omitempty"`
}

// ReconEquityCheck retains the original observations and compares an independent
// runtime book only after repricing it at the statement's closing marks and FX.
// SameDay alone is diagnostic, never proof of a common valuation basis.
type ReconEquityCheck struct {
	StatementDate       time.Time               `json:"statement_date,omitzero"`
	StatementTotalBase  float64                 `json:"statement_total_base"`
	RuntimeEquityBase   *float64                `json:"runtime_equity_base,omitempty"`
	RuntimeAsOf         time.Time               `json:"runtime_as_of,omitzero"`
	DivergencePct       *float64                `json:"divergence_pct,omitempty"`
	SameDay             bool                    `json:"same_day"`
	Comparability       string                  `json:"comparability,omitempty"`
	ComparedRuntimeBase *float64                `json:"compared_runtime_base,omitempty"`
	RawDivergencePct    *float64                `json:"raw_divergence_pct,omitempty"`
	Evidence            *ReconValuationEvidence `json:"evidence,omitempty"`
}

// ReconRuntimeValuation is the retained broker observation, before any repair
// of missing FX rates for display. Scope is supplied by its capital document.
type ReconRuntimeValuation struct {
	AsOf         time.Time                       `json:"as_of"`
	BaseCurrency string                          `json:"base_currency"`
	EquityBase   float64                         `json:"equity_base"`
	Reason       string                          `json:"reason,omitempty"`
	Currencies   map[string]ReconNativeValuation `json:"currencies"`
	Positions    []ReconPositionValuation        `json:"positions"`
}

// ReconNativeValuation preserves one observed native NLV and its FX rate.
// FXSource and FXObservedAt are set when the broker's account rows gave no
// usable rate and FXRate is a live quote; without them FXRate is the account
// row's own value.
type ReconNativeValuation struct {
	StockValueReported  string    `json:"stock_value_reported,omitempty"`
	OptionValueReported string    `json:"option_value_reported,omitempty"`
	Equity              float64   `json:"equity"`
	FXRate              float64   `json:"fx_rate"`
	FXSource            string    `json:"fx_source,omitempty"`
	FXObservedAt        time.Time `json:"fx_observed_at,omitzero"`
}

// ReconPositionValuation identifies a marked exact-contract position.
type ReconPositionValuation struct {
	ConID       int64     `json:"con_id"`
	Currency    string    `json:"currency"`
	AssetClass  string    `json:"asset_class"`
	Quantity    float64   `json:"quantity"`
	Multiplier  float64   `json:"multiplier"`
	MarketValue float64   `json:"market_value"`
	Mark        float64   `json:"mark"`
	ObservedAt  time.Time `json:"observed_at"`
}

// ReconValuationEvidence contains the reproducible inputs and adjustments.
// No policy threshold or guessed exchange rate is introduced by normalization.
type ReconValuationEvidence struct {
	Basis                  string                   `json:"basis"`
	Runtime                ReconRuntimeValuation    `json:"runtime"`
	StatementGeneratedAt   time.Time                `json:"statement_generated_at"`
	StatementFingerprint   string                   `json:"statement_fingerprint"`
	StatementRates         map[string]float64       `json:"statement_rates"`
	StatementPositions     []ReconPositionValuation `json:"statement_positions"`
	FXAdjustmentBase       float64                  `json:"fx_adjustment_base"`
	MarketAdjustmentBase   float64                  `json:"market_adjustment_base"`
	UnallocatedRuntimeBase float64                  `json:"unallocated_runtime_base"`
}

// ReconBacktestFlow labels one statement flow for the operator's full-window
// flow-list review.
type ReconBacktestFlow struct {
	LineID      string    `json:"line_id"`
	Type        string    `json:"type,omitempty"`
	Description string    `json:"description,omitempty"`
	ValueDate   time.Time `json:"value_date,omitzero"`
	AmountBase  *float64  `json:"amount_base,omitempty"`
	PreGenesis  bool      `json:"pre_genesis,omitempty"`
	// Status is "matched", ReconBaseline, or the recon exception category
	// the flow carries on the current report.
	Status    string `json:"status"`
	Dismissed bool   `json:"dismissed,omitempty"`
}

// ReconBacktestCrossing compares the first replayed crossing of one capital
// tier with the runtime journal observation, when recorded.
type ReconBacktestCrossing struct {
	Tier                string    `json:"tier"` // warn | block
	ReplayedAt          time.Time `json:"replayed_at,omitzero"`
	ReplayedConsumedPct float64   `json:"replayed_consumed_pct"`
	RuntimeAt           time.Time `json:"runtime_at,omitzero"`
}

// ReconBacktestReplay is the capital-ladder replay over broker statement EOD
// equity, with the comparable runtime observations disclosed alongside it.
type ReconBacktestReplay struct {
	Days                       int                     `json:"days"`
	FirstDay                   time.Time               `json:"first_day,omitzero"`
	LastDay                    time.Time               `json:"last_day,omitzero"`
	ReplayedPeakBase           float64                 `json:"replayed_peak_base"`
	ReplayedPeakAt             time.Time               `json:"replayed_peak_at,omitzero"`
	RuntimePeakBase            *float64                `json:"runtime_peak_base,omitempty"`
	RuntimePeakAt              time.Time               `json:"runtime_peak_at,omitzero"`
	PeakDivergencePct          *float64                `json:"peak_divergence_pct,omitempty"`
	Crossings                  []ReconBacktestCrossing `json:"crossings,omitempty"`
	RawSameDayComparisons      int                     `json:"raw_same_day_comparisons"`
	MaxRawSameDayDivergencePct *float64                `json:"max_raw_same_day_divergence_pct,omitempty"`
	SameDayComparisons         int                     `json:"same_day_comparisons"`
	MaxSameDayDivergencePct    *float64                `json:"max_same_day_divergence_pct,omitempty"`
	Notes                      []string                `json:"notes,omitempty"`
}

// ReconBacktestResult is the full-window recon backtest payload. It is
// read-only measurement and changes no matching, sign-off, or enforcement.
type ReconBacktestResult struct {
	AsOf               time.Time            `json:"as_of"`
	Status             string               `json:"status"`
	ReportID           string               `json:"report_id,omitempty"`
	StatementAsOf      time.Time            `json:"statement_as_of,omitzero"`
	CoverageFrom       time.Time            `json:"coverage_from,omitzero"`
	CoverageTo         time.Time            `json:"coverage_to,omitzero"`
	GenesisAt          time.Time            `json:"genesis_at,omitzero"`
	PolicyFingerprint  *Fingerprint         `json:"policy_fingerprint,omitempty"`
	Flows              []ReconBacktestFlow  `json:"flows,omitempty"`
	FlowCounts         map[string]int       `json:"flow_counts,omitempty"`
	ClassifiedCounts   map[string]int       `json:"classified_counts,omitempty"`
	UncategorizedCount int                  `json:"uncategorized_count"`
	EquityDays         int                  `json:"equity_days"`
	Replay             *ReconBacktestReplay `json:"replay,omitempty"`
	Message            string               `json:"message,omitempty"`
	InputHealth        []SourceHealth       `json:"input_health,omitempty"`
}

// ReconFetchStatus reports statement-source health. It never carries the
// token or any request detail.
type ReconFetchStatus struct {
	Configured         bool      `json:"configured"`
	State              string    `json:"state"`
	Reason             string    `json:"reason,omitempty"`
	ExpectedCoverageTo time.Time `json:"expected_coverage_to,omitzero"`
	CoverageTo         time.Time `json:"coverage_to,omitzero"`
	LastSuccess        time.Time `json:"last_success,omitzero"`
	LastAttempt        time.Time `json:"last_attempt,omitzero"`
	NextAttempt        time.Time `json:"next_attempt,omitzero"`
	RetryAutomatic     bool      `json:"retry_automatic"`
	CanCheckNow        bool      `json:"can_check_now"`
	Busy               bool      `json:"busy"`
	// BrokerCode is present only for an exact four-ASCII-digit code from a
	// verified IBKR Flex service envelope. Broker prose is never carried.
	BrokerCode string `json:"broker_code,omitempty"`
	// LastError is retained for CLI compatibility, but is now derived only
	// from Reason. It never contains broker prose, paths, URLs, or parser
	// details and is not forwarded by the paired-app DTO.
	LastError string `json:"last_error,omitempty"`
}

// ReconEvaluationStatus reports what happened after the broker report was
// acquired. It intentionally does not expose report ids, amounts, or policy
// thresholds. Detail names the cause in words under the same rule, so a
// failed or waiting evaluation says what holds it, not a bare
// evaluation_failed.
type ReconEvaluationStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// ReconAutomationStatus keeps acquisition and evaluation separate so a
// report outage is never presented as a policy/evaluation failure (or vice
// versa).
type ReconAutomationStatus struct {
	Report     ReconFetchStatus      `json:"report"`
	Evaluation ReconEvaluationStatus `json:"evaluation"`
}

// ReconCheckResult is the immediate receipt returned by recon.check. Status
// is a fresh redacted snapshot; completion is observed by polling status,
// never inferred from the receipt alone.
type ReconCheckResult struct {
	Outcome string                `json:"outcome"`
	Status  ReconAutomationStatus `json:"status"`
}

// ReconStatusResult wraps the redacted automation status returned by
// MethodReconStatus.
type ReconStatusResult struct {
	Status ReconAutomationStatus `json:"status"`
}

// MarshalJSON validates automation-state coherence before encoding.
func (result ReconStatusResult) MarshalJSON() ([]byte, error) {
	if err := ValidateReconAutomationStatus(result.Status); err != nil {
		return nil, err
	}
	type wire ReconStatusResult
	return json.Marshal(wire(result))
}

// UnmarshalJSON accepts only the exact validated status wrapper.
func (result *ReconStatusResult) UnmarshalJSON(data []byte) error {
	type wire ReconStatusResult
	var decoded wire
	if err := decodeExactNudgeJSONObject(data, []string{"status"}, &decoded); err != nil {
		return err
	}
	value := ReconStatusResult(decoded)
	if err := ValidateReconAutomationStatus(value.Status); err != nil {
		return err
	}
	*result = value
	return nil
}

// MarshalJSON validates the outcome and automation state before encoding.
func (result ReconCheckResult) MarshalJSON() ([]byte, error) {
	if err := ValidateReconCheckResult(result); err != nil {
		return nil, err
	}
	type wire ReconCheckResult
	return json.Marshal(wire(result))
}

// UnmarshalJSON accepts only the exact validated check receipt.
func (result *ReconCheckResult) UnmarshalJSON(data []byte) error {
	type wire ReconCheckResult
	var decoded wire
	if err := decodeExactNudgeJSONObject(data, []string{"outcome", "status"}, &decoded); err != nil {
		return err
	}
	value := ReconCheckResult(decoded)
	if err := ValidateReconCheckResult(value); err != nil {
		return err
	}
	*result = value
	return nil
}

// ValidateReconCheckResult rejects unknown outcomes and incoherent status.
func ValidateReconCheckResult(result ReconCheckResult) error {
	switch result.Outcome {
	case ReconCheckOutcomeStarted, ReconCheckOutcomeAlreadyChecking,
		ReconCheckOutcomeCooldown, ReconCheckOutcomeActionRequired:
	default:
		return errors.New("invalid reconciliation check outcome")
	}
	return ValidateReconAutomationStatus(result.Status)
}

// ValidateReconAutomationStatus rejects unknown or incoherent values before
// an adapter can publish them. The contract is intentionally exact: callers
// must map new internal failures to an existing safe reason or revise every
// consumer deliberately.
func ValidateReconAutomationStatus(status ReconAutomationStatus) error {
	reportReasons := map[string]bool{
		ReconReportReasonNone: true, ReconReportReasonBeforeDailyWindow: true,
		ReconReportReasonCoveragePending: true, ReconReportReasonReportNotReady: true,
		ReconReportReasonServiceBusy: true, ReconReportReasonRateLimited: true,
		ReconReportReasonNetworkUnavailable: true, ReconReportReasonFlexDisabled: true,
		ReconReportReasonQueryMissing: true, ReconReportReasonTokenMissing: true,
		ReconReportReasonTokenInvalid: true, ReconReportReasonTokenExpired: true,
		ReconReportReasonQueryInvalid: true, ReconReportReasonIPRestricted: true,
		ReconReportReasonServiceInactive: true, ReconReportReasonResponseInvalid: true,
		ReconReportReasonReportInvalid: true, ReconReportReasonStorageFailed: true,
		ReconReportReasonProjectionFailed: true, ReconReportReasonAuthorityUnavailable: true,
	}
	reportStates := map[string]bool{
		ReconReportStateWaiting: true, ReconReportStateDue: true,
		ReconReportStateChecking: true, ReconReportStateCurrent: true,
		ReconReportStateRetryScheduled: true, ReconReportStateActionRequired: true,
		ReconReportStateUnavailable: true,
	}
	evaluationStates := map[string]bool{
		ReconEvaluationStateWaiting: true, ReconEvaluationStateChecking: true,
		ReconEvaluationStateComplete: true, ReconEvaluationStateAttentionRequired: true,
		ReconEvaluationStateFailed: true,
	}
	evaluationReasons := map[string]bool{
		ReconEvaluationReasonNone: true, ReconEvaluationReasonReportPending: true,
		ReconEvaluationReasonAccountValuePending:  true,
		ReconEvaluationReasonExceptionsNeedReview: true,
		ReconEvaluationReasonAccountValueMismatch: true,
		ReconEvaluationReasonEvaluationFailed:     true,
		ReconEvaluationReasonPolicyUnapproved:     true,
		ReconEvaluationReasonReportStale:          true,
		ReconEvaluationReasonEvaluationPending:    true,
	}
	if !reportStates[status.Report.State] || !reportReasons[status.Report.Reason] {
		return errors.New("invalid reconciliation report automation state")
	}
	if status.Report.BrokerCode != "" {
		if !validFlexBrokerCode(status.Report.BrokerCode) || status.Report.Reason == ReconReportReasonNone || status.Report.State == ReconReportStateChecking || status.Report.State == ReconReportStateCurrent {
			return errors.New("invalid reconciliation report broker code")
		}
	}
	if !evaluationStates[status.Evaluation.State] || !evaluationReasons[status.Evaluation.Reason] {
		return errors.New("invalid reconciliation evaluation automation state")
	}
	if status.Report.Busy != (status.Report.State == ReconReportStateChecking) {
		return errors.New("reconciliation report busy flag and state disagree")
	}
	if status.Report.State == ReconReportStateCurrent && status.Report.Reason != ReconReportReasonNone {
		return errors.New("current reconciliation report carries a failure reason")
	}
	switch status.Report.State {
	case ReconReportStateWaiting:
		if status.Report.Reason != ReconReportReasonBeforeDailyWindow {
			return errors.New("waiting reconciliation report has an invalid reason")
		}
	case ReconReportStateDue:
		if status.Report.Reason != ReconReportReasonCoveragePending {
			return errors.New("due reconciliation report has an invalid reason")
		}
	case ReconReportStateChecking:
		if status.Report.Reason != ReconReportReasonNone && status.Report.Reason != ReconReportReasonCoveragePending {
			return errors.New("checking reconciliation report has an invalid reason")
		}
	case ReconReportStateRetryScheduled:
		switch status.Report.Reason {
		case ReconReportReasonCoveragePending, ReconReportReasonReportNotReady,
			ReconReportReasonServiceBusy, ReconReportReasonRateLimited,
			ReconReportReasonNetworkUnavailable, ReconReportReasonResponseInvalid,
			ReconReportReasonReportInvalid, ReconReportReasonStorageFailed,
			ReconReportReasonProjectionFailed:
		default:
			return errors.New("retrying reconciliation report has an invalid reason")
		}
	case ReconReportStateActionRequired:
		switch status.Report.Reason {
		case ReconReportReasonFlexDisabled, ReconReportReasonQueryMissing,
			ReconReportReasonTokenMissing, ReconReportReasonTokenInvalid,
			ReconReportReasonTokenExpired, ReconReportReasonQueryInvalid,
			ReconReportReasonIPRestricted, ReconReportReasonServiceInactive:
		default:
			return errors.New("action-required reconciliation report has an invalid reason")
		}
	case ReconReportStateUnavailable:
		if status.Report.Reason != ReconReportReasonAuthorityUnavailable && status.Report.Reason != ReconReportReasonNetworkUnavailable {
			return errors.New("unavailable reconciliation report has an invalid reason")
		}
	}
	switch status.Evaluation.State {
	case ReconEvaluationStateWaiting:
		switch status.Evaluation.Reason {
		case ReconEvaluationReasonReportPending, ReconEvaluationReasonAccountValuePending, ReconEvaluationReasonEvaluationPending:
		default:
			return errors.New("waiting reconciliation evaluation has an invalid reason")
		}
	case ReconEvaluationStateChecking:
		if status.Evaluation.Reason != ReconEvaluationReasonReportPending {
			return errors.New("checking reconciliation evaluation has an invalid reason")
		}
	case ReconEvaluationStateComplete:
		if status.Evaluation.Reason != ReconEvaluationReasonNone {
			return errors.New("complete reconciliation evaluation carries a reason")
		}
	case ReconEvaluationStateAttentionRequired:
		switch status.Evaluation.Reason {
		case ReconEvaluationReasonExceptionsNeedReview, ReconEvaluationReasonAccountValueMismatch, ReconEvaluationReasonReportStale:
		default:
			return errors.New("attention-required reconciliation evaluation has an invalid reason")
		}
	case ReconEvaluationStateFailed:
		if status.Evaluation.Reason != ReconEvaluationReasonEvaluationFailed && status.Evaluation.Reason != ReconEvaluationReasonPolicyUnapproved {
			return errors.New("failed reconciliation evaluation has an invalid reason")
		}
	}
	if status.Report.State != ReconReportStateCurrent && status.Evaluation.State == ReconEvaluationStateComplete {
		return errors.New("reconciliation evaluation is complete without a current report")
	}
	return nil
}

func validFlexBrokerCode(code string) bool {
	if len(code) != 4 {
		return false
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// ReconResult is the recon.snapshot payload.
type ReconResult struct {
	AsOf   time.Time `json:"as_of"`
	Status string    `json:"status"`
	// ReportID pins the exact exception and baseline sets; the reconcile
	// verb must reference it and refuses when unresolved exceptions remain.
	ReportID string `json:"report_id,omitempty"`
	// StatementAsOf is when the newest ingested statement was generated
	// by IBKR — the freshness the max_report_age_days policy key bounds.
	StatementAsOf          time.Time             `json:"statement_as_of,omitzero"`
	CoverageFrom           time.Time             `json:"coverage_from,omitzero"`
	CoverageTo             time.Time             `json:"coverage_to,omitzero"`
	GenesisAt              time.Time             `json:"genesis_at,omitzero"`
	Counts                 map[string]int        `json:"counts,omitempty"`
	Exceptions             []ReconException      `json:"exceptions,omitempty"`
	Baseline               []ReconException      `json:"baseline,omitempty"`
	Confirmed              []ReconException      `json:"confirmed,omitempty"`
	Unresolved             int                   `json:"unresolved"`
	StatementCumFlowsBase  *float64              `json:"statement_cum_flows_base,omitempty"`
	LastAutoExtendReportID string                `json:"last_auto_extend_report_id,omitempty"`
	LastAutoExtendedAt     time.Time             `json:"last_auto_extended_at,omitzero"`
	Equity                 *ReconEquityCheck     `json:"equity,omitempty"`
	Fetch                  ReconFetchStatus      `json:"fetch"`
	Automation             ReconAutomationStatus `json:"automation"`
	Message                string                `json:"message,omitempty"`
	InputHealth            []SourceHealth        `json:"input_health,omitempty"`
}

// ReconDismissParams records one human resolution.
type ReconDismissParams struct {
	LineID string `json:"line_id"`
	Reason string `json:"reason"`
	Origin string `json:"origin,omitempty"`
}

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
