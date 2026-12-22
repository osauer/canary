// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Edge RPC method and state constants define the bounded public snapshot
// lifecycle.
const (
	MethodEdgeSnapshot = "edge.snapshot"

	EdgeStateActionRequired = "action_required"
	EdgeStateBackfilling    = "backfilling"
	EdgeStateCurrent        = "current"
	EdgeStateDegraded       = "degraded"
	EdgeStateInsufficient   = "insufficient_evidence"
	EdgeStateUnavailable    = "unavailable"
	MaxEdgeFindings         = 3
	// MaxEdgeOptionResults is the default option page: the rows the review
	// shows unless a caller pages.
	MaxEdgeOptionResults = 20
	// MaxEdgeOptionPage bounds one requested option page; a caller reads
	// longer lists by following next_offset.
	MaxEdgeOptionPage = 500
)

// EdgeSnapshotParams selects one deterministic lens over the daemon-published
// Edge snapshot. Reads never start Flex or market-data work.
type EdgeSnapshotParams struct {
	Window           string `json:"window,omitempty"`
	HorizonSessions  int    `json:"horizon_sessions,omitempty"`
	AutomaticHorizon bool   `json:"automatic_horizon,omitempty"`
	Limit            int    `json:"limit,omitempty"`
	// OptionOffset and OptionLimit page the three option lists (completed
	// positions, realized episodes, open positions) together: each list
	// returns its rows [offset, offset+limit) of one canonical order.
	OptionOffset int    `json:"option_offset,omitempty"`
	OptionLimit  int    `json:"option_limit,omitempty"`
	ChangeID     string `json:"change_id,omitempty"`
	OptionID     string `json:"option_id,omitempty"`
}

// NormalizeEdgeSnapshotParams is the single public input contract shared by
// CLI, MCP, HTTP, and daemon adapters.
func NormalizeEdgeSnapshotParams(in EdgeSnapshotParams) (EdgeSnapshotParams, error) {
	out := in
	out.Window = strings.ToLower(strings.TrimSpace(out.Window))
	if out.Window == "" {
		out.Window = "365d"
	}
	if out.Window != "90d" && out.Window != "365d" {
		return EdgeSnapshotParams{}, fmt.Errorf("edge window must be 90d or 365d")
	}
	if out.HorizonSessions == 0 {
		out.AutomaticHorizon = true
		out.HorizonSessions = 20
	}
	if !validEdgeHorizon(out.HorizonSessions) {
		return EdgeSnapshotParams{}, fmt.Errorf("edge horizon must be 1, 5, or 20 sessions")
	}
	if out.Limit == 0 {
		out.Limit = MaxEdgeFindings
	}
	if out.Limit < 1 || out.Limit > MaxEdgeFindings {
		return EdgeSnapshotParams{}, fmt.Errorf("edge limit must be between 1 and %d", MaxEdgeFindings)
	}
	if out.OptionLimit == 0 {
		out.OptionLimit = MaxEdgeOptionResults
	}
	if out.OptionOffset < 0 || out.OptionLimit < 1 || out.OptionLimit > MaxEdgeOptionPage {
		return EdgeSnapshotParams{}, fmt.Errorf("edge option page needs offset >= 0 and limit between 1 and %d", MaxEdgeOptionPage)
	}
	out.ChangeID = strings.TrimSpace(out.ChangeID)
	if len(out.ChangeID) > 128 || out.ChangeID != "" && !strings.HasPrefix(out.ChangeID, "change_") {
		return EdgeSnapshotParams{}, fmt.Errorf("edge change id is invalid")
	}
	out.OptionID = strings.TrimSpace(out.OptionID)
	if len(out.OptionID) > 128 || out.OptionID != "" && !strings.HasPrefix(out.OptionID, "option_") {
		return EdgeSnapshotParams{}, fmt.Errorf("edge option id is invalid")
	}
	if out.ChangeID != "" && out.OptionID != "" {
		return EdgeSnapshotParams{}, fmt.Errorf("edge change and option detail are mutually exclusive")
	}
	return out, nil
}

// EdgeResult is the sanitized public Broker-Truth Decision Review. It contains
// no account, query, order, execution, statement-file, or filesystem identity.
type EdgeResult struct {
	SchemaVersion        string                    `json:"schema_version"`
	State                string                    `json:"state"`
	Reason               string                    `json:"reason,omitempty"`
	AsOf                 time.Time                 `json:"as_of,omitzero"`
	Window               string                    `json:"window"`
	HorizonSessions      int                       `json:"horizon_sessions"`
	AutomaticHorizon     bool                      `json:"automatic_horizon"`
	HorizonSelection     EdgeHorizonSelection      `json:"horizon_selection"`
	ProtectionState      string                    `json:"protection_state,omitempty"`
	ProtectionAsOf       time.Time                 `json:"protection_as_of,omitzero"`
	Patterns             []EdgeDecisionPattern     `json:"patterns"`
	ReviewAction         string                    `json:"review_action,omitempty"`
	ReviewDirection      string                    `json:"review_direction,omitempty"`
	ReviewNote           string                    `json:"review_note,omitempty"`
	Headline             string                    `json:"headline,omitempty"`
	MarketContext        []EdgeMarketContextRollup `json:"market_context"`
	MarketContextMissing []string                  `json:"market_context_missing"`
	Account              *EdgeAccountResult        `json:"account,omitempty"`
	ActionRollups        []EdgeActionRollup        `json:"action_rollups"`
	Findings             []EdgeFinding             `json:"findings"`
	Options              EdgeOptionReview          `json:"options"`
	Verdicts             EdgeVerdicts              `json:"verdicts"`
	ForwardTests         []EdgeForwardTest         `json:"forward_tests"`
	// ForwardTestsUnavailable says why forward_tests is empty when the
	// registry could not be consulted: account_scope_unavailable or
	// registry_unreadable. Empty forward_tests with this set does not mean
	// that no rule is registered; ask again.
	ForwardTestsUnavailable string            `json:"forward_tests_unavailable,omitempty"`
	Coverage                EdgeCoverage      `json:"coverage"`
	Method                  EdgeMethod        `json:"method"`
	Setup                   *EdgeSetup        `json:"setup,omitempty"`
	Change                  *EdgeChangeDetail `json:"change,omitempty"`
	Option                  *EdgeOptionDetail `json:"option,omitempty"`
	Fingerprint             string            `json:"fingerprint,omitempty"`
	LastFullRevalidation    time.Time         `json:"last_full_revalidation,omitzero"`
	NotExecution            bool              `json:"not_execution"`
}

// EdgeHorizonSelection explains whether the selected lens was explicit or the
// daemon's deterministic best available automatic horizon.
type EdgeHorizonSelection struct {
	Mode                string  `json:"mode"`
	Reason              string  `json:"reason"`
	EligibleChanges     int     `json:"eligible_changes"`
	ScoredChanges       int     `json:"scored_changes"`
	CoveragePct         float64 `json:"coverage_pct"`
	LargestActionSample int     `json:"largest_action_sample"`
	MinimumSample       int     `json:"minimum_sample"`
	MinimumCoveragePct  float64 `json:"minimum_coverage_pct"`
	Adequate            bool    `json:"adequate"`
}

// EdgeAccountResult is the sanitized account-level result for exact statement
// boundaries.
type EdgeAccountResult struct {
	Financing          *FinancingSummary `json:"financing,omitempty"`
	BaseCurrency       string            `json:"base_currency,omitempty"`
	RequestedFrom      time.Time         `json:"requested_from"`
	ActualFrom         time.Time         `json:"actual_from"`
	ActualTo           time.Time         `json:"actual_to"`
	StartingEquityBase float64           `json:"starting_equity_base"`
	EndingEquityBase   float64           `json:"ending_equity_base"`
	ExternalFlowsBase  float64           `json:"external_flows_base"`
	ProfitLossBase     float64           `json:"profit_loss_base"`
	Definition         string            `json:"definition"`
}

// EdgeActionRollup is one public action-matrix row.
type EdgeActionRollup struct {
	Action   string              `json:"action"`
	Horizons []EdgeHorizonRollup `json:"horizons"`
}

// EdgeHorizonRollup is one count, total, and median matrix cell.
type EdgeHorizonRollup struct {
	Sessions      int                       `json:"sessions"`
	SampleCount   int                       `json:"sample_count"`
	TotalBase     *float64                  `json:"total_base,omitempty"`
	MedianBase    *float64                  `json:"median_base,omitempty"`
	MarketContext []EdgeMarketContextRollup `json:"market_context,omitempty"`
}

// EdgeMarketContextRollup is informational benchmark context for the selected
// action/horizon. It does not participate in the Edge impact calculation.
type EdgeMarketContextRollup struct {
	Key                string   `json:"key"`
	Label              string   `json:"label"`
	Kind               string   `json:"kind"`
	SampleCount        int      `json:"sample_count"`
	MedianChangePct    *float64 `json:"median_change_pct,omitempty"`
	MedianChangePoints *float64 `json:"median_change_points,omitempty"`
}

