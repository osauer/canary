// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Edge level replay: the owner's level rule for a losing call (trim, cut,
// stop level, last-hour sale, buy back) replayed on the stock's five-minute
// bars of every past session he held a call on the stock, beside holding and
// reducing at once, on the stock and on the long calls held (modelled
// option prices where none is recorded), and his own trades in the calls.
// Read-only: it never touches the order path.
const (
	MethodEdgeLevels        = "edge.levels"
	EdgeLevelsSchemaVersion = "edge-levels-v1"

	// EdgeLevelsReadingPriorLow and EdgeLevelsReadingDownOnDay are the two
	// readings of which calls get the rule: the stock under the prior
	// session's low at the look (the design's default), or down on the day.
	EdgeLevelsReadingPriorLow  = "prior_low"
	EdgeLevelsReadingDownOnDay = "down_on_day"

	// EdgeLevelsRowLosing and the three after it are the kinds of row a day
	// drafts at the first-hour look: under the prior low (losing), inside the
	// prior range (watched), above the prior high (working); and a watched
	// row whose stock closed a bar under the prior low later, before the
	// last hour, drafted then (EdgeLevelsDay.Later).
	EdgeLevelsRowLosing       = "losing"
	EdgeLevelsRowWatched      = "watched"
	EdgeLevelsRowWorking      = "working"
	EdgeLevelsRowWatchedLater = "watched_then_losing"

	// EdgeLevelsSizeHalves and EdgeLevelsSizeThirds are the two sizes.
	EdgeLevelsSizeHalves = "halves"
	EdgeLevelsSizeThirds = "thirds"

	// EdgeLevelsVersionHeld and the four after it are the results each
	// drafted day is valued under.
	EdgeLevelsVersionHeld    = "held"
	EdgeLevelsVersionAtOnce  = "reduced_at_once"
	EdgeLevelsVersionRule    = "rule"
	EdgeLevelsVersionBuyBack = "rule_buy_back"
	EdgeLevelsVersionIndex   = "rule_index_cut"
	// EdgeLevelsVersionNearTrim is the rule with its first trim a quarter of
	// the way up the day's range at the moment, in place of the midpoint.
	EdgeLevelsVersionNearTrim = "rule_near_trim"

	// EdgeLevelsBasisStock and EdgeLevelsBasisOption say what a figure is a
	// percentage of: the stock position, or the calls held on it.
	EdgeLevelsBasisStock  = "stock"
	EdgeLevelsBasisOption = "option"

	// EdgeLevelsRecorded and EdgeLevelsModelled mark an option figure's end
	// value: every held contract had a recorded price that day (the
	// statement's mark, a trade's closing price or the recorder's mid), or
	// at least one was modelled.
	EdgeLevelsRecorded = "recorded"
	EdgeLevelsModelled = "modelled"

	// EdgeLevelsEntryLaterBuyBack and the three after it are the kinds of
	// entry the replay judges as buys; EdgeLevelsEntryBought, Never and
	// Pending are an entry's states.
	EdgeLevelsEntryLaterBuyBack = "later_buy_back"
	EdgeLevelsEntryAddAboveHigh = "add_above_prior_high"
	EdgeLevelsEntryAddReclaim   = "add_reclaim"
	EdgeLevelsEntryOwnerAdd     = "owner_add"
	EdgeLevelsEntryBought       = "bought"
	EdgeLevelsEntryNever        = "never"
	EdgeLevelsEntryPending      = "pending"

	// EdgeLevelsHalfAll and the two after it name the sample's halves.
	EdgeLevelsHalfAll    = "all"
	EdgeLevelsHalfFirst  = "first"
	EdgeLevelsHalfSecond = "second"
)

// EdgeLevelsVersions lists the versions in the order they are reported.
var EdgeLevelsVersions = []string{EdgeLevelsVersionHeld, EdgeLevelsVersionAtOnce, EdgeLevelsVersionRule, EdgeLevelsVersionBuyBack, EdgeLevelsVersionIndex, EdgeLevelsVersionNearTrim}

// EdgeLevelsParams bounds the sessions replayed; empty means every session
// the retained statements and Canary's calendar cover.
type EdgeLevelsParams struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// EverySession replays the names of the held sample on every session in
	// the bounds, as if a call had been held on each throughout: the way to
	// read the rule in a period the statements do not reach. The names are
	// the ones held since, so they are the survivors of that period. With it,
	// From may lie before Canary's calendar; the sessions are then the days
	// the index has a recorded daily bar.
	EverySession bool `json:"every_session,omitempty"`
}

