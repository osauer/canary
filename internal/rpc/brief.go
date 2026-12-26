// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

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