// EdgeMarketContext is one exact benchmark interval attached to a finding.
type EdgeMarketContext struct {
	Key          string    `json:"key"`
	Label        string    `json:"label"`
	Kind         string    `json:"kind"`
	StartDay     time.Time `json:"start_day"`
	EndDay       time.Time `json:"end_day"`
	StartClose   float64   `json:"start_close"`
	EndClose     float64   `json:"end_close"`
	ChangePct    float64   `json:"change_pct"`
	ChangePoints *float64  `json:"change_points,omitempty"`
}

// EdgeFinding is one bounded, opaque-ID retrospective observation.
type EdgeFinding struct {
	ChangeID             string              `json:"change_id"`
	Symbol               string              `json:"symbol"`
	Action               string              `json:"action"`
	Direction            string              `json:"direction"`
	ExecutedAt           time.Time           `json:"executed_at"`
	HorizonSessions      int                 `json:"horizon_sessions"`
	DecisionNotionalBase float64             `json:"decision_notional_base"`
	DecisionImpactBase   float64             `json:"decision_impact_base"`
	DecisionImpactPct    float64             `json:"decision_impact_pct"`
	MarketContext        []EdgeMarketContext `json:"market_context,omitempty"`
}

// EdgeVerdict says in one word whether a stock or ETF decision helped:
// helped, hurt, no_difference (a price move within the decision's own costs,
// either way) or none. It rests on one measure, Decision price impact after
// costs at five sessions (basis horizon, sessions 5); none carries the reason
// no five-session figure exists. An option decision is always none with
// reason graded_by_position: the closed position carries the grade
// (EdgeOptionCycle.Grade) and the decision states its facts (Position).
type EdgeVerdict struct {
	Label      string   `json:"label"`
	Basis      string   `json:"basis,omitempty"`
	Sessions   int      `json:"sessions,omitempty"`
	ImpactBase *float64 `json:"impact_base,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// EdgeVerdicts counts the verdicts of stock and ETF decisions by asset class
// and lists the most recent decisions of every class, newest first. Options
// are counted by position in options.cycles. Verdict money is never totalled.
type EdgeVerdicts struct {
	Counts []EdgeVerdictCount `json:"counts"`
	Recent []EdgeTradeVerdict `json:"recent"`
}

// EdgeVerdictCount counts verdicts for one asset class.
type EdgeVerdictCount struct {
	AssetClass   string `json:"asset_class"`
	Helped       int    `json:"helped"`
	Hurt         int    `json:"hurt"`
	NoDifference int    `json:"no_difference"`
	None         int    `json:"none"`
}

// EdgeTradeVerdict is one decision with its verdict; change_id opens the
// broker-fact detail.
type EdgeTradeVerdict struct {
	ChangeID   string      `json:"change_id"`
	Symbol     string      `json:"symbol"`
	AssetClass string      `json:"asset_class"`
	Action     string      `json:"action"`
	Direction  string      `json:"direction"`
	ExecutedAt time.Time   `json:"executed_at"`
	Verdict    EdgeVerdict `json:"verdict"`
	// Position is set for an option decision.
	Position *EdgeChangePosition `json:"position,omitempty"`
}

// EdgeChangePosition states what an option decision's own flat-to-flat
// position says about it, from broker executions and the latest statement
// value. ResultPct is positive when the comparison favours the holder: for a
// trade that opened or added, the average price the position's contracts
// were closed at against the price of this trade (reference_kind
// exit_average, or exit_average_and_mark while some are still held); for a
// trade that reduced or closed, the price of this trade against the
// position's average entry price (entry_average). It is a fact about the
// fill, not a grade. PositionGrade and PositionPNLBase are the closed
// position's one grade and the broker's realized result behind it.
type EdgeChangePosition struct {
	State           string   `json:"state"`
	Reason          string   `json:"reason,omitempty"`
	PositionID      string   `json:"position_id,omitempty"`
	ClosedBy        string   `json:"closed_by,omitempty"`
	PositionGrade   string   `json:"position_grade,omitempty"`
	PositionPNLBase *float64 `json:"position_pnl_base,omitempty"`
	ReferenceKind   string   `json:"reference_kind,omitempty"`
	ResultPct       *float64 `json:"result_pct,omitempty"`
}

// EdgeForwardTest is one test registered before the trading it is answered
// on. Rule is its written text; RegisteredAt is when this install first
// registered that exact text for the account (RuleHash identifies the
// text); it is absent until then. Only trades executed after RegisteredAt
// count toward the test. Canary counts the tests and keeps what a later
// answer needs; it does not answer them, and no verdict, grade or order
// behaviour depends on them.
//
// The fields after RegisteredAt say in plain words what the test is for:
// its question, the decisions it helps with (buy, hold, sell), the fact
// that can be checked at the moment of a trade (empty when every trade
// counts, so an automation has nothing to condition on), the unit it
// counts, the number it needs and in which group, its groups, and the
// written policy it asks about. They sit outside the rule's hash. State is
// collecting or full while a count is served (answered is reserved for the
// answers this version does not work out), or not_counted with
// NotCountedReason: not_registered (the test has no registration instant
// yet) or no_review (the daemon has no published decision review to count
// from). Sample is the count; it is absent exactly when State is
// not_counted, which is not a count of zero.
type EdgeForwardTest struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Rule         string    `json:"rule"`
	RuleHash     string    `json:"rule_hash"`
	RegisteredAt time.Time `json:"registered_at,omitzero"`

	Question  string   `json:"question,omitempty"`
	Informs   []string `json:"informs,omitempty"`
	Condition string   `json:"condition"`
	Unit      string   `json:"unit,omitempty"`
	UnitText  string   `json:"unit_text,omitempty"`
	Needs     int      `json:"needs,omitempty"`
	// NeedsGroup is the group the number needed counts: all (a test without
	// groups), one group's id, or any (either group on its own).
	NeedsGroup string `json:"needs_group,omitempty"`
	// NeedsDays is the number of separate days the needed group must span.
	NeedsDays   int                `json:"needs_days,omitempty"`
	Groups      []EdgeForwardGroup `json:"groups,omitempty"`
	SampleLabel string             `json:"sample_label,omitempty"`
	Policy      string             `json:"policy,omitempty"`
	// AboutSales marks the tests about sales. Every sale counts, whoever
	// sent it; the count says, as information, how many Canary's protection
	// sent (EdgeForwardSample.SentByProtection).
	AboutSales bool `json:"about_sales,omitempty"`
	// NotSorted says what this version does not work out to sort the
	// test's units (group not_sorted); CannotSort why a unit has no record
	// to sort it by (group cannot_sort).
	NotSorted  string `json:"not_sorted,omitempty"`
	CannotSort string `json:"cannot_sort,omitempty"`
	// PaceNoun names one trade of the kind that sets the pace; InShort is
	// the test in plain words.
	PaceNoun         string             `json:"pace_noun,omitempty"`
	InShort          string             `json:"in_short,omitempty"`
	State            string             `json:"state,omitempty"`
	NotCountedReason string             `json:"not_counted_reason,omitempty"`
	Sample           *EdgeForwardSample `json:"sample,omitempty"`
}

// EdgeForwardGroup is one group a test compares.
type EdgeForwardGroup struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Forward-test states.
const (
	EdgeForwardCollecting = "collecting"
	EdgeForwardFull       = "full"
	EdgeForwardNotCounted = "not_counted"

	EdgeForwardNotRegistered = "not_registered"
	EdgeForwardNoReview      = "no_review"
)

// EdgeForwardSample counts one test's units from Edge's 365-day review:
// only trades executed after the test was registered, each unit's result
// known (final) or not known yet (waiting) as the test's rule defines it.
// Test is the sample the test is answered on, split in Groups: group all is
// a test without groups, not_sorted holds units whose group fact this
// version does not work out, cannot_sort units with no record to sort them
// by. Every sale counts in Test, whoever sent it. SentByProtection, for the
// tests about sales and only while the protection evidence is current,
// says how many of the counted units Canary's protection sent: information
// that changes no count and no date. Excluded
// counts units that give no result, by reason, and NotCounted and
// WaitingUnits name them. Months counts, per month since registration, the
// final units that count toward the number needed. Expected dates a full
// count at that pace since registration (basis since_registration) once
// three units are final, otherwise over the review window before
// registration (past_year; those units set the pace only); NoDate says why
// there is none. CanFill is false with CannotFill group_not_worked_out (the
// test's groups are not sorted in this version) or beyond_window (the date
// lies more than WindowDays after registration, and counted units are not
// kept beyond the window yet). AnswersBuilt is false: this version counts
// and does not answer.
type EdgeForwardSample struct {
	State            string                  `json:"state"`
	AsOf             time.Time               `json:"as_of"`
	WindowDays       int                     `json:"window_days"`
	AnswersBuilt     bool                    `json:"answers_built"`
	UnitsStored      bool                    `json:"units_stored"`
	Test             EdgeForwardCount        `json:"test"`
	Groups           []EdgeForwardGroupCount `json:"groups"`
	SentByProtection *EdgeForwardCount       `json:"sent_by_protection,omitempty"`
	Excluded         map[string]int          `json:"excluded"`
	FirstUnit        string                  `json:"first_unit,omitempty"`
	LastUnit         string                  `json:"last_unit,omitempty"`
	Months           []EdgeForwardMonth      `json:"months"`
	ToFill           int                     `json:"to_fill"`
	Expected         *EdgeForwardExpected    `json:"expected,omitempty"`
	NoDate           string                  `json:"no_date,omitempty"`
	CanFill          bool                    `json:"can_fill"`
	CannotFill       string                  `json:"cannot_fill,omitempty"`
	WaitingUnits     []EdgeForwardUnit       `json:"waiting_units"`
	NotCounted       []EdgeForwardUnit       `json:"not_counted"`
	Today            *EdgeForwardToday       `json:"today,omitempty"`
}

// EdgeForwardCount is final units and units waiting for a result.
type EdgeForwardCount struct {
	Final   int `json:"final"`
	Waiting int `json:"waiting"`
}

// EdgeForwardGroupCount is one group's count in the test sample; Days is
// the number of separate days its final units fall on.
type EdgeForwardGroupCount struct {
	ID      string `json:"id"`
	Final   int    `json:"final"`
	Waiting int    `json:"waiting"`
	Days    int    `json:"days"`
}

// EdgeForwardMonth is one month's final units that count toward the number
// needed (month YYYY-MM).
type EdgeForwardMonth struct {
	Month string `json:"month"`
	Final int    `json:"final"`
}

// EdgeForwardExpected is the date a full count is expected (YYYY-MM-DD).
type EdgeForwardExpected struct {
	Date         string `json:"date"`
	Basis        string `json:"basis"`
	BeyondWindow bool   `json:"beyond_window"`
}

// EdgeForwardUnit names one unit: its key, a label for a reader (the name
// of a name-week, the contract of a contract-week or position), its date,
// its group and, for a unit that gives no result, the reason.
type EdgeForwardUnit struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Date   string `json:"date"`
	Group  string `json:"group,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// EdgeForwardToday says how a buy made now would be counted, from what
// Canary recorded at the last US close only: Regime's stage for
// option_buys_after_regime_warning, the premium budget line for
// option_buys_below_premium_line. Group is the group a buy now would join;
// not_sorted or cannot_sort when it is not known.
type EdgeForwardToday struct {
	Session             string   `json:"session"`
	Missing             string   `json:"missing,omitempty"`
	RegimeStage         string   `json:"regime_stage,omitempty"`
	PremiumBudgetActPct *float64 `json:"premium_budget_act_pct,omitempty"`
	PremiumBudgetSet    string   `json:"premium_budget_set,omitempty"`
	Group               string   `json:"group"`
}

func validateEdgeForwardTest(test EdgeForwardTest) error {
	switch test.State {
	case "":
		// A daemon that does not count serves no state.
		if test.Sample != nil {
			return fmt.Errorf("an Edge forward-test count without its state")
		}
		return nil
	case EdgeForwardNotCounted:
		if test.Sample != nil || !slices.Contains([]string{EdgeForwardNotRegistered, EdgeForwardNoReview}, test.NotCountedReason) {
			return fmt.Errorf("invalid Edge forward test not counted")
		}
		return nil
	case EdgeForwardCollecting, EdgeForwardFull:
	default:
		return fmt.Errorf("invalid Edge forward-test state")
	}
	sample := test.Sample
	if sample == nil || sample.State != test.State || test.NotCountedReason != "" {
		return fmt.Errorf("an Edge forward-test state without its count")
	}
	counts := []int{sample.Test.Final, sample.Test.Waiting, sample.ToFill}
	if p := sample.SentByProtection; p != nil {
		counts = append(counts, p.Final, p.Waiting)
	}
	for _, g := range sample.Groups {
		if g.ID == "" {
			return fmt.Errorf("invalid Edge forward-test group")
		}
		counts = append(counts, g.Final, g.Waiting, g.Days)
	}
	for _, n := range counts {
		if n < 0 {
			return fmt.Errorf("negative Edge forward-test count")
		}
	}
	if sample.Expected != nil && !validEdgeDate(sample.Expected.Date) {
		return fmt.Errorf("invalid Edge forward-test expected date")
	}
	if sample.CanFill != (sample.CannotFill == "") {
		return fmt.Errorf("invalid Edge forward-test fill reason")
	}
	return nil
}

// MaxEdgeRecentVerdicts bounds the recent decision list.
const MaxEdgeRecentVerdicts = 20

// EdgeChangeDetail expands one opaque change without exposing broker identity.
type EdgeChangeDetail struct {
	ProtectionContext     EdgeProtectionContext `json:"protection_context"`
	ID                    string                `json:"id"`
	Symbol                string                `json:"symbol"`
	AssetClass            string                `json:"asset_class"`
	Currency              string                `json:"currency,omitempty"`
	Action                string                `json:"action"`
	Direction             string                `json:"direction"`
	ExecutedAt            time.Time             `json:"executed_at"`
	DeltaQuantity         float64               `json:"delta_quantity"`
	PositionBefore        float64               `json:"position_before"`
	PositionAfter         float64               `json:"position_after"`
	ExecutionVWAP         *float64              `json:"execution_vwap,omitempty"`
	Multiplier            *float64              `json:"multiplier,omitempty"`
	ExecutionNotionalBase *float64              `json:"execution_notional_base,omitempty"`
	DirectCostsBase       *float64              `json:"direct_costs_base,omitempty"`
	Scores                []EdgeHorizonScore    `json:"scores"`
	Verdict               EdgeVerdict           `json:"verdict"`
	// Position is set for an option decision.
	Position *EdgeChangePosition `json:"position,omitempty"`
	// ForwardTests names the registered rules whose sample this decision
	// can belong to by date: those registered before it was executed.
	ForwardTests []string `json:"forward_tests,omitempty"`
	// PriorSession is what Canary recorded at the close of the US session
	// before the decision's New York date, and DecisionSession the same for
	// the decision's own session (absent when that day had no US session).
	// Both are absent outside the official calendar's coverage.
	PriorSession    *EdgeSessionStamp `json:"prior_session,omitempty"`
	DecisionSession *EdgeSessionStamp `json:"decision_session,omitempty"`
}

// EdgeSessionStampNotRecorded marks a US session Canary has no record for:
// it ended before recording began, the daemon was not running between its
// close and midnight New York, or it has not closed yet.
const EdgeSessionStampNotRecorded = "not_recorded"

// EdgeSessionStamp is what Canary served when one US session ended, written
// once from the first complete Regime snapshot at or after the official
// close and never rewritten: Regime's stage, and the Rulebook's premium
// budget act level in force (percent of net liquidation, with the regime set
// it came from in the Rulebook's words). DaemonVersion and DaemonRevision
// name the build that computed the stage. A session without a record carries
// Missing and nothing else; it is never filled in from a later Regime read.
type EdgeSessionStamp struct {
	Session                   string     `json:"session"`
	Missing                   string     `json:"missing,omitempty"`
	ClosedAt                  *time.Time `json:"closed_at,omitempty"`
	ServedAt                  *time.Time `json:"served_at,omitempty"`
	RegimeStage               string     `json:"regime_stage,omitempty"`
	SnapshotRevision          int64      `json:"snapshot_revision,omitempty"`
	RegimeFingerprintVersion  string     `json:"regime_fingerprint_version,omitempty"`
	DaemonVersion             string     `json:"daemon_version,omitempty"`
	DaemonRevision            string     `json:"daemon_revision,omitempty"`
	PremiumBudgetActPct       *float64   `json:"premium_budget_act_pct,omitempty"`
	PremiumBudgetSet          string     `json:"premium_budget_set,omitempty"`
	RulebookPolicyFingerprint string     `json:"rulebook_policy_fingerprint,omitempty"`
}

// ValidEdgeSessionStamp says whether a served stamp is one of the two shapes
// the contract allows: a full record, or a session marked as not recorded.
func ValidEdgeSessionStamp(stamp *EdgeSessionStamp) bool {
	if stamp == nil {
		return true
	}
	if _, err := time.Parse(time.DateOnly, stamp.Session); err != nil {
		return false
	}
	if stamp.Missing != "" {
		return stamp.Missing == EdgeSessionStampNotRecorded && stamp.RegimeStage == "" && stamp.ServedAt == nil && stamp.PremiumBudgetActPct == nil
	}
	if stamp.RegimeStage == "" || stamp.ClosedAt == nil || stamp.ServedAt == nil || stamp.ServedAt.Before(*stamp.ClosedAt) {
		return false
	}
	return stamp.PremiumBudgetActPct == nil || finite(*stamp.PremiumBudgetActPct) && *stamp.PremiumBudgetActPct >= 0
}

// EdgeHorizonScore exposes either one calculated impact or a typed reason.
// CloseSource says what HorizonClose rests on: daily_bar (the broker's
// closing trade bar of a stock or ETF), statement_mark (the broker's
// statement value of an option held that day) or closing_quote (the
// session's last bid/ask midpoint of an option, a quote and not a trade).
type EdgeHorizonScore struct {
	Sessions             int                 `json:"sessions"`
	HorizonDay           *time.Time          `json:"horizon_day,omitempty"`
	HorizonClose         *float64            `json:"horizon_close,omitempty"`
	CloseSource          string              `json:"close_source,omitempty"`
	HorizonFX            *float64            `json:"horizon_fx,omitempty"`
	DecisionNotionalBase *float64            `json:"decision_notional_base,omitempty"`
	DecisionImpactBase   *float64            `json:"decision_impact_base,omitempty"`
	DecisionImpactPct    *float64            `json:"decision_impact_pct,omitempty"`
	MarketContext        []EdgeMarketContext `json:"market_context,omitempty"`
	Reason               string              `json:"reason,omitempty"`
}

// EdgeOptionReview keeps realized option episodes and the dated open-position
// snapshot as separate broker-truth scopes.
type EdgeOptionReview struct {
	Cycles    EdgeOptionCycles         `json:"cycles"`
	Decisions EdgeOptionDecisions      `json:"decisions"`
	Coverage  EdgeOptionCoverage       `json:"coverage"`
	Realized  EdgeOptionRealizedReview `json:"realized"`
	Open      EdgeOptionOpenReview     `json:"open"`
}

// EdgeOptionDecisions reads each option decision against the flat-to-flat
// position it belonged to, from broker executions and the latest statement
// mark. Entry rows (open, add) and exit rows (trim, exit) describe the same
// booked money and are never added together.
type EdgeOptionDecisions struct {
	Changes     int                      `json:"changes"`
	WithOutcome int                      `json:"with_outcome"`
	Reasons     map[string]int           `json:"reasons"`
	Actions     []EdgeOptionDecisionRoll `json:"actions"`
}

// EdgeOptionDecisionRoll is one action's reading. For open and add,
// result is the average price the position's contracts were closed at (held
// contracts at the statement mark) against the price paid. For trim and
// exit, result is the price taken against the position's average entry
// price, and later_exit compares the price taken with what the contracts
// closed afterwards fetched: later_exit_better counts the sales the kept
// contracts went on to beat.
type EdgeOptionDecisionRoll struct {
	Action             string   `json:"action"`
	Changes            int      `json:"changes"`
	WithResult         int      `json:"with_result"`
	Losses             int      `json:"losses"`
	MedianResultPct    *float64 `json:"median_result_pct,omitempty"`
	TotalResultBase    *float64 `json:"total_result_base,omitempty"`
	WithLaterExit      int      `json:"with_later_exit"`
	LaterExitBetter    int      `json:"later_exit_better"`
	MedianLaterExitPct *float64 `json:"median_later_exit_pct,omitempty"`
	TotalLaterExitBase *float64 `json:"total_later_exit_base,omitempty"`
}

// EdgeOptionCoverage accounts for lifecycle evidence that is not necessarily
// a realized result.
type EdgeOptionCoverage struct {
	ExecutionEpisodes       int `json:"execution_episodes"`
	OpeningEpisodes         int `json:"opening_episodes"`
	OpeningOnlyZeroEpisodes int `json:"opening_only_zero_episodes"`
	ClosingEpisodes         int `json:"closing_episodes"`
	MixedEpisodes           int `json:"mixed_episodes"`
	UnknownEpisodes         int `json:"unknown_episodes"`
	EventEpisodes           int `json:"event_episodes"`
}

// EdgeOptionRealizedReview is one page over all realized episodes in the
// selected window; its counts and known total describe every episode.
// Episodes with a numeric P/L come first, ranked by magnitude with a gain
// and a loss seated in the first default page, then the rest by date.
type EdgeOptionRealizedReview struct {
	KnownPNLBase     *float64                   `json:"known_pnl_base,omitempty"`
	PositiveCount    int                        `json:"positive_count"`
	NegativeCount    int                        `json:"negative_count"`
	FlatCount        int                        `json:"flat_count"`
	CompleteCount    int                        `json:"complete_count"`
	PartialCount     int                        `json:"partial_count"`
	UnavailableCount int                        `json:"unavailable_count"`
	TotalCount       int                        `json:"total_count"`
	Truncated        bool                       `json:"truncated"`
	Offset           int                        `json:"offset"`
	NextOffset       *int                       `json:"next_offset,omitempty"`
	Episodes         []EdgeOptionEpisodeSummary `json:"episodes"`
}

// EdgeOptionOpenReview is one page over the latest authoritative Flex
// open-position snapshot; its counts and known total describe every row.
type EdgeOptionOpenReview struct {
	SnapshotDate     time.Time                       `json:"snapshot_date,omitzero"`
	KnownPNLBase     *float64                        `json:"known_pnl_base,omitempty"`
	PositiveCount    int                             `json:"positive_count"`
	NegativeCount    int                             `json:"negative_count"`
	FlatCount        int                             `json:"flat_count"`
	CompleteCount    int                             `json:"complete_count"`
	UnavailableCount int                             `json:"unavailable_count"`
	TotalCount       int                             `json:"total_count"`
	Truncated        bool                            `json:"truncated"`
	Offset           int                             `json:"offset"`
	NextOffset       *int                            `json:"next_offset,omitempty"`
	Positions        []EdgeOptionOpenPositionSummary `json:"positions"`
}

// EdgeOptionEpisodeSummary identifies one realized episode without carrying
// its execution-size details.
type EdgeOptionEpisodeSummary struct {
	ID              string                  `json:"id"`
	Grouping        string                  `json:"grouping"`
	Lifecycle       string                  `json:"lifecycle"`
	EventType       string                  `json:"event_type,omitempty"`
	Underlying      string                  `json:"underlying,omitempty"`
	ActivityFrom    time.Time               `json:"activity_from"`
	ActivityTo      time.Time               `json:"activity_to"`
	RealizedPNLBase *float64                `json:"realized_pnl_base,omitempty"`
	PNLStatus       string                  `json:"pnl_status"`
	MissingEvidence []string                `json:"missing_evidence"`
	Legs            []EdgeOptionLegIdentity `json:"legs"`
}

// EdgeOptionLegIdentity carries only the contract description required to
// distinguish a compact result row.
type EdgeOptionLegIdentity struct {
	Symbol     string   `json:"symbol"`
	Underlying string   `json:"underlying,omitempty"`
	Expiry     string   `json:"expiry,omitempty"`
	Strike     *float64 `json:"strike,omitempty"`
	PutCall    string   `json:"put_call,omitempty"`
}

// EdgeOptionOpenPositionSummary identifies one dated open contract without
// carrying its size and mark details.
type EdgeOptionOpenPositionSummary struct {
	ID              string    `json:"id"`
	Symbol          string    `json:"symbol"`
	Underlying      string    `json:"underlying,omitempty"`
	SnapshotDate    time.Time `json:"snapshot_date"`
	Expiry          string    `json:"expiry,omitempty"`
	Strike          *float64  `json:"strike,omitempty"`
	PutCall         string    `json:"put_call,omitempty"`
	OpenPNLBase     *float64  `json:"open_pnl_base,omitempty"`
	PNLStatus       string    `json:"pnl_status"`
	MissingEvidence []string  `json:"missing_evidence"`
}

// EdgeOptionDetail is one on-demand broker-evidence expansion. Exactly one of
// Episode or OpenPosition is populated.
type EdgeOptionDetail struct {
	ID           string                        `json:"id"`
	Kind         string                        `json:"kind"`
	Episode      *EdgeOptionEpisodeDetail      `json:"episode,omitempty"`
	OpenPosition *EdgeOptionOpenPositionDetail `json:"open_position,omitempty"`
}

// EdgeOptionEpisodeDetail carries the execution facts behind one episode.
type EdgeOptionEpisodeDetail struct {
	ID              string                 `json:"id"`
	Grouping        string                 `json:"grouping"`
	Lifecycle       string                 `json:"lifecycle"`
	EventType       string                 `json:"event_type,omitempty"`
	Underlying      string                 `json:"underlying,omitempty"`
	ActivityFrom    time.Time              `json:"activity_from"`
	ActivityTo      time.Time              `json:"activity_to"`
	RealizedPNLBase *float64               `json:"realized_pnl_base,omitempty"`
	PNLStatus       string                 `json:"pnl_status"`
	MissingEvidence []string               `json:"missing_evidence"`
	Legs            []EdgeOptionEpisodeLeg `json:"legs"`
}

// EdgeOptionEpisodeLeg carries one aggregated exact-contract execution leg.
type EdgeOptionEpisodeLeg struct {
	ID              string   `json:"id"`
	Symbol          string   `json:"symbol"`
	Underlying      string   `json:"underlying,omitempty"`
	Expiry          string   `json:"expiry,omitempty"`
	Strike          *float64 `json:"strike,omitempty"`
	PutCall         string   `json:"put_call,omitempty"`
	Multiplier      *float64 `json:"multiplier,omitempty"`
	Side            string   `json:"side,omitempty"`
	OpenClose       string   `json:"open_close,omitempty"`
	Quantity        *float64 `json:"quantity,omitempty"`
	ExecutionPrice  *float64 `json:"execution_price,omitempty"`
	Currency        string   `json:"currency,omitempty"`
	RealizedPNLBase *float64 `json:"realized_pnl_base,omitempty"`
	DirectCostsBase *float64 `json:"direct_costs_base,omitempty"`
	MissingEvidence []string `json:"missing_evidence"`
}

// EdgeOptionOpenPositionDetail carries the size, mark, and cost basis behind
// one dated open-position summary.
type EdgeOptionOpenPositionDetail struct {
	EdgeOptionOpenPositionSummary
	Multiplier     *float64 `json:"multiplier,omitempty"`
	Side           string   `json:"side,omitempty"`
	Quantity       *float64 `json:"quantity,omitempty"`
	MarkPrice      *float64 `json:"mark_price,omitempty"`
	CostBasisMoney *float64 `json:"cost_basis_money,omitempty"`
	Currency       string   `json:"currency,omitempty"`
}

// EdgeCoverage reports the sample and every typed exclusion count.
type EdgeCoverage struct {
	TradeChanges    int            `json:"trade_changes"`
	EligibleChanges int            `json:"eligible_changes"`
	ScoredByHorizon map[int]int    `json:"scored_by_horizon"`
	ReasonCounts    map[string]int `json:"reason_counts"`
	PresentSections []string       `json:"present_sections"`
	MissingSections []string       `json:"missing_sections"`
}

// EdgeMethod discloses the fixed counterfactual, inputs, exclusions, and claim
// boundaries.
type EdgeMethod struct {
	Metric              string `json:"metric"`
	Counterfactual      string `json:"counterfactual"`
	HorizonDefinition   string `json:"horizon_definition"`
	HeadlineSelection   string `json:"headline_selection"`
	FindingRanking      string `json:"finding_ranking"`
	MaterialityGate     string `json:"materiality_gate"`
	AutomaticHorizon    string `json:"automatic_horizon"`
	MarketContext       string `json:"market_context"`
	AccountDefinition   string `json:"account_definition"`
	Exclusions          string `json:"exclusions"`
	OptionsMethod       string `json:"options_method"`
	NoCausalClaim       bool   `json:"no_causal_claim"`
	NoPredictiveClaim   bool   `json:"no_predictive_claim"`
	NotInvestmentAdvice bool   `json:"not_investment_advice"`
}

// EdgeSetup is the manifest-generated three-step Flex onboarding contract.
type EdgeSetup struct {
	ManifestVersion     string                   `json:"manifest_version"`
	Steps               []string                 `json:"steps"`
	Sections            []EdgeSectionRequirement `json:"sections"`
	MissingRequirements []string                 `json:"missing_requirements,omitempty"`
}

// EdgeSectionRequirement is one generated canonical Flex section.
type EdgeSectionRequirement struct {
	Key           string   `json:"key"`
	Label         string   `json:"label"`
	LevelOfDetail string   `json:"level_of_detail,omitempty"`
	Fields        []string `json:"fields"`
}

// ValidateEdgeResult rejects malformed or accidentally execution-capable wire
// results before adapters render them.
func ValidateEdgeResult(result EdgeResult) error {
	if err := validateEdgeEnvelope(result); err != nil {
		return err
	}
	if err := validateEdgeAccount(result.Account); err != nil {
		return err
	}
	if err := validateEdgeActionRollups(result.ActionRollups); err != nil {
		return err
	}
	if err := validateEdgeSelectedMarketContext(result); err != nil {
		return err
	}
	if err := validateEdgeFindings(result); err != nil {
		return err
	}
	if err := validateEdgeLearning(result); err != nil {
		return err
	}
	if err := validateEdgeForwardTests(result); err != nil {
		return err
	}
	if err := validateEdgeJudgement(result); err != nil {
		return err
	}
	if err := validateEdgeOptionReview(result.Options); err != nil {
		return err
	}
	if err := validateEdgeCoverage(result.Coverage); err != nil {
		return err
	}
	if err := validateEdgeSetup(result); err != nil {
		return err
	}
	if err := validateEdgeChange(result.Change); err != nil {
		return err
	}
	if result.Change != nil && result.Option != nil {
		return fmt.Errorf("edge result cannot carry change and option detail together")
	}
	if result.Option != nil {
		if err := validateEdgeOptionDetail(*result.Option); err != nil {
			return err
		}
	}
	return nil
}

// validateEdgeEnvelope checks the result's schema, state, review window and
// horizon, that it is marked not_execution, and that a published result (one
// with a fingerprint) carries its dated method and disclaimers.
func validateEdgeEnvelope(result EdgeResult) error {
	if result.SchemaVersion != "canary-edge-v3" {
		return fmt.Errorf("invalid Edge schema version %q", result.SchemaVersion)
	}
	switch result.State {
	case EdgeStateActionRequired, EdgeStateBackfilling, EdgeStateCurrent, EdgeStateDegraded, EdgeStateInsufficient, EdgeStateUnavailable:
	default:
		return fmt.Errorf("invalid Edge state %q", result.State)
	}
	if result.Window != "90d" && result.Window != "365d" {
		return fmt.Errorf("invalid Edge window %q", result.Window)
	}
	if !validEdgeHorizon(result.HorizonSessions) {
		return fmt.Errorf("invalid Edge horizon %d", result.HorizonSessions)
	}
	if err := validateEdgeHorizonSelection(result); err != nil {
		return err
	}
	if !result.NotExecution {
		return fmt.Errorf("edge result must be marked not_execution")
	}
	if len(result.Findings) > MaxEdgeFindings {
		return fmt.Errorf("edge findings exceed contract maximum")
	}
	if result.Fingerprint != "" && !strings.HasPrefix(result.Fingerprint, "edge_") {
		return fmt.Errorf("invalid Edge fingerprint")
	}
	if result.State == EdgeStateCurrent && result.Fingerprint == "" {
		return fmt.Errorf("current Edge result requires a fingerprint")
	}
	if result.Fingerprint != "" && (result.AsOf.IsZero() || result.Method.Metric != "Decision price impact" || strings.TrimSpace(result.Method.HeadlineSelection) == "" || strings.TrimSpace(result.Method.FindingRanking) == "" || strings.TrimSpace(result.Method.MaterialityGate) == "" || strings.TrimSpace(result.Method.AutomaticHorizon) == "" || strings.TrimSpace(result.Method.MarketContext) == "" || !result.Method.NoCausalClaim || !result.Method.NoPredictiveClaim || !result.Method.NotInvestmentAdvice) {
		return fmt.Errorf("published Edge result has an invalid method contract")
	}
	return nil
}

// validateEdgeAccount checks the account's money and period, and that a
// financing summary covers exactly that period in the same currency.
func validateEdgeAccount(account *EdgeAccountResult) error {
	if account == nil {
		return nil
	}
	if financing := account.Financing; financing != nil {
		if err := ValidateFinancingSummary(*financing); err != nil {
			return err
		}
		if !financing.From.Equal(account.ActualFrom) || !financing.To.Equal(account.ActualTo) || financing.BaseCurrency != account.BaseCurrency {
			return fmt.Errorf("financing attribution does not match Edge account period")
		}
	}
	amounts := [...]float64{account.StartingEquityBase, account.EndingEquityBase, account.ExternalFlowsBase, account.ProfitLossBase}
	for _, amount := range amounts {
		if !finite(amount) {
			return fmt.Errorf("invalid Edge account amount")
		}
	}
	if account.RequestedFrom.IsZero() || account.ActualFrom.IsZero() || account.ActualTo.IsZero() || account.ActualFrom.After(account.ActualTo) || strings.TrimSpace(account.Definition) == "" {
		return fmt.Errorf("invalid Edge account period")
	}
	return nil
}

// validateEdgeActionRollups checks that each action appears once, with each
// horizon at most once.
func validateEdgeActionRollups(rollups []EdgeActionRollup) error {
	actions := map[string]bool{}
	for _, rollup := range rollups {
		if !validEdgeAction(rollup.Action) || actions[rollup.Action] {
			return fmt.Errorf("invalid Edge action rollup")
		}
		actions[rollup.Action] = true
		horizons := map[int]bool{}
		for _, horizon := range rollup.Horizons {
			if horizons[horizon.Sessions] {
				return fmt.Errorf("invalid Edge horizon rollup")
			}
			horizons[horizon.Sessions] = true
			if err := validateEdgeHorizonRollup(horizon); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateEdgeHorizonRollup checks that amounts are present exactly when
// changes were scored, and that no market context claims a larger sample.
func validateEdgeHorizonRollup(horizon EdgeHorizonRollup) error {
	if !validEdgeHorizon(horizon.Sessions) || horizon.SampleCount < 0 {
		return fmt.Errorf("invalid Edge horizon rollup")
	}
	if (horizon.TotalBase == nil) != (horizon.MedianBase == nil) || horizon.SampleCount == 0 && horizon.TotalBase != nil || horizon.SampleCount > 0 && horizon.TotalBase == nil {
		return fmt.Errorf("invalid Edge rollup amount presence")
	}
	for _, amount := range []*float64{horizon.TotalBase, horizon.MedianBase} {
		if amount != nil && !finite(*amount) {
			return fmt.Errorf("invalid Edge rollup amount")
		}
	}
	if err := validateEdgeMarketContextRollups(horizon.MarketContext); err != nil {
		return err
	}
	for _, context := range horizon.MarketContext {
		if context.SampleCount > horizon.SampleCount {
			return fmt.Errorf("invalid Edge market context sample")
		}
	}
	return nil
}

// validateEdgeSelectedMarketContext checks the context of the selected
// horizon: each of the four series is either served or named as missing.
func validateEdgeSelectedMarketContext(result EdgeResult) error {
	if err := validateEdgeMarketContextRollups(result.MarketContext); err != nil {
		return err
	}
	presentContext := map[string]bool{}
	for _, context := range result.MarketContext {
		presentContext[context.Key] = true
		if context.SampleCount > result.HorizonSelection.LargestActionSample {
			return fmt.Errorf("invalid selected Edge market context sample")
		}
	}
	missingContext := map[string]bool{}
	for _, key := range result.MarketContextMissing {
		if !validEdgeMarketContextKey(key) || presentContext[key] || missingContext[key] {
			return fmt.Errorf("invalid missing Edge market context")
		}
		missingContext[key] = true
	}
	if len(presentContext)+len(missingContext) > 0 && len(presentContext)+len(missingContext) != 4 {
		return fmt.Errorf("incomplete Edge market context disclosure")
	}
	return nil
}

// validateEdgeFindings checks each finding's identity and money, and that it
// was scored at the selected horizon.
func validateEdgeFindings(result EdgeResult) error {
	for _, finding := range result.Findings {
		if !strings.HasPrefix(finding.ChangeID, "change_") || !validEdgeAction(finding.Action) || !validEdgeDirection(finding.Direction) || finding.HorizonSessions != result.HorizonSessions || finding.ExecutedAt.IsZero() || !finite(finding.DecisionNotionalBase) || finding.DecisionNotionalBase <= 0 || !finite(finding.DecisionImpactBase) || !finite(finding.DecisionImpactPct) {
			return fmt.Errorf("invalid Edge finding")
		}
		if err := validateEdgeMarketContext(finding.MarketContext); err != nil {
			return err
		}
	}
	return nil
}

// validateEdgeForwardTests checks the registered forward tests, that none is
// served while the register is unavailable, and that a change names only
// registered ones.
func validateEdgeForwardTests(result EdgeResult) error {
	if !slices.Contains([]string{"", "account_scope_unavailable", "registry_unreadable"}, result.ForwardTestsUnavailable) || result.ForwardTestsUnavailable != "" && len(result.ForwardTests) > 0 {
		return fmt.Errorf("invalid Edge forward-test availability")
	}
	seenForwardTests := map[string]bool{}
	for _, test := range result.ForwardTests {
		if strings.TrimSpace(test.ID) == "" || seenForwardTests[test.ID] || strings.TrimSpace(test.Title) == "" || strings.TrimSpace(test.Rule) == "" || !strings.HasPrefix(test.RuleHash, "rule_") {
			return fmt.Errorf("invalid Edge forward test")
		}
		seenForwardTests[test.ID] = true
		if err := validateEdgeForwardTest(test); err != nil {
			return err
		}
	}
	if result.Change != nil {
		for _, id := range result.Change.ForwardTests {
			if !seenForwardTests[id] {
				return fmt.Errorf("unregistered forward test named on an Edge change")
			}
		}
	}
	return nil
}

// validateEdgeJudgement checks how decisions were judged: the change's
// session stamps, the verdict counts and list, and the change's own verdict
// and position.
func validateEdgeJudgement(result EdgeResult) error {
	change := result.Change
	if change != nil && (!ValidEdgeSessionStamp(change.PriorSession) || !ValidEdgeSessionStamp(change.DecisionSession)) {
		return fmt.Errorf("invalid Edge session stamp")
	}
	if err := validateEdgeVerdicts(result.Verdicts); err != nil {
		return err
	}
	if change != nil && change.Verdict.Label != "" && !validEdgeVerdict(change.Verdict) {
		return fmt.Errorf("invalid Edge change verdict")
	}
	if change != nil && !validEdgeChangePosition(change.Position) {
		return fmt.Errorf("invalid Edge change position")
	}
	return nil
}

// validateEdgeCoverage checks that no part of the coverage counts more than
// the trade changes found.
func validateEdgeCoverage(coverage EdgeCoverage) error {
	if coverage.TradeChanges < 0 || coverage.EligibleChanges < 0 || coverage.EligibleChanges > coverage.TradeChanges {
		return fmt.Errorf("invalid Edge coverage counts")
	}
	for horizon, count := range coverage.ScoredByHorizon {
		if !validEdgeHorizon(horizon) || count < 0 || count > coverage.TradeChanges {
			return fmt.Errorf("invalid Edge scored coverage")
		}
	}
	for reason, count := range coverage.ReasonCounts {
		if strings.TrimSpace(reason) == "" || count < 0 {
			return fmt.Errorf("invalid Edge reason coverage")
		}
	}
	return nil
}

// validateEdgeSetup checks that setup help appears only in the two states
// that need it, stays within its bounds, and names a missing requirement
// only when its own manifest lists it.
func validateEdgeSetup(result EdgeResult) error {
	setup := result.Setup
	if setup == nil {
		return nil
	}
	setupAllowed := result.State == EdgeStateActionRequired || result.State == EdgeStateInsufficient && result.Reason == "trade_history_unproved"
	unprovedTradesClaimedMissing := result.State == EdgeStateInsufficient && len(setup.MissingRequirements) > 0
	if !setupAllowed || unprovedTradesClaimedMissing || len(setup.ManifestVersion) == 0 || len(setup.ManifestVersion) > 128 || len(setup.Steps) != 3 || len(setup.Sections) == 0 || len(setup.Sections) > 32 || len(setup.MissingRequirements) > 256 {
		return fmt.Errorf("invalid Edge setup contract")
	}
	allowed := make(map[string]bool)
	sectionKeys := make(map[string]bool)
	for _, section := range setup.Sections {
		if !safeEdgeManifestToken(section.Key) || sectionKeys[section.Key] || strings.TrimSpace(section.Label) == "" || len(section.Fields) == 0 || len(section.Fields) > 128 {
			return fmt.Errorf("invalid Edge setup section")
		}
		sectionKeys[section.Key] = true
		allowed[section.Key] = true
		fields := make(map[string]bool)
		for _, field := range section.Fields {
			if !safeEdgeManifestToken(field) || fields[field] {
				return fmt.Errorf("invalid Edge setup field")
			}
			fields[field] = true
			allowed[section.Key+"."+field] = true
		}
	}
	seen := make(map[string]bool)
	for _, requirement := range setup.MissingRequirements {
		if !allowed[requirement] || seen[requirement] {
			return fmt.Errorf("invalid Edge missing query requirement")
		}
		seen[requirement] = true
	}
	return nil
}

// validateEdgeChange checks one expanded change and its score per horizon.
func validateEdgeChange(change *EdgeChangeDetail) error {
	if change == nil {
		return nil
	}
	if !strings.HasPrefix(change.ID, "change_") || !validEdgeAction(change.Action) || !validEdgeDirection(change.Direction) || change.ExecutedAt.IsZero() || !finite(change.DeltaQuantity) || !finite(change.PositionBefore) || !finite(change.PositionAfter) {
		return fmt.Errorf("invalid Edge change detail")
	}
	for _, amount := range []*float64{change.ExecutionVWAP, change.Multiplier, change.DirectCostsBase} {
		if amount != nil && !finite(*amount) {
			return fmt.Errorf("invalid Edge change amount")
		}
	}
	for _, score := range change.Scores {
		if err := validateEdgeChangeScore(score); err != nil {
			return err
		}
	}
	return nil
}

// validateEdgeChangeScore checks that a scored horizon carries the inputs of
// its score and an unscored one carries no market context.
func validateEdgeChangeScore(score EdgeHorizonScore) error {
	if !validEdgeHorizon(score.Sessions) || score.DecisionImpactBase != nil && score.Reason != "" {
		return fmt.Errorf("invalid Edge change score")
	}
	if score.DecisionImpactBase == nil && len(score.MarketContext) > 0 {
		return fmt.Errorf("unscored Edge change carries market context")
	}
	if score.DecisionImpactBase != nil && (score.DecisionNotionalBase == nil || score.DecisionImpactPct == nil || *score.DecisionNotionalBase <= 0) {
		return fmt.Errorf("invalid Edge score ranking inputs")
	}
	if !slices.Contains([]string{"", "daily_bar", "statement_mark", "closing_quote"}, score.CloseSource) || score.CloseSource != "" && score.HorizonClose == nil {
		return fmt.Errorf("invalid Edge score close source")
	}
	for _, amount := range []*float64{score.HorizonClose, score.HorizonFX, score.DecisionNotionalBase, score.DecisionImpactBase, score.DecisionImpactPct} {
		if amount != nil && !finite(*amount) {
			return fmt.Errorf("invalid Edge score amount")
		}
	}
	return validateEdgeMarketContext(score.MarketContext)
}

func validateEdgeOptionReview(review EdgeOptionReview) error {
	coverage := review.Coverage
	counts := [...]int{coverage.ExecutionEpisodes, coverage.OpeningEpisodes, coverage.OpeningOnlyZeroEpisodes, coverage.ClosingEpisodes, coverage.MixedEpisodes, coverage.UnknownEpisodes, coverage.EventEpisodes}
	for _, count := range counts {
		if count < 0 {
			return fmt.Errorf("invalid Edge option coverage")
		}
	}
	if coverage.ExecutionEpisodes != coverage.OpeningEpisodes+coverage.ClosingEpisodes+coverage.MixedEpisodes+coverage.UnknownEpisodes || coverage.OpeningOnlyZeroEpisodes > coverage.OpeningEpisodes {
		return Defect(fmt.Errorf("inconsistent Edge option coverage"))
	}
	if err := validateEdgeOptionDecisions(review.Decisions); err != nil {
		return err
	}
	realized := review.Realized
	if realized.TotalCount < 0 || realized.TotalCount != realized.CompleteCount+realized.PartialCount+realized.UnavailableCount || realized.PositiveCount+realized.NegativeCount+realized.FlatCount != realized.CompleteCount+realized.PartialCount || !validEdgeOptionPage(realized.TotalCount, realized.Offset, len(realized.Episodes), realized.NextOffset) || realized.Truncated != (realized.TotalCount > len(realized.Episodes)) {
		return fmt.Errorf("invalid Edge realized option counts")
	}
	if (realized.KnownPNLBase == nil) != (realized.CompleteCount+realized.PartialCount == 0) || realized.KnownPNLBase != nil && !finite(*realized.KnownPNLBase) {
		return fmt.Errorf("invalid Edge realized option total")
	}
	seen := map[string]bool{}
	for _, episode := range realized.Episodes {
		if seen[episode.ID] {
			return fmt.Errorf("duplicate Edge realized option episode")
		}
		seen[episode.ID] = true
		if err := validateEdgeOptionEpisodeSummary(episode); err != nil {
			return err
		}
	}
	open := review.Open
	if open.TotalCount < 0 || open.TotalCount != open.CompleteCount+open.UnavailableCount || open.PositiveCount+open.NegativeCount+open.FlatCount != open.CompleteCount || !validEdgeOptionPage(open.TotalCount, open.Offset, len(open.Positions), open.NextOffset) || open.Truncated != (open.TotalCount > len(open.Positions)) {
		return fmt.Errorf("invalid Edge open option counts")
	}
	if (open.KnownPNLBase == nil) != (open.CompleteCount == 0) || open.KnownPNLBase != nil && !finite(*open.KnownPNLBase) {
		return fmt.Errorf("invalid Edge open option total")
	}
	if open.TotalCount > 0 && open.SnapshotDate.IsZero() {
		return fmt.Errorf("invalid Edge open option snapshot date")
	}
	seen = map[string]bool{}
	for _, position := range open.Positions {
		if seen[position.ID] {
			return fmt.Errorf("duplicate Edge open option position")
		}
		seen[position.ID] = true
		if err := validateEdgeOptionOpenSummary(position); err != nil {
			return err
		}
	}
	return nil
}

func validEdgeVerdict(verdict EdgeVerdict) bool {
	switch verdict.Label {
	case "helped", "hurt", "no_difference":
		return verdict.ImpactBase != nil && finite(*verdict.ImpactBase) && verdict.Basis == "horizon" && verdict.Sessions == 5
	case "none":
		return verdict.ImpactBase == nil && verdict.Basis == ""
	}
	return false
}

// validEdgeOptionGrade accepts the grades of a closed option position.
func validEdgeOptionGrade(grade string) bool {
	return slices.Contains([]string{"made_money", "lost_money", "flat", "none"}, grade)
}

func validEdgeChangePosition(position *EdgeChangePosition) bool {
	if position == nil {
		return true
	}
	if !slices.Contains([]string{"closed", "open", "unproved"}, position.State) {
		return false
	}
	if position.PositionGrade != "" && (position.State != "closed" || !validEdgeOptionGrade(position.PositionGrade)) {
		return false
	}
	for _, amount := range []*float64{position.PositionPNLBase, position.ResultPct} {
		if amount != nil && !finite(*amount) {
			return false
		}
	}
	return position.ResultPct == nil || position.ReferenceKind != ""
}

func validateEdgeVerdicts(verdicts EdgeVerdicts) error {
	for _, row := range verdicts.Counts {
		if strings.TrimSpace(row.AssetClass) == "" || row.Helped < 0 || row.Hurt < 0 || row.NoDifference < 0 || row.None < 0 {
			return fmt.Errorf("invalid Edge verdict counts")
		}
	}
	if len(verdicts.Recent) > MaxEdgeRecentVerdicts {
		return fmt.Errorf("too many Edge recent verdicts")
	}
	for _, row := range verdicts.Recent {
		if strings.TrimSpace(row.ChangeID) == "" || !validEdgeAction(row.Action) || row.ExecutedAt.IsZero() || !validEdgeVerdict(row.Verdict) || !validEdgeChangePosition(row.Position) {
			return fmt.Errorf("invalid Edge trade verdict")
		}
	}
	return nil
}

func validateEdgeOptionDecisions(decisions EdgeOptionDecisions) error {
	without := 0
	for _, count := range decisions.Reasons {
		if count < 0 {
			return fmt.Errorf("invalid Edge option decision reasons")
		}
		without += count
	}
	if decisions.Changes < 0 || decisions.WithOutcome < 0 || decisions.WithOutcome+without != decisions.Changes {
		return Defect(fmt.Errorf("inconsistent Edge option decision counts"))
	}
	changes, withResult := 0, 0
	for _, roll := range decisions.Actions {
		if !validEdgeAction(roll.Action) || roll.Changes < 0 || roll.WithResult < 0 || roll.WithResult > roll.Changes || roll.Losses < 0 || roll.Losses > roll.WithResult || roll.WithLaterExit < 0 || roll.WithLaterExit > roll.WithResult || roll.LaterExitBetter < 0 || roll.LaterExitBetter > roll.WithLaterExit {
			return fmt.Errorf("invalid Edge option decision row")
		}
		for _, value := range []*float64{roll.MedianResultPct, roll.TotalResultBase, roll.MedianLaterExitPct, roll.TotalLaterExitBase} {
			if value != nil && !finite(*value) {
				return fmt.Errorf("invalid Edge option decision figure")
			}
		}
		changes += roll.Changes
		withResult += roll.WithResult
	}
	if changes != decisions.Changes || withResult != decisions.WithOutcome {
		return Defect(fmt.Errorf("inconsistent Edge option decision rows"))
	}
	return nil
}

func validateEdgeOptionEpisodeSummary(episode EdgeOptionEpisodeSummary) error {
	if !strings.HasPrefix(episode.ID, "option_") || !validEdgeOptionGrouping(episode.Grouping) || !validEdgeOptionLifecycle(episode.Lifecycle) || episode.ActivityFrom.IsZero() || episode.ActivityTo.IsZero() || episode.ActivityFrom.After(episode.ActivityTo) || len(episode.Legs) == 0 {
		return fmt.Errorf("invalid Edge realized option episode")
	}
	if episode.Grouping == "option_event" {
		if episode.Lifecycle != "event" || !validEdgeOptionEventType(episode.EventType) {
			return fmt.Errorf("invalid Edge option lifecycle event")
		}
	} else if episode.EventType != "" || episode.Lifecycle == "event" {
		return fmt.Errorf("invalid Edge option execution lifecycle")
	}
	if err := validateEdgeOptionPNL(episode.PNLStatus, episode.RealizedPNLBase, episode.MissingEvidence); err != nil {
		return err
	}
	for _, leg := range episode.Legs {
		if strings.TrimSpace(leg.Symbol) == "" || !validEdgeOptionIdentity(leg.Expiry, leg.Strike, leg.PutCall, episode.MissingEvidence) {
			return fmt.Errorf("invalid Edge option leg identity")
		}
	}
	return nil
}

func validateEdgeOptionOpenSummary(position EdgeOptionOpenPositionSummary) error {
	if !strings.HasPrefix(position.ID, "option_") || strings.TrimSpace(position.Symbol) == "" || position.SnapshotDate.IsZero() || !validEdgeOptionIdentity(position.Expiry, position.Strike, position.PutCall, position.MissingEvidence) {
		return fmt.Errorf("invalid Edge open option position")
	}
	return validateEdgeOptionPNL(position.PNLStatus, position.OpenPNLBase, position.MissingEvidence)
}

func validateEdgeOptionDetail(detail EdgeOptionDetail) error {
	if !strings.HasPrefix(detail.ID, "option_") {
		return fmt.Errorf("invalid Edge option detail id")
	}
	switch detail.Kind {
	case "realized_episode":
		if detail.Episode == nil || detail.OpenPosition != nil || detail.Episode.ID != detail.ID {
			return fmt.Errorf("invalid Edge realized option detail")
		}
		episode := detail.Episode
		identities := make([]EdgeOptionLegIdentity, 0, len(episode.Legs))
		for _, leg := range episode.Legs {
			identities = append(identities, EdgeOptionLegIdentity{Symbol: leg.Symbol, Underlying: leg.Underlying, Expiry: leg.Expiry, Strike: leg.Strike, PutCall: leg.PutCall})
			if !strings.HasPrefix(leg.ID, "option-leg_") || !validEdgeOptionIdentity(leg.Expiry, leg.Strike, leg.PutCall, leg.MissingEvidence) || !validEdgeOptionTradeSide(leg.Side) || !validEdgeOptionOpenClose(leg.OpenClose) {
				return fmt.Errorf("invalid Edge option execution leg")
			}
			for _, amount := range []*float64{leg.Strike, leg.Multiplier, leg.Quantity, leg.ExecutionPrice, leg.RealizedPNLBase, leg.DirectCostsBase} {
				if amount != nil && !finite(*amount) {
					return fmt.Errorf("invalid Edge option execution amount")
				}
			}
		}
		return validateEdgeOptionEpisodeSummary(EdgeOptionEpisodeSummary{ID: episode.ID, Grouping: episode.Grouping, Lifecycle: episode.Lifecycle, EventType: episode.EventType, Underlying: episode.Underlying, ActivityFrom: episode.ActivityFrom, ActivityTo: episode.ActivityTo, RealizedPNLBase: episode.RealizedPNLBase, PNLStatus: episode.PNLStatus, MissingEvidence: episode.MissingEvidence, Legs: identities})
	case "open_position":
		if detail.OpenPosition == nil || detail.Episode != nil || detail.OpenPosition.ID != detail.ID {
			return fmt.Errorf("invalid Edge open option detail")
		}
		position := detail.OpenPosition
		if err := validateEdgeOptionOpenSummary(position.EdgeOptionOpenPositionSummary); err != nil {
			return err
		}
		if !validEdgeOptionPositionSide(position.Side) {
			return fmt.Errorf("invalid Edge open option side")
		}
		for _, amount := range []*float64{position.Strike, position.Multiplier, position.Quantity, position.MarkPrice, position.CostBasisMoney, position.OpenPNLBase} {
			if amount != nil && !finite(*amount) {
				return fmt.Errorf("invalid Edge open option amount")
			}
		}
		return nil
	default:
		return fmt.Errorf("invalid Edge option detail kind")
	}
}

func validateEdgeOptionPNL(status string, amount *float64, missing []string) error {
	switch status {
	case "complete":
		if amount == nil {
			return fmt.Errorf("complete Edge option P/L is unavailable")
		}
	case "partial":
		if amount == nil || len(missing) == 0 {
			return fmt.Errorf("partial Edge option P/L lacks evidence state")
		}
	case "unavailable":
		if amount != nil || len(missing) == 0 {
			return fmt.Errorf("unavailable Edge option P/L has an amount")
		}
	default:
		return fmt.Errorf("invalid Edge option P/L status")
	}
	if amount != nil && !finite(*amount) {
		return fmt.Errorf("invalid Edge option P/L amount")
	}
	seen := map[string]bool{}
	for _, reason := range missing {
		if seen[reason] || reason != "realized_pnl" && reason != "open_pnl" && reason != "fx_conversion" && reason != "instrument_metadata" {
			return fmt.Errorf("invalid Edge option missing evidence")
		}
		seen[reason] = true
	}
	return nil
}

func validEdgeOptionIdentity(expiry string, strike *float64, putCall string, missing []string) bool {
	missingInstrument := false
	for _, reason := range missing {
		missingInstrument = missingInstrument || reason == "instrument_metadata"
	}
	if missingInstrument {
		return (expiry == "" || validEdgeDate(expiry)) && (strike == nil || finite(*strike)) && (putCall == "" || putCall == "call" || putCall == "put")
	}
	return validEdgeDate(expiry) && strike != nil && finite(*strike) && (putCall == "call" || putCall == "put")
}

func validEdgeDate(value string) bool {
	parsed, err := time.Parse(time.DateOnly, value)
	return err == nil && parsed.Format(time.DateOnly) == value
}

func validEdgeOptionGrouping(value string) bool {
	return value == "exact_order" || value == "unlinked_execution" || value == "option_event"
}

func validEdgeOptionLifecycle(value string) bool {
	return value == "opening" || value == "closing" || value == "mixed" || value == "event" || value == "unknown"
}

func validEdgeOptionEventType(value string) bool {
	return value == "exercise" || value == "assignment" || value == "expiration" || value == "other"
}

func validEdgeOptionTradeSide(value string) bool {
	return value == "buy" || value == "sell" || value == "unknown"
}

func validEdgeOptionOpenClose(value string) bool {
	return value == "opening" || value == "closing" || value == "unknown"
}

func validEdgeOptionPositionSide(value string) bool {
	return value == "long" || value == "short" || value == "unknown"
}

func validateEdgeHorizonSelection(result EdgeResult) error {
	selection := result.HorizonSelection
	if selection.Mode != "automatic" && selection.Mode != "explicit" {
		return fmt.Errorf("invalid Edge horizon selection mode")
	}
	if result.AutomaticHorizon != (selection.Mode == "automatic") || selection.EligibleChanges < 0 || selection.ScoredChanges < 0 || selection.ScoredChanges > selection.EligibleChanges || selection.LargestActionSample < 0 || selection.LargestActionSample > selection.ScoredChanges || selection.MinimumSample != 3 || !finite(selection.CoveragePct) || selection.CoveragePct < 0 || selection.CoveragePct > 100 || selection.MinimumCoveragePct != 25 || strings.TrimSpace(selection.Reason) == "" {
		return fmt.Errorf("invalid Edge horizon selection")
	}
	wantCoverage := 0.0
	if selection.EligibleChanges > 0 {
		wantCoverage = float64(selection.ScoredChanges) / float64(selection.EligibleChanges) * 100
	}
	wantAdequate := selection.ScoredChanges >= selection.MinimumSample && selection.LargestActionSample >= selection.MinimumSample && wantCoverage >= selection.MinimumCoveragePct
	if math.Abs(selection.CoveragePct-wantCoverage) > 1e-9 || selection.Adequate != wantAdequate || selection.EligibleChanges != result.Coverage.EligibleChanges || selection.ScoredChanges != result.Coverage.ScoredByHorizon[result.HorizonSessions] {
		return Defect(fmt.Errorf("inconsistent Edge horizon selection"))
	}
	if selection.Mode == "automatic" {
		validReason := selection.Reason == "snapshot_unavailable" || !selection.Adequate && selection.Reason == "best_available" || selection.Adequate && selection.Reason == "longest_adequately_covered"
		if !validReason {
			return fmt.Errorf("invalid automatic Edge horizon reason")
		}
	} else if selection.Reason != "snapshot_unavailable" && selection.Reason != "explicit_override" {
		return fmt.Errorf("invalid explicit Edge horizon reason")
	}
	return nil
}

func validateEdgeMarketContextRollups(rows []EdgeMarketContextRollup) error {
	seen := map[string]bool{}
	for _, row := range rows {
		if !validEdgeMarketContextIdentity(row.Key, row.Label, row.Kind) || seen[row.Key] || row.SampleCount < 1 || row.MedianChangePct == nil || !finite(*row.MedianChangePct) {
			return fmt.Errorf("invalid Edge market context rollup")
		}
		seen[row.Key] = true
		if row.Kind == "volatility_index" {
			if row.MedianChangePoints == nil || !finite(*row.MedianChangePoints) {
				return fmt.Errorf("invalid Edge volatility context rollup")
			}
		} else if row.MedianChangePoints != nil {
			return fmt.Errorf("invalid Edge proxy context rollup")
		}
	}
	return nil
}

func validateEdgeMarketContext(rows []EdgeMarketContext) error {
	seen := map[string]bool{}
	for _, row := range rows {
		if !validEdgeMarketContextIdentity(row.Key, row.Label, row.Kind) || seen[row.Key] || row.StartDay.IsZero() || row.EndDay.IsZero() || !row.StartDay.Before(row.EndDay) || !finite(row.StartClose) || row.StartClose <= 0 || !finite(row.EndClose) || row.EndClose <= 0 || !finite(row.ChangePct) {
			return fmt.Errorf("invalid Edge market context")
		}
		seen[row.Key] = true
		if row.Kind == "volatility_index" {
			if row.ChangePoints == nil || !finite(*row.ChangePoints) {
				return fmt.Errorf("invalid Edge volatility context")
			}
		} else if row.ChangePoints != nil {
			return fmt.Errorf("invalid Edge proxy context")
		}
	}
	return nil
}

func validEdgeMarketContextIdentity(key, label, kind string) bool {
	switch key {
	case "spy":
		return label == "S&P 500 proxy (SPY)" && kind == "market_proxy"
	case "qqq":
		return label == "Nasdaq-100 proxy (QQQ)" && kind == "market_proxy"
	case "dia":
		return label == "Dow proxy (DIA)" && kind == "market_proxy"
	case "vix":
		return label == "CBOE VIX" && kind == "volatility_index"
	default:
		return false
	}
}

func validEdgeMarketContextKey(key string) bool {
	return key == "spy" || key == "qqq" || key == "dia" || key == "vix"
}

// validEdgeOptionPage checks one page of a list of total rows: rows lie
// inside the list, and next_offset is present exactly when rows remain.
func validEdgeOptionPage(total, offset, rows int, next *int) bool {
	if total < 0 || offset < 0 || rows < 0 || rows > MaxEdgeOptionPage || rows > 0 && offset+rows > total {
		return false
	}
	if offset+rows < total {
		return next != nil && *next == offset+rows
	}
	return next == nil
}

func validEdgeHorizon(value int) bool { return value == 1 || value == 5 || value == 20 }

func validEdgeAction(value string) bool {
	return value == "open" || value == "add" || value == "trim" || value == "exit"
}

func validEdgeDirection(value string) bool { return value == "long" || value == "short" }

func safeEdgeManifestToken(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}