// NormalizeEdgeLevelsParams checks the optional session dates.
func NormalizeEdgeLevelsParams(p EdgeLevelsParams) (EdgeLevelsParams, error) {
	p.From, p.To = strings.TrimSpace(p.From), strings.TrimSpace(p.To)
	for _, day := range []string{p.From, p.To} {
		if day == "" {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return p, fmt.Errorf("dates are YYYY-MM-DD")
		}
	}
	if p.From != "" && p.To != "" && p.From > p.To {
		return p, fmt.Errorf("from is after to")
	}
	return p, nil
}

// EdgeLevelsLookMinutes are the looks the replay is run at, in minutes after
// the open: half an hour and the design's first-hour look. The look sets
// the levels (the cut level is the session's low by then), so each is a
// version of its own.
var EdgeLevelsLookMinutes = []int{30, MarketReadLookMinutes}

// EdgeLevelsResult is the replay: how it was run and, per look, the sample,
// a summary per reading, row, half and size, the counts beside the money,
// and one row per stock-day.
type EdgeLevelsResult struct {
	SchemaVersion string `json:"schema_version"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
	NotExecution  bool   `json:"not_execution"`
	// From and To are the first and last session in the sample.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// EverySession marks a run on every session in the bounds for the names
	// of the held sample, not on the days a call was held.
	EverySession bool `json:"every_session,omitempty"`
	// Pending counts the stock-days whose five-minute bars Canary is still
	// reading from the broker; Incomplete is true while any is pending. The
	// read goes on after the answer, and a later run includes those days.
	Pending       int              `json:"pending"`
	PendingReason string           `json:"pending_reason,omitempty"`
	Incomplete    bool             `json:"incomplete"`
	Method        EdgeLevelsMethod `json:"method"`
	Looks         []EdgeLevelsLook `json:"looks"`
}

// EdgeLevelsLook is the replay at one look. Split is the first session of
// the sample's second half.
type EdgeLevelsLook struct {
	LookMinutes int               `json:"look_minutes"`
	Split       string            `json:"split,omitempty"`
	Sample      EdgeLevelsSample  `json:"sample"`
	Summary     []EdgeLevelsSum   `json:"summary"`
	Counts      []EdgeLevelsTally `json:"counts"`
	// Insurance reads the selling versions by the review's test; Entries
	// judges the buys; Option says how much of the option figures is recorded.
	Insurance []EdgeLevelsInsurance `json:"insurance"`
	Entries   []EdgeLevelsEntrySum  `json:"entries"`
	Actual    []EdgeLevelsActualSum `json:"actual"`
	Option    EdgeLevelsOptionShare `json:"option"`
	Days      []EdgeLevelsDay       `json:"days"`
}

// EdgeLevelsMethod says how the replay runs, in words a reader can check.
type EdgeLevelsMethod struct {
	Rule    []string `json:"rule"`
	Prices  string   `json:"prices"`
	Sample  string   `json:"sample"`
	Index   string   `json:"index"`
	History string   `json:"history"`
	// Money says how a result is valued on the calls held; Test how the
	// sales are read as insurance and the buys as entries.
	Money string   `json:"money"`
	Test  []string `json:"test"`
}

// EdgeLevelsInsurance is one selling version read as insurance, for one
// reading, size, half and basis. A cut is a fall that turned when the stock
// closed that session above the cut level and a fall that kept going when it
// closed at or under it. Cost and saving are the version's result less
// held's on those days, per cut, in percent of the position at the moment;
// the worst figures are the lowest result over the group's days, never above
// zero. Days counts every drafted day of the group.
type EdgeLevelsInsurance struct {
	Reading string `json:"reading"`
	Size    string `json:"size"`
	Half    string `json:"half"`
	Version string `json:"version"`
	Basis   string `json:"basis"`
	Days    int    `json:"days"`
	Cuts    int    `json:"cuts"`

	Turned             int      `json:"turned"`
	TurnedCostClosePct float64  `json:"turned_cost_close_pct"`
	TurnedH5           int      `json:"turned_h5"`
	TurnedCostH5Pct    *float64 `json:"turned_cost_h5_pct,omitempty"`
	// The medians beside the means: an option result is a percentage of a
	// small premium, and one day can carry a mean.
	TurnedCostCloseMedianPct float64  `json:"turned_cost_close_median_pct"`
	TurnedCostH5MedianPct    *float64 `json:"turned_cost_h5_median_pct,omitempty"`

	KeptGoing          int      `json:"kept_going"`
	KeptSavingClosePct float64  `json:"kept_saving_close_pct"`
	KeptH5             int      `json:"kept_h5"`
	KeptSavingH5Pct    *float64 `json:"kept_saving_h5_pct,omitempty"`

	KeptSavingCloseMedianPct float64  `json:"kept_saving_close_median_pct"`
	KeptSavingH5MedianPct    *float64 `json:"kept_saving_h5_median_pct,omitempty"`

	// On the option basis, the same four figures weighted by money: the
	// summed difference to held over the summed value at the moment, in
	// percent, and that summed difference itself. A mean of percentages
	// gives a day with a few cents of premium the weight of the largest
	// position; these do not.
	Money *EdgeLevelsInsuranceMoney `json:"money,omitempty"`

	WorstHeldClosePct float64 `json:"worst_held_close_pct"`
	WorstPlanClosePct float64 `json:"worst_plan_close_pct"`
	WorstHeldH5Pct    float64 `json:"worst_held_h5_pct"`
	WorstPlanH5Pct    float64 `json:"worst_plan_h5_pct"`

	// How near the day's low the first cut sold: the sale above the
	// session's daily low in percent, its median and the cuts within 1%.
	CutAboveLowMedianPct float64 `json:"cut_above_low_median_pct"`
	CutsWithin1PctOfLow  int     `json:"cuts_within_1pct_of_low"`
}

// EdgeLevelsMoneyCell is one money-weighted figure: over Days, the summed
// difference (Money) over the summed value of the calls at the moment
// (Weight), in percent. LargestDayShare is the largest single position's
// share of the weight, not of the money. LargestDayMoney is the one day's
// difference in money that is largest either way, signed, and
// PctWithoutLargestDay the figure without that day, on the others' weight
// (absent when no other day carries weight): whether one day makes the
// figure.
type EdgeLevelsMoneyCell struct {
	Days                 int      `json:"days"`
	Pct                  float64  `json:"pct"`
	Money                float64  `json:"money"`
	Weight               float64  `json:"weight"`
	LargestDayShare      float64  `json:"largest_day_share"`
	LargestDayMoney      float64  `json:"largest_day_money,omitempty"`
	PctWithoutLargestDay *float64 `json:"pct_without_largest_day,omitempty"`
}

// EdgeLevelsInsuranceMoney is an insurance row on the calls weighted by
// money: the falls that turned, the falls that kept going and all cuts
// together, each against holding, at the close and five sessions on.
type EdgeLevelsInsuranceMoney struct {
	TurnedClose EdgeLevelsMoneyCell `json:"turned_close"`
	TurnedH5    EdgeLevelsMoneyCell `json:"turned_h5"`
	KeptClose   EdgeLevelsMoneyCell `json:"kept_close"`
	KeptH5      EdgeLevelsMoneyCell `json:"kept_h5"`
	AllClose    EdgeLevelsMoneyCell `json:"all_close"`
	AllH5       EdgeLevelsMoneyCell `json:"all_h5"`
}

// EdgeLevelsActualSum sets what the owner did beside the versions, over the
// days he traded the stock's calls whose result is valued and whose trades
// reconcile with the statements: his result less held's, and on drafted
// days less the rule's (in halves), weighted by money. Reading is empty for
// every day of the sample.
type EdgeLevelsActualSum struct {
	Reading string `json:"reading,omitempty"`
	Half    string `json:"half"`
	// Traded is the days he traded in the group; Days those that count.
	Traded         int                 `json:"traded"`
	Days           int                 `json:"days"`
	VsHeldClose    EdgeLevelsMoneyCell `json:"vs_held_close"`
	VsHeldH5       EdgeLevelsMoneyCell `json:"vs_held_h5"`
	VsRuleClose    EdgeLevelsMoneyCell `json:"vs_rule_close"`
	VsRuleH5       EdgeLevelsMoneyCell `json:"vs_rule_h5"`
	BeatsHeldClose int                 `json:"beats_held_close"`
}

// EdgeLevelsOptionPct is a result on the calls held: the position's value
// against its modelled value at the moment, in percent, with what the end
// value is (recorded or modelled).
type EdgeLevelsOptionPct struct {
	// MomentValue is the calls' modelled value at the moment, in the
	// contract's currency: what the percentages are of, and the weight of
	// the day in a money-weighted figure.
	MomentValue float64  `json:"moment_value"`
	ClosePct    float64  `json:"close_pct"`
	CloseSource string   `json:"close_source"`
	H5Pct       *float64 `json:"h5_pct,omitempty"`
	H5Source    string   `json:"h5_source,omitempty"`
}

// EdgeLevelsEntry is one buy judged as an entry: a later-session buy back
// after a cut, an add the replay's rules made, or an add the owner made. H5Pct
// is the stock's close five sessions after the buy against the buy price;
// OptionH5Pct the same on the calls. A buy back that never came, or whose
// five sessions have not all closed, is kept with its state.
type EdgeLevelsEntry struct {
	Kind         string    `json:"kind"`
	State        string    `json:"state"`
	Day          string    `json:"day,omitempty"`
	At           time.Time `json:"at,omitzero"`
	Price        float64   `json:"price,omitempty"`
	H5Pct        *float64  `json:"h5_pct,omitempty"`
	OptionH5Pct  *float64  `json:"option_h5_pct,omitempty"`
	OptionSource string    `json:"option_source,omitempty"`
}

// EdgeLevelsEntrySum counts one kind of entry and what it earned against
// its baseline (staying out after the cut; not adding): the mean result five
// sessions after the buy, on the stock and on the calls. Reading is set for
// buy backs (whose cuts the reading drafts); adds are read on every day.
type EdgeLevelsEntrySum struct {
	Kind    string `json:"kind"`
	Reading string `json:"reading,omitempty"`
	Half    string `json:"half"`
	// Cuts is the cuts a buy back could follow; zero for adds.
	Cuts    int `json:"cuts,omitempty"`
	Bought  int `json:"bought"`
	Never   int `json:"never"`
	Pending int `json:"pending"`

	Judged    int      `json:"judged"`
	H5MeanPct *float64 `json:"h5_mean_pct,omitempty"`
	H5Wins    int      `json:"h5_wins"`

	OptionJudged    int      `json:"option_judged"`
	OptionRecorded  int      `json:"option_recorded"`
	OptionH5MeanPct *float64 `json:"option_h5_mean_pct,omitempty"`
	OptionH5Wins    int      `json:"option_h5_wins"`
}

// EdgeLevelsOptionShare says how much of a look's option figures rests on
// recorded prices: the days with an option result, the days without one (no
// recorded price of a held call at the prior close, or one no volatility
// explains), and the end values that
// were recorded, at the close and five sessions on. ActualDays is the days
// the owner traded the stock's options, ActualUnpriced those of them whose
// result could not be valued.
type EdgeLevelsOptionShare struct {
	Days           int `json:"days"`
	Unavailable    int `json:"unavailable"`
	CloseRecorded  int `json:"close_recorded"`
	H5Days         int `json:"h5_days"`
	H5Recorded     int `json:"h5_recorded"`
	ActualDays     int `json:"actual_days"`
	ActualUnpriced int `json:"actual_unpriced"`
	// ActualUnreconciled is the valued days whose position after his trades
	// is not the session statement's: a row missing or read twice. They are
	// kept per day and left out of the aggregate.
	ActualUnreconciled int `json:"actual_unreconciled"`
}

// EdgeLevelsActual is what the owner did that session in the stock's
// options, from the statement's trades (a trade made by hand in TWS is among
// them): the number of sales and buys and the position's value after them
// against its modelled value at the moment, with the trades' own prices.
type EdgeLevelsActual struct {
	// Sales and Buys count his orders, not their partial executions.
	Sales int `json:"sales"`
	Buys  int `json:"buys"`
	// Reconciled: the calls held at the prior close plus the session's
	// trades are the calls the session's statement holds.
	Reconciled bool                 `json:"reconciled"`
	Result     *EdgeLevelsOptionPct `json:"result,omitempty"`
}

// EdgeLevelsSample counts the sample and what was left out, by reason.
type EdgeLevelsSample struct {
	StockDays int            `json:"stock_days"`
	Sessions  int            `json:"sessions"`
	Names     int            `json:"names"`
	Rows      map[string]int `json:"rows"`
	Excluded  map[string]int `json:"excluded"`
}

// EdgeLevelsSum is one group's results: the mean result per version at the
// session's close and five sessions later, in percent of the position's
// value at the moment, and on how many days each version beat holding.
type EdgeLevelsSum struct {
	Reading   string                 `json:"reading"`
	Row       string                 `json:"row"`
	Half      string                 `json:"half"`
	Size      string                 `json:"size"`
	StockDays int                    `json:"stock_days"`
	Sessions  int                    `json:"sessions"`
	Names     int                    `json:"names"`
	Results   []EdgeLevelsResultMean `json:"results"`
}

// EdgeLevelsResultMean is one version's mean result in a group.
type EdgeLevelsResultMean struct {
	Version        string   `json:"version"`
	CloseMeanPct   float64  `json:"close_mean_pct"`
	CloseBeatsHeld int      `json:"close_beats_held"`
	CloseDays      int      `json:"close_days"`
	H5MeanPct      *float64 `json:"h5_mean_pct,omitempty"`
	H5BeatsHeld    int      `json:"h5_beats_held"`
	H5Days         int      `json:"h5_days"`
	// The same means on the calls held, over the days with an option result.
	OptionCloseMeanPct *float64 `json:"option_close_mean_pct,omitempty"`
	OptionCloseDays    int      `json:"option_close_days"`
	OptionH5MeanPct    *float64 `json:"option_h5_mean_pct,omitempty"`
	OptionH5Days       int      `json:"option_h5_days"`
}

// EdgeLevelsTally is what the review counts beside the money, for one
// reading and half, on the rule in halves (the buy back's round trips on the
// rule with its buy back).
type EdgeLevelsTally struct {
	Reading string `json:"reading"`
	Half    string `json:"half"`
	Days    int    `json:"days"`
	// Cuts fired, and how many closed the session above the cut's sale, with
	// the mean of the close against the sale in percent.
	Cuts              int     `json:"cuts"`
	CutsClosedAbove   int     `json:"cuts_closed_above"`
	CutCloseVsSalePct float64 `json:"cut_close_vs_sale_pct"`
	// Crossings of the cut level (a bar traded under it), those that held
	// for two closes and those that came back first; for the held ones the
	// mean of the second close against the level in percent: what the wait
	// cost (negative) or saved against a sale at the touch.
	Crossings        int     `json:"crossings"`
	CrossingsHeld    int     `json:"crossings_held"`
	CrossingsNotHeld int     `json:"crossings_not_held"`
	WaitVsTouchPct   float64 `json:"wait_vs_touch_pct"`
	// Days the stop level was touched, of them those that closed back above
	// the cut level and those that closed under the stop level.
	StopTouches         int `json:"stop_touches"`
	StopClosedAboveCut  int `json:"stop_closed_above_cut"`
	StopClosedBelowStop int `json:"stop_closed_below_stop"`
	// Days the low broke after the moment, of them those whose best bounce
	// before the break stalled short of the nearer trim level, with the mean
	// shortfall in percent of the trim level.
	LowBreaks      int     `json:"low_breaks"`
	BouncesStalled int     `json:"bounces_stalled"`
	StallShortPct  float64 `json:"stall_short_pct"`
	// Buy backs, and the mean of the buy against the sale in percent: what a
	// round trip cost (positive bought dearer).
	RoundTrips       int     `json:"round_trips"`
	RoundTripCostPct float64 `json:"round_trip_cost_pct"`
	// Trims and last-hour sales that fired.
	Trims     int `json:"trims"`
	TimeSales int `json:"time_sales"`
}

// EdgeLevelsDay is one stock-day: the key a later slice joins on (symbol,
// session, contracts held at the prior close), the row at the first-hour
// look, the draft at the look and, for a watched row whose stock went under
// the prior low later, the draft then.
type EdgeLevelsDay struct {
	Symbol    string  `json:"symbol"`
	Session   string  `json:"session"`
	Contracts float64 `json:"contracts"`
	Half      string  `json:"half"`
	Short     bool    `json:"short_session,omitempty"`
	// Row is the kind of row at the look (losing, watched or working);
	// DownOnDay is the look's price under the prior close (the second
	// reading).
	Row       string          `json:"row"`
	DownOnDay bool            `json:"down_on_day"`
	Prior     MarketReadPrior `json:"prior"`
	ATR14     float64         `json:"atr_14"`
	// SessionHigh and SessionLow are the session's daily bar, the whole
	// day's range. Close is the session's daily close; Close5 the close five
	// sessions later, absent when that session has not closed.
	SessionHigh float64          `json:"session_high"`
	SessionLow  float64          `json:"session_low"`
	Close       float64          `json:"close"`
	Close5      *float64         `json:"close_5,omitempty"`
	Close5Day   string           `json:"close_5_day,omitempty"`
	Look        EdgeLevelsDraft  `json:"look"`
	Later       *EdgeLevelsDraft `json:"later,omitempty"`
	// Adds are the adds the replay's two rules made after the look and the
	// ones the owner made that session; Actual is what he did in the stock's
	// options, set on the days he traded them.
	Adds   []EdgeLevelsEntry `json:"adds,omitempty"`
	Actual *EdgeLevelsActual `json:"actual,omitempty"`
}

// EdgeLevelsDraft is a row's levels frozen at its moment and the results
// valued from that moment. A row the rule does not draft carries the held
// result only.
type EdgeLevelsDraft struct {
	Moment      time.Time `json:"moment"`
	MomentPrice float64   `json:"moment_price"`
	DayHigh     float64   `json:"day_high"`
	DayLow      float64   `json:"day_low"`
	DayMid      float64   `json:"day_mid"`
	Cut         float64   `json:"cut"`
	Stop        float64   `json:"stop"`
	Trims       []float64 `json:"trims"`
	// NearTrim is the quarter-range trim level the near-trim version uses.
	NearTrim float64               `json:"near_trim"`
	Results  []EdgeLevelsDayResult `json:"results"`
	// LaterBuyBack is set when the rule's cut fired: the first daily close
	// back above the cut level within the five sessions after the cut's.
	LaterBuyBack *EdgeLevelsEntry `json:"later_buy_back,omitempty"`
}

// EdgeLevelsDayResult is one version and size on one day.
type EdgeLevelsDayResult struct {
	Version  string            `json:"version"`
	Size     string            `json:"size"`
	ClosePct float64           `json:"close_pct"`
	H5Pct    *float64          `json:"h5_pct,omitempty"`
	Events   []EdgeLevelsEvent `json:"events"`
	// Option is the same result on the calls held, when they could be priced.
	Option *EdgeLevelsOptionPct `json:"option,omitempty"`
}

// EdgeLevelsEvent is one sale or buy the version made, a fraction of the
// position at the moment, at a modelled price.
type EdgeLevelsEvent struct {
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Fraction float64   `json:"fraction"`
	Price    float64   `json:"price"`
}

// ValidateEdgeLevelsResult refuses a result that is not marked
// not_execution, carries another schema or a non-finite figure.
func ValidateEdgeLevelsResult(r EdgeLevelsResult) error {
	if r.SchemaVersion != EdgeLevelsSchemaVersion {
		return fmt.Errorf("edge levels schema %q is not %s", r.SchemaVersion, EdgeLevelsSchemaVersion)
	}
	if !r.NotExecution {
		return fmt.Errorf("edge levels result must be marked not_execution")
	}
	if r.Incomplete != (r.Pending > 0) {
		return fmt.Errorf("edge levels incomplete flag disagrees with its pending days")
	}
	finite := func(v ...float64) bool {
		for _, x := range v {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return false
			}
		}
		return true
	}
	for _, look := range r.Looks {
		if err := validateEdgeLevelsLook(look, finite); err != nil {
			return err
		}
	}
	return nil
}

func validateEdgeLevelsLook(r EdgeLevelsLook, finite func(...float64) bool) error {
	for _, s := range r.Summary {
		for _, m := range s.Results {
			if !finite(m.CloseMeanPct) || m.H5MeanPct != nil && !finite(*m.H5MeanPct) {
				return fmt.Errorf("edge levels summary carries a non-finite figure")
			}
		}
	}
	for _, d := range r.Days {
		drafts := []EdgeLevelsDraft{d.Look}
		if d.Later != nil {
			drafts = append(drafts, *d.Later)
		}
		for _, draft := range drafts {
			for _, res := range draft.Results {
				if !finite(res.ClosePct) || res.H5Pct != nil && !finite(*res.H5Pct) {
					return fmt.Errorf("edge levels day %s %s carries a non-finite figure", d.Symbol, d.Session)
				}
			}
		}
	}
	return nil
}
