// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package scorecard

import (
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"time"

	"github.com/osauer/canary/v4/internal/edge"
	"github.com/osauer/canary/v4/internal/rpc"
)

// History is the daily-close evidence behind the scores: each underlying by
// exact contract id, the market proxy, and one series per sector fund with
// the sector each underlying belongs to.
type History struct {
	Underlying   map[int64][]edge.DailyBar
	Market       []edge.DailyBar
	MarketSymbol string
	// Sector holds the sector funds' closes by fund symbol; SectorFunds names
	// each underlying's fund and SectorNames its GICS sector, both by
	// underlying contract id. An underlying absent from SectorFunds is
	// adjusted on the market alone.
	Sector      map[string][]edge.DailyBar
	SectorFunds map[int64]string
	SectorNames map[int64]string
}

// series is one normalized daily-close series with a day index.
type series struct {
	bars  []edge.DailyBar
	index map[string]int
}

func newSeries(bars []edge.DailyBar) series {
	byDay := map[string]edge.DailyBar{}
	for _, bar := range bars {
		if bar.Close <= 0 || bar.Day.IsZero() || math.IsNaN(bar.Close) || math.IsInf(bar.Close, 0) {
			continue
		}
		byDay[dayKey(bar.Day)] = edge.DailyBar{ConID: bar.ConID, Day: dayStart(bar.Day), Close: bar.Close}
	}
	keys := make([]string, 0, len(byDay))
	for key := range byDay {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := series{bars: make([]edge.DailyBar, 0, len(keys)), index: make(map[string]int, len(keys))}
	for i, key := range keys {
		out.bars = append(out.bars, byDay[key])
		out.index[key] = i
	}
	return out
}

func (s series) at(day time.Time) (int, bool) {
	i, ok := s.index[dayKey(day)]
	return i, ok
}

func (s series) firstOnOrAfter(day time.Time) (int, bool) {
	target := dayStart(day)
	i := sort.Search(len(s.bars), func(i int) bool { return !s.bars[i].Day.Before(target) })
	if i >= len(s.bars) {
		return 0, false
	}
	return i, true
}

// entryIndex finds the execution session's bar: the first bar on or after the
// execution day, within EntrySessionSlack.
func (s series) entryIndex(executedAt time.Time) (int, bool) {
	i, ok := s.firstOnOrAfter(executedAt)
	if !ok || s.bars[i].Day.Sub(dayStart(executedAt)) > EntrySessionSlack {
		return 0, false
	}
	return i, true
}

// entryFacts derives the entry facts of one decision from history. An
// option's implied volatility and delta are read at the close of the
// execution session, from the statement's mark of the option that day
// against the underlying's close: two prices of one instant. The fill is an
// intraday price, and inverting it against the close would count the
// underlying's move between the two as volatility.
func entryFacts(d Decision, underlying series, marks []edge.ContractMark) (rpc.ScorecardEntry, int, bool) {
	var out rpc.ScorecardEntry
	switch {
	case d.UnderlyingConID == 0:
		out.Reason = ReasonUnderlyingUnknown
		return out, 0, false
	case len(underlying.bars) == 0:
		out.Reason = ReasonHistoryUnavailable
		return out, 0, false
	}
	idx, ok := underlying.entryIndex(d.ExecutedAt)
	if !ok {
		out.Reason = ReasonEntrySessionMissing
		return out, 0, false
	}
	bar := underlying.bars[idx]
	day, close := bar.Day, bar.Close
	out.SessionDay, out.UnderlyingClose = &day, &close
	if d.Instrument != InstrumentOption {
		return out, idx, true
	}
	if d.Option == nil {
		out.Reason = ReasonInstrumentMetadata
		return out, idx, true
	}
	mark, ok := markOn(marks, day)
	if !ok {
		out.Reason = ReasonEntryMarkUnavailable
		return out, idx, true
	}
	out.OptionMark = &mark
	t := yearsToExpiry(d.Option.Expiry, day)
	if t <= 0 {
		out.Reason = ReasonImpliedVolUnknown
		return out, idx, true
	}
	call := d.Option.Right == RightCall
	iv := ImpliedVol(mark, close, d.Option.Strike, t, RiskFreeRate, DividendYield, call)
	if iv <= 0 {
		out.Reason = ReasonImpliedVolUnknown
		return out, idx, true
	}
	delta := Delta(close, d.Option.Strike, t, iv, RiskFreeRate, DividendYield, call)
	out.ImpliedVol, out.Delta = &iv, &delta
	return out, idx, true
}

// markOn is the statement's mark of a contract on one day.
func markOn(marks []edge.ContractMark, day time.Time) (float64, bool) {
	key := dayKey(day)
	for _, mark := range marks {
		if dayKey(mark.Day) == key && mark.Price > 0 {
			return mark.Price, true
		}
	}
	return 0, false
}

func yearsToExpiry(expiry string, day time.Time) float64 {
	parsed, err := time.Parse(time.DateOnly, expiry)
	if err != nil {
		return 0
	}
	return parsed.Sub(dayStart(day)).Hours() / 24 / 365
}

// exposure is the pre-decision regression of daily underlying log returns on
// the market, and on the market and the name's sector fund together, over at
// most LookbackSessions sessions ending the session before entry. beta,
// rSquared and totalVol come from the market-only fit (the index class reads
// them); when the sector fund's history covers the window, sectorAdjusted is
// true and beta, sectorBeta and idioVol come from the two-factor fit.
// fitted is false when the market did not move across the window.
type exposure struct {
	beta, sectorBeta, idioVol, totalVol, rSquared float64
	fitted, sectorAdjusted                        bool
	sectorReason                                  string
	sessions                                      int
}

func estimateExposure(underlying, market, sector series, entryIdx int) (exposure, string) {
	start := max(0, entryIdx-LookbackSessions)
	if entryIdx-start < MinLookbackSessions {
		return exposure{}, ReasonLookbackShort
	}
	var x, y, xs, ys, s []float64
	for i := start + 1; i < entryIdx; i++ {
		prev, cur := underlying.bars[i-1], underlying.bars[i]
		mPrev, okPrev := market.at(prev.Day)
		mCur, okCur := market.at(cur.Day)
		if !okPrev || !okCur {
			continue
		}
		rm, ru := math.Log(market.bars[mCur].Close/market.bars[mPrev].Close), math.Log(cur.Close/prev.Close)
		x = append(x, rm)
		y = append(y, ru)
		sPrev, okSPrev := sector.at(prev.Day)
		sCur, okSCur := sector.at(cur.Day)
		if okSPrev && okSCur {
			xs = append(xs, rm)
			ys = append(ys, ru)
			s = append(s, math.Log(sector.bars[sCur].Close/sector.bars[sPrev].Close))
		}
	}
	if len(x) < MinLookbackSessions {
		return exposure{}, ReasonMarketHistoryUnavailable
	}
	f := ols(x, y)
	out := exposure{beta: f.beta, idioVol: f.residualSD, totalVol: f.totalSD, rSquared: f.rSquared, fitted: f.ok, sessions: f.n}
	switch {
	case len(sector.bars) == 0:
		out.sectorReason = ReasonSectorUnknown
	case len(s) < MinLookbackSessions:
		out.sectorReason = ReasonSectorHistoryMissing
	default:
		if two := ols2(xs, s, ys); two.ok && two.residualSD > 0 {
			out.beta, out.sectorBeta, out.idioVol, out.sectorAdjusted = two.beta1, two.beta2, two.residualSD, true
		} else {
			// The fund did not move, or moves with the market exactly: the
			// market alone carries the adjustment.
			out.sectorReason = ReasonSectorHistoryMissing
		}
	}
	return out, ""
}

// indexBasis classifies a decision's underlying before any score: list when
// it is on the fixed index list, r_squared when its pre-entry regression on
// the market fits at or above IndexRSquared, empty for a single name. Only
// pre-entry sessions enter, so the class never looks ahead.
func indexBasis(d Decision, exp exposure, estimated bool) string {
	switch {
	case IndexUnderlying(d.Underlying):
		return rpc.ScorecardIndexBasisList
	case estimated && exp.fitted && exp.totalVol > 0 && exp.rSquared >= IndexRSquared:
		return rpc.ScorecardIndexBasisRSquared
	default:
		return ""
	}
}

// scoreContext is what every horizon score of one decision shares.
type scoreContext struct {
	decision   Decision
	entry      rpc.ScorecardEntry
	entryIdx   int
	entryOK    bool
	underlying series
	market     series
	sector     series
	// exposure is estimated once per decision from pre-entry sessions;
	// exposureReason says why it could not be. index scores z on the
	// underlying's total volatility.
	exposure       exposure
	exposureReason string
	index          bool
	marks          []edge.ContractMark
	events         []edge.ContractEvent
	exits          []exitFill
	cost           *FillCost
	costReason     string
	// move is what the no-skill reference of the realised-vs-implied
	// reading needs; zero when the exposure could not be estimated.
	move moveReference
}

// moveReference is what the no-skill reference of a realised-vs-implied
// reading needs of one decision: its underlying's closes, the execution
// session, the underlying's own daily volatility over the sessions before
// it (the market-only fit's σ_total) and the entry week, counted from a
// fixed Monday.
type moveReference struct {
	bars     []edge.DailyBar
	entryIdx int
	vol      float64
	week     int
}

// moveWeek counts the weeks from a fixed Monday to the execution day.
func moveWeek(executedAt time.Time) int {
	return int(math.Floor(dayStart(executedAt).Sub(time.Date(1970, 1, 5, 0, 0, 0, 0, time.UTC)).Hours() / (24 * 7)))
}

// shifted is the reading the decision would have shown had its horizon
// begun shift sessions before the execution session and its option been
// priced at the underlying's own volatility: the move over h sessions
// against vol·√h. With shift at least h the whole window lies at or before
// the execution session's close, so nothing after entry enters. A name whose
// history is shorter than the shift wraps the shift into what it has.
func (m moveReference) shifted(shift, h int) (float64, bool) {
	available := min(m.entryIdx, LookbackSessions)
	if m.vol <= 0 || available < h || shift < h || m.entryIdx >= len(m.bars) {
		return 0, false
	}
	if shift > available {
		shift = h + (shift-h)%(available-h+1)
	}
	from, to := m.bars[m.entryIdx-shift].Close, m.bars[m.entryIdx-shift+h].Close
	return math.Abs(math.Log(to/from)) / (m.vol * math.Sqrt(float64(h))), true
}

// shiftedAll is the decision's shifted reading at every shift from h to
// LookbackSessions sessions, in that order; nil when it has none.
func (m moveReference) shiftedAll(h int) []float64 {
	if _, ok := m.shifted(h, h); !ok {
		return nil
	}
	out := make([]float64, 0, LookbackSessions-h+1)
	for shift := h; shift <= LookbackSessions; shift++ {
		ratio, _ := m.shifted(shift, h)
		out = append(out, ratio)
	}
	return out
}

// noSkillMove is the middle of one decision's shifted readings: what its
// realised-vs-implied ratio reads when the option is priced at the name's
// own volatility and the entry day carries no information.
func noSkillMove(m moveReference, h int) (float64, bool) {
	ratios := m.shiftedAll(h)
	if ratios == nil {
		return 0, false
	}
	return median(ratios), true
}

// noSkillMoveBand is the no-skill reference of a realised-vs-implied median
// over the decisions behind it: the central NoSkillMoveBandShare of the
// median over NoSkillMoveReplicates redraws, and the middle of those
// medians. A redraw moves every decision's horizon back into its name's own
// closes before entry, by a shift of h to LookbackSessions sessions drawn
// once per block of entry weeks, and takes each move against the name's own
// volatility. The decisions of one block move together, so those that share
// a name or a week keep sharing their returns, as they do in the reading
// itself. A block is as many weeks as a horizon spans (one at 5 sessions,
// two at 10, five at 21): entries a week apart overlap at the longer
// horizons and would otherwise count as independent. The generator is
// seeded, so the same evidence yields the same band.
func noSkillMoveBand(moves []moveReference, h int) (low, middle, high float64, ok bool) {
	span := (h + 4) / 5
	var tables [][]float64
	var blockOf []int
	blockIndex := map[int]int{}
	for _, m := range moves {
		table := m.shiftedAll(h)
		if table == nil {
			continue
		}
		tables = append(tables, table)
		blockOf = append(blockOf, floorDiv(m.week, span))
		blockIndex[floorDiv(m.week, span)] = 0
	}
	if len(tables) == 0 {
		return 0, 0, 0, false
	}
	// Blocks take their draws in calendar order, so the band does not depend
	// on the order the decisions arrive in.
	for i, block := range slices.Sorted(maps.Keys(blockIndex)) {
		blockIndex[block] = i
	}
	for i, block := range blockOf {
		blockOf[i] = blockIndex[block]
	}
	rng := rand.New(rand.NewPCG(0x0ddba11, uint64(len(tables))<<8|uint64(h)))
	shifts := make([]int, len(blockIndex))
	ratios := make([]float64, len(tables))
	medians := make([]float64, 0, NoSkillMoveReplicates)
	for range NoSkillMoveReplicates {
		for i := range shifts {
			shifts[i] = rng.IntN(LookbackSessions - h + 1)
		}
		for i, table := range tables {
			ratios[i] = table[shifts[blockOf[i]]]
		}
		medians = append(medians, medianInPlace(ratios))
	}
	sort.Float64s(medians)
	tail := (1 - NoSkillMoveBandShare) / 2
	return quantileSorted(medians, tail), quantileSorted(medians, 0.5), quantileSorted(medians, 1-tail), true
}

// floorDiv divides rounding down, so weeks before the epoch Monday block
// like those after it.
func floorDiv(a, b int) int {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// exitFill is a later fill on the same contract that left it flat.
type exitFill struct {
	day   time.Time
	price float64
}

func scoreHorizon(c scoreContext, h int) rpc.ScorecardHorizonScore {
	// The half-spread does not depend on the horizon; the deprecated
	// per-horizon keys repeat the decision's slippage for one release.
	out := rpc.ScorecardHorizonScore{Sessions: h, SlippageReason: c.costReason}
	if c.cost != nil {
		out.SlippageBp = c.cost.Bp
	}
	if !c.entryOK {
		out.Reason = c.entry.Reason
		return out
	}
	hIdx := c.entryIdx + h
	if hIdx >= len(c.underlying.bars) {
		out.Reason = ReasonImmature
		return out
	}
	out.Matured = true
	if c.decision.Sign == 0 {
		out.Reason = ReasonInstrumentMetadata
		return out
	}
	entryBar, horizonBar := c.underlying.bars[c.entryIdx], c.underlying.bars[hIdx]
	day, close := horizonBar.Day, horizonBar.Close
	out.HorizonDay, out.HorizonClose = &day, &close
	ru := math.Log(horizonBar.Close / entryBar.Close)
	out.UnderlyingReturn = &ru
	mEntry, okEntry := c.market.at(entryBar.Day)
	mHorizon, okHorizon := c.market.at(horizonBar.Day)
	if !okEntry || !okHorizon {
		out.Reason = ReasonMarketHistoryUnavailable
		return out
	}
	rm := math.Log(c.market.bars[mHorizon].Close / c.market.bars[mEntry].Close)
	out.MarketReturn = &rm
	if c.exposureReason != "" {
		out.Reason = c.exposureReason
		return out
	}
	exp := c.exposure
	if exp.fitted {
		beta := exp.beta
		out.Beta = &beta
	}
	var z float64
	if c.index {
		// The index is the market, or near enough: its decisions time the
		// market or hedge it, so z is its whole move over its whole noise.
		if exp.totalVol <= 0 {
			out.Reason = ReasonTotalVolZero
			return out
		}
		total := exp.totalVol
		out.TotalVolDaily = &total
		z = float64(c.decision.Sign) * ru / (total * math.Sqrt(float64(h)))
	} else {
		// A single name left with no residual noise has a flat series or a
		// flat market across the window; a perfect fit was routed to index.
		if !exp.fitted || exp.idioVol <= 0 {
			out.Reason = ReasonIdioVolZero
			return out
		}
		idio := exp.idioVol
		out.IdioVolDaily = &idio
		adjusted := ru - exp.beta*rm
		if exp.sectorAdjusted {
			sEntry, okSEntry := c.sector.at(entryBar.Day)
			sHorizon, okSHorizon := c.sector.at(horizonBar.Day)
			if !okSEntry || !okSHorizon {
				out.Reason = ReasonSectorHistoryMissing
				return out
			}
			rs := math.Log(c.sector.bars[sHorizon].Close / c.sector.bars[sEntry].Close)
			sectorBeta := exp.sectorBeta
			out.SectorReturn, out.SectorBeta = &rs, &sectorBeta
			adjusted -= sectorBeta * rs
		}
		z = float64(c.decision.Sign) * adjusted / (idio * math.Sqrt(float64(h)))
	}
	out.Z = &z
	if c.decision.Instrument != InstrumentOption {
		out.RVIReason, out.WrapperReason = ReasonNotOption, ReasonNotOption
		return out
	}
	if c.entry.ImpliedVol == nil {
		out.RVIReason, out.WrapperReason = c.entry.Reason, c.entry.Reason
		return out
	}
	rvi := math.Abs(ru) / (*c.entry.ImpliedVol * math.Sqrt(float64(h)/252))
	out.RealisedVsImplied = &rvi
	if middle, ok := noSkillMove(c.move, h); ok {
		out.RealisedVsImpliedNoSkill = &middle
	}
	out.WrapperBase, out.WrapperReason = wrapper(c, entryBar, horizonBar)
	return out
}

// wrapper is the option's P&L minus the P&L of the delta-equivalent stock
// position over the same sessions, in base currency at execution FX. Both
// legs start at the close of the execution session (the option at its
// statement mark that day) and end at one close: the horizon's, a lifecycle
// event's, or the last one before the fill that closed the position. A fill
// is an intraday price and the underlying's history holds closes only, so a
// leg that started or ended at a fill would count the underlying's move
// between that fill and the session's close for one leg and not the other.
func wrapper(c scoreContext, entryBar, horizonBar edge.DailyBar) (*float64, string) {
	d := c.decision
	if d.Multiplier == nil || c.entry.Delta == nil || c.entry.OptionMark == nil {
		return nil, firstNonEmpty(c.entry.Reason, ReasonEntryMarkUnavailable)
	}
	fx := 1.0
	if d.ExecutionFX != nil {
		fx = *d.ExecutionFX
	} else if d.Currency != "" && d.Currency != "USD" {
		// The base currency is unknown to the pure core; a stated FX is
		// required whenever the leg is not in the same currency as the
		// scores' base.
		return nil, ReasonFXUnknown
	}
	valueDay, value, reason := optionValueBy(c, entryBar.Day, horizonBar.Day)
	if reason != "" {
		return nil, reason
	}
	sIdx, sOK := c.underlying.at(valueDay)
	if !sOK {
		return nil, ReasonHistoryUnavailable
	}
	signedQty := d.Quantity
	if d.Side == SideSell {
		signedQty = -signedQty
	}
	optionPnL := signedQty * *d.Multiplier * (value - *c.entry.OptionMark) * fx
	stockPnL := *c.entry.Delta * *d.Multiplier * signedQty * (c.underlying.bars[sIdx].Close - entryBar.Close) * fx
	out := optionPnL - stockPnL
	return &out, ""
}

// optionValueBy returns the option's value at the close that ends the
// wrapper, the earliest of: the last close before a fill that left the
// contract flat (the statement's mark that day), a lifecycle event, or the
// horizon day (the statement's mark). Nothing is interpolated; the reason
// says why no close values it.
func optionValueBy(c scoreContext, entryDay, horizonDay time.Time) (time.Time, float64, string) {
	best, bestDay, bestReason, found := 0.0, time.Time{}, "", false
	consider := func(day time.Time, value float64, reason string) {
		if !found || day.Before(bestDay) {
			best, bestDay, bestReason, found = value, day, reason, true
		}
	}
	for _, exit := range c.exits {
		if !exit.day.After(entryDay) || exit.day.After(horizonDay) {
			continue
		}
		// The position was held through the close before the exit and no
		// further: that close ends both legs.
		idx, ok := c.underlying.firstOnOrAfter(exit.day)
		if !ok || idx == 0 {
			consider(exit.day, 0, ReasonHistoryUnavailable)
			continue
		}
		last := c.underlying.bars[idx-1].Day
		if !last.After(entryDay) {
			consider(exit.day, 0, ReasonClosedBeforeNextClose)
			continue
		}
		if mark, ok := markOn(c.marks, last); ok {
			consider(last, mark, "")
		} else {
			consider(last, 0, ReasonMarkUnavailable)
		}
	}
	for _, event := range c.events {
		if !event.Day.After(entryDay) || event.Day.After(horizonDay) {
			continue
		}
		switch event.EventType {
		case "expiration":
			consider(event.Day, 0, "")
		case "exercise", "assignment":
			if event.Price != nil && *event.Price > 0 {
				consider(event.Day, *event.Price, "")
				continue
			}
			if c.decision.Option == nil {
				continue
			}
			if idx, ok := c.underlying.at(event.Day); ok {
				spot := c.underlying.bars[idx].Close
				intrinsic := math.Max(0, spot-c.decision.Option.Strike)
				if c.decision.Option.Right == RightPut {
					intrinsic = math.Max(0, c.decision.Option.Strike-spot)
				}
				consider(event.Day, intrinsic, "")
			}
		}
	}
	if found {
		return bestDay, best, bestReason
	}
	if mark, ok := markOn(c.marks, horizonDay); ok {
		return dayStart(horizonDay), mark, ""
	}
	return time.Time{}, 0, ReasonMarkUnavailable
}

func dayKey(v time.Time) string { return v.UTC().Format(time.DateOnly) }

func dayStart(v time.Time) time.Time {
	y, m, d := v.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
