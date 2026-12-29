// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The level replay (edge.levels) replays the owner's level rule on the
// five-minute bars of every past session he held a call on a stock
// (internal/edge/level_replay.go has the rule). It reads what the exit
// replay reads (the Flex statements and each name's retained daily history)
// and, beside it, the sessions' five-minute bars, which it keeps: one state
// document per name and month, never evicted, so a run tomorrow without the
// gateway gives the same answer. A session it lacks is read from the broker
// in the background, one window of at most seven days at a time, and the run
// answers with what it holds and counts the rest as pending.

const (
	stateKindLevelBars = "edge_level_bars"
	levelBarsDocVer    = 1
	// levelIndexSymbol is the index the cut's index reading uses: the S&P 500
	// fund, because the dated five-minute read serves US stocks and funds
	// only.
	levelIndexSymbol = "SPY"
	// levelFillWindow bounds one background fill of missing sessions;
	// levelReadTimeout one broker read.
	levelFillWindow  = 45 * time.Minute
	levelReadTimeout = 20 * time.Second
	// levelHorizonSessions is the second valuation's horizon, the one the
	// scorecard judges a decision at.
	levelHorizonSessions = 5
	// levelDailyLeadDays is how far before a name's first sample session its
	// daily history must reach: the 14-session average true range.
	levelDailyLeadDays = 30
)

// levelBarsDoc is one name's five-minute bars of one month, by session. A
// session read with no bars is kept empty, so it is not read again.
type levelBarsDoc struct {
	Version  int                         `json:"version"`
	Symbol   string                      `json:"symbol"`
	Month    string                      `json:"month"`
	Sessions map[string]levelBarsSession `json:"sessions"`
}

type levelBarsSession struct {
	ReadAt time.Time     `json:"read_at"`
	Bars   []levelBarRow `json:"bars"`
}

type levelBarRow struct {
	T time.Time `json:"t"`
	O float64   `json:"o"`
	H float64   `json:"h"`
	L float64   `json:"l"`
	C float64   `json:"c"`
}

// levelFillStore holds the one background fill in flight; a run that starts
// while it goes on waits on it instead of starting another.
type levelFillStore struct {
	mu   sync.Mutex
	done chan struct{}
	// lastErr is the first broker failure of the last fill; daily names the
	// names whose daily history a fill has tried, and failed the names whose
	// five-minute read failed, so neither is waited on again.
	lastErr error
	daily   map[string]bool
	failed  map[string]bool
}

func (st *levelFillStore) dailyDone(symbol string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.daily[symbol]
}

// barsFailed reports a name whose five-minute read failed in a fill that has
// ended: its sessions are left out, not pending.
func (st *levelFillStore) barsFailed(symbol string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.done == nil && st.failed[symbol]
}

func (st *levelFillStore) mark(set *map[string]bool, symbol string, on bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if *set == nil {
		*set = map[string]bool{}
	}
	if on {
		(*set)[symbol] = true
	} else {
		delete(*set, symbol)
	}
}

// state says why days are still pending: the fill goes on, or it stopped.
func (st *levelFillStore) state() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case st.done != nil:
		return "the broker is still sending them; the read goes on after this answer"
	case st.lastErr != nil:
		return "a broker read failed (" + st.lastErr.Error() + "); the next run reads again"
	}
	return ""
}

func levelBarsScope(symbol, month string) string {
	sum := sha256.Sum256([]byte("STK|" + strings.ToUpper(symbol) + "|USD"))
	return "edge/levels/bars/" + hex.EncodeToString(sum[:]) + "/" + month
}

// handleEdgeLevels replays the level rule over the sessions asked for, on the
// bars Canary keeps, and says how many days it is still waiting for.
func (s *Server) handleEdgeLevels(ctx context.Context, req *rpc.Request) (*rpc.EdgeLevelsResult, error) {
	var params rpc.EdgeLevelsParams
	if err := decodeFor(api.EdgeLevels, req.Params, &params); err != nil {
		return nil, err
	}
	params, err := rpc.NormalizeEdgeLevelsParams(params)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	result := &rpc.EdgeLevelsResult{SchemaVersion: rpc.EdgeLevelsSchemaVersion, State: rpc.EdgeStateCurrent, NotExecution: true, Method: edgecore.LevelMethod(),
		Looks: []rpc.EdgeLevelsLook{}}
	stateOnly := func(state, reason string) *rpc.EdgeLevelsResult {
		result.State, result.Reason = state, reason
		return result
	}
	statements, scope, none, err := s.edgeReplayStatements(ctx)
	if err != nil {
		return nil, err
	}
	if none != nil {
		return stateOnly(none.state, none.reason), nil
	}
	now := s.edgeNow()
	sessions := edgecore.LevelSessions(params, now)
	history := &levelDailyHistory{server: s, now: now}
	sample, excluded := edgecore.LevelReplaySample(statements, sessions, levelIsIndex)
	recorded := false
	if params.EverySession {
		result.EverySession, result.Method.Sample = true, edgecore.LevelSampleEverySession
		var ok bool
		if sample, recorded, ok = s.levelEverySessionSample(ctx, params, statements, sessions, history); !ok {
			return stateOnly(rpc.EdgeStateBackfilling, "index_history_pending"), nil
		}
		excluded = map[string]int{}
	}
	common := maps.Clone(excluded)
	if len(sample) == 0 {
		return stateOnly(rpc.EdgeStateInsufficient, "no_call_held_in_the_sessions"), nil
	}

	bySymbol := map[string][]edgecore.LevelStockDay{}
	for _, d := range sample {
		bySymbol[d.Symbol] = append(bySymbol[d.Symbol], d)
	}
	symbols := slices.Sorted(maps.Keys(bySymbol))
	history.requested = replayHistoryRange(nil, edgecore.ParseDay(sample[0].Session.Date), now)
	dailyRead := func(symbol string) (*replayRead, bool) {
		days := bySymbol[symbol]
		return history.span(ctx, symbol, days[0].Session.Date, days[len(days)-1].Session.Date)
	}
	var dailyMissing []*replayRead
	for _, symbol := range symbols {
		if read, ok := dailyRead(symbol); !ok {
			dailyMissing = append(dailyMissing, read)
		}
	}

	// The five-minute bars: what Canary keeps, and the fill for the rest.
	need := map[string][]edgecore.LevelSession{}
	for _, d := range sample {
		need[d.Symbol] = append(need[d.Symbol], d.Session)
		need[levelIndexSymbol] = append(need[levelIndexSymbol], d.Session)
	}
	missing := s.levelMissing(ctx, need)
	if len(missing) > 0 || len(dailyMissing) > 0 {
		s.awaitLevelFill(ctx, dailyMissing, missing)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	daily, dailyPending := map[string][]edgecore.UnderlyingBar{}, map[string]bool{}
	for _, symbol := range symbols {
		read, ok := dailyRead(symbol)
		daily[symbol] = read.merged
		dailyPending[symbol] = !ok && !s.edge.levelFill.dailyDone(symbol)
	}
	held := s.levelRetained(ctx, need)
	result.PendingReason = s.edge.levelFill.state()

	in := edgecore.LevelReplayInput{Index: levelIndexBars(held, need[levelIndexSymbol])}
	if !params.EverySession {
		// The calls he held, their recorded prices and his own trades: the
		// replay in money. An every-session run has no held calls to price.
		first, last := edgecore.ParseDay(sample[0].Session.Prior), edgecore.ParseDay(sample[len(sample)-1].Session.Date).AddDate(0, 0, 3*levelHorizonSessions)
		book, err := edgecore.NewLevelOptionBook(statements, s.replayChainMarks(ctx, symbols, first, last))
		if err != nil {
			return nil, fmt.Errorf("level option book: %w", err)
		}
		in.Book = book
	}
	days := levelReplayDays{held: held, daily: daily, dailyPending: dailyPending, barsFailed: s.edge.levelFill.barsFailed}
	in.Days, result.Pending = days.of(sample, recorded, in.Index, common)
	for _, minutes := range rpc.EdgeLevelsLookMinutes {
		in.LookMinutes = minutes
		look := edgecore.LevelLook(in, common)
		for _, d := range look.Days {
			if result.From == "" || d.Session < result.From {
				result.From = d.Session
			}
			result.To = max(result.To, d.Session)
		}
		result.Looks = append(result.Looks, look)
	}
	result.Incomplete = result.Pending > 0
	if !result.Incomplete {
		result.PendingReason = ""
	}
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return stateOnly(rpc.EdgeStateUnavailable, "account_scope_changed"), nil
	}
	if err := rpc.ValidateEdgeLevelsResult(*result); err != nil {
		return nil, fmt.Errorf("invalid Edge level replay: %w", err)
	}
	return result, nil
}

// levelIsIndex reports an underlying Canary quotes as an index.
func levelIsIndex(symbol string) bool {
	_, ok := rpc.IndexUnderlyingContract(symbol)
	return ok
}

// levelDailyHistory reads daily history the exit replay retains, without the
// broker, over the range last requested.
type levelDailyHistory struct {
	server    *Server
	now       time.Time
	requested string
}

// span returns the retained daily bars of a symbol around the sessions given,
// and whether they cover them; a name they do not cover is read in the
// background fill.
func (h *levelDailyHistory) span(ctx context.Context, symbol, firstSession, lastSession string) (*replayRead, bool) {
	first := edgecore.ParseDay(firstSession).AddDate(0, 0, -levelDailyLeadDays)
	last := edgecore.ParseDay(lastSession).AddDate(0, 0, 10)
	if yesterday := h.now.AddDate(0, 0, -1); last.After(yesterday) {
		last = yesterday
	}
	read := h.server.replayHistoryHeld(ctx, edgecore.ExitReplayUnderlying{Symbol: symbol, Currency: "USD", First: first, Last: last}, h.requested)
	return read, read.note.Reason != "" || edgecore.ExitReplayHistoryCovers(edgecore.RangedBars(read.merged), first, last)
}

// levelEverySessionSample is every name of the whole held sample on every
// session asked for: the calendar's sessions, or, for a range that starts
// before the calendar, the days the index has a daily bar, which recorded
// reports. It reports false while that index history is still pending.
func (s *Server) levelEverySessionSample(ctx context.Context, params rpc.EdgeLevelsParams, statements []flexstmt.Statement, sessions []edgecore.LevelSession, history *levelDailyHistory) (sample []edgecore.LevelStockDay, recorded, ok bool) {
	now := history.now
	held, _ := edgecore.LevelReplaySample(statements, edgecore.LevelSessions(rpc.EdgeLevelsParams{}, now), levelIsIndex)
	names := map[string]bool{}
	for _, d := range held {
		names[d.Symbol] = true
	}
	if to := cmp.Or(params.To, now.Format(time.DateOnly)); edgecore.LevelBeforeCalendar(params.From, now) {
		recorded = true
		history.requested = replayHistoryRange(nil, edgecore.ParseDay(params.From), now)
		read, ok := history.span(ctx, levelIndexSymbol, params.From, to)
		if !ok {
			s.awaitLevelFill(ctx, []*replayRead{read}, nil)
			if read, ok = history.span(ctx, levelIndexSymbol, params.From, to); !ok {
				return nil, true, false
			}
		}
		sessions = edgecore.LevelRecordedSessions(edgecore.RangedBars(read.merged), params.From, to, now)
	}
	return edgecore.LevelEverySession(slices.Sorted(maps.Keys(names)), sessions), recorded, true
}

// awaitLevelFill starts the background fill and waits for it within the
// request's history budget; the fill goes on when the wait ends first.
func (s *Server) awaitLevelFill(ctx context.Context, dailyMissing []*replayRead, missing map[string][]edgecore.LevelSession) {
	wait, cancelWait := context.WithTimeout(ctx, replayHistoryBudget(ctx))
	select {
	case <-s.startLevelFill(ctx, dailyMissing, missing):
	case <-wait.Done():
	}
	cancelWait()
}

// levelIndexBars is the index's held bars by session date.
func levelIndexBars(held map[string]map[string][]edgecore.LevelBar, sessions []edgecore.LevelSession) map[string][]edgecore.LevelBar {
	index := map[string][]edgecore.LevelBar{}
	for _, session := range sessions {
		if bars, ok := held[levelIndexSymbol][session.Date]; ok {
			index[session.Date] = bars
		}
	}
	return index
}

// levelReplayDays is what Canary holds for the sampled days: the five-minute
// bars by symbol and session, the daily bars, and which names it still waits
// for or has failed to read.
type levelReplayDays struct {
	held         map[string]map[string][]edgecore.LevelBar
	daily        map[string][]edgecore.UnderlyingBar
	dailyPending map[string]bool
	barsFailed   func(symbol string) bool
}

// of builds the replay input of every sampled day whose bars are held and
// returns how many days are still pending. A day whose bars the broker does
// not have is counted in excluded.
func (l levelReplayDays) of(sample []edgecore.LevelStockDay, recorded bool, index map[string][]edgecore.LevelBar, excluded map[string]int) (days []edgecore.LevelDayInput, pending int) {
	for _, d := range sample {
		if recorded {
			d.Session = edgecore.LevelRecordedClose(d.Session, index[d.Session.Date])
		}
		bars, ok := l.held[d.Symbol][d.Session.Date]
		if !ok && l.barsFailed(d.Symbol) {
			excluded[edgecore.LevelExcludedNoBars]++
			continue
		}
		if !ok || l.dailyPending[d.Symbol] {
			pending++
			continue
		}
		days = append(days, levelDayInput(d, l.daily[d.Symbol], bars))
	}
	return days, pending
}

// levelDayInput joins a sample day with its daily history and bars.
func levelDayInput(d edgecore.LevelStockDay, daily []edgecore.UnderlyingBar, bars []edgecore.LevelBar) edgecore.LevelDayInput {
	in := edgecore.LevelDayInput{Day: d, Bars: bars}
	idx := slices.IndexFunc(daily, func(b edgecore.UnderlyingBar) bool { return b.Day.Format(time.DateOnly) == d.Session.Date })
	priorIdx := slices.IndexFunc(daily, func(b edgecore.UnderlyingBar) bool { return b.Day.Format(time.DateOnly) == d.Session.Prior })
	if priorIdx >= 0 && daily[priorIdx].High > 0 && daily[priorIdx].Low > 0 {
		p := daily[priorIdx]
		in.Prior = rpc.MarketReadPrior{Date: d.Session.Prior, High: p.High, Low: p.Low, Close: p.Close}
		hist := make([]ibkrlib.HistoricalBar, 0, priorIdx+1)
		for _, b := range daily[:priorIdx+1] {
			hist = append(hist, ibkrlib.HistoricalBar{Time: b.Day, High: b.High, Low: b.Low, Close: b.Close})
		}
		in.ATR14 = dailybars.AverageTrueRange(hist, 14)
	} else {
		in.Unavailable = edgecore.LevelExcludedPriorBar
	}
	if idx < 0 || daily[idx].High <= 0 || daily[idx].Low <= 0 {
		if in.Unavailable == "" {
			in.Unavailable = edgecore.LevelExcludedDayBar
		}
		return in
	}
	in.DayHigh, in.DayLow, in.Close = daily[idx].High, daily[idx].Low, daily[idx].Close
	if h := idx + levelHorizonSessions; h < len(daily) {
		in.Close5, in.Close5Day = daily[h].Close, daily[h].Day.Format(time.DateOnly)
	}
	for _, b := range daily[idx+1 : min(len(daily), idx+1+2*levelHorizonSessions)] {
		in.Next = append(in.Next, edgecore.LevelClose{Day: b.Day.Format(time.DateOnly), Close: b.Close})
	}
	return in
}

// levelLoad reads the month documents of one name.
func (s *Server) levelLoad(ctx context.Context, symbol, month string) (levelBarsDoc, int64) {
	doc := levelBarsDoc{Version: levelBarsDocVer, Symbol: symbol, Month: month, Sessions: map[string]levelBarsSession{}}
	if s.coreStore == nil {
		return doc, 0
	}
	raw, ok, err := s.coreStore.GetStateDocument(ctx, levelBarsScope(symbol, month), stateKindLevelBars)
	if err != nil || !ok {
		return doc, 0
	}
	var saved levelBarsDoc
	if json.Unmarshal(raw.JSON, &saved) != nil || saved.Version != levelBarsDocVer || saved.Symbol != symbol || saved.Month != month || saved.Sessions == nil {
		return doc, raw.Revision
	}
	return saved, raw.Revision
}

// levelRetained returns the kept bars of the needed sessions, by name and
// session; a session read with no bars is present and empty.
func (s *Server) levelRetained(ctx context.Context, need map[string][]edgecore.LevelSession) map[string]map[string][]edgecore.LevelBar {
	out := map[string]map[string][]edgecore.LevelBar{}
	for symbol, sessions := range need {
		docs := map[string]levelBarsDoc{}
		out[symbol] = map[string][]edgecore.LevelBar{}
		for _, session := range sessions {
			month := session.Date[:7]
			doc, ok := docs[month]
			if !ok {
				doc, _ = s.levelLoad(ctx, symbol, month)
				docs[month] = doc
			}
			kept, ok := doc.Sessions[session.Date]
			if !ok {
				continue
			}
			bars := make([]edgecore.LevelBar, 0, len(kept.Bars))
			for _, b := range kept.Bars {
				bars = append(bars, edgecore.LevelBar{Start: b.T, Open: b.O, High: b.H, Low: b.L, Close: b.C})
			}
			out[symbol][session.Date] = bars
		}
	}
	return out
}

// levelMissing lists, by name, the needed sessions Canary does not keep.
func (s *Server) levelMissing(ctx context.Context, need map[string][]edgecore.LevelSession) map[string][]edgecore.LevelSession {
	held := s.levelRetained(ctx, need)
	out := map[string][]edgecore.LevelSession{}
	for symbol, sessions := range need {
		seen := map[string]bool{}
		for _, session := range sessions {
			if _, ok := held[symbol][session.Date]; ok || seen[session.Date] {
				continue
			}
			seen[session.Date] = true
			out[symbol] = append(out[symbol], session)
		}
		slices.SortFunc(out[symbol], func(a, b edgecore.LevelSession) int { return strings.Compare(a.Date, b.Date) })
		if len(out[symbol]) == 0 {
			delete(out, symbol)
		}
	}
	return out
}

// startLevelFill starts the background read of the missing daily histories
// and sessions, or returns the one in flight. It reads one name at a time,
// the daily history first, then windows of at most seven calendar days of
// five-minute bars, and keeps each as it lands. A name whose read fails is
// logged and passed over; the gateway going away ends the fill, and the next
// run starts again from what is kept. The daemon's stop ends it too, and then
// none starts.
func (s *Server) startLevelFill(ctx context.Context, daily []*replayRead, missing map[string][]edgecore.LevelSession) <-chan struct{} {
	st := &s.edge.levelFill
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.done != nil {
		return st.done
	}
	done := make(chan struct{})
	st.done, st.lastErr = done, nil
	if !s.background.start(ctx, func(ctx context.Context) {
		var err error
		defer func() {
			st.mu.Lock()
			st.done, st.lastErr = nil, err
			st.mu.Unlock()
			close(done)
		}()
		fillCtx, cancel := context.WithTimeout(ctx, levelFillWindow)
		defer cancel()
		note := func(what, symbol string, e error) {
			if err == nil {
				err = e
			}
			if ctx.Err() == nil { // else the daemon is stopping: the read was ended, not failed
				s.levelFillStopped(what, symbol, e)
			}
		}
		for _, read := range daily {
			if fillCtx.Err() != nil || s.brokerReads() == nil {
				note("daily bars", read.underlying.Symbol, fmt.Errorf("gateway unavailable"))
				return
			}
			if e := s.levelFillDaily(fillCtx, read); e != nil {
				note("daily bars", read.underlying.Symbol, e)
			}
			st.mark(&st.daily, read.underlying.Symbol, true)
		}
		for _, symbol := range slices.Sorted(maps.Keys(missing)) {
			if fillCtx.Err() != nil || s.setupSource() == nil {
				note("five-minute bars", symbol, fmt.Errorf("gateway unavailable"))
				return
			}
			e := s.levelFillSymbol(fillCtx, symbol, missing[symbol])
			if fillCtx.Err() != nil {
				// The fill's own window ran out mid-name: the name did not
				// fail, and the next run reads on from what is kept.
				note("five-minute bars", symbol, fmt.Errorf("the fill's %s window ran out", levelFillWindow))
				return
			}
			if e != nil {
				note("five-minute bars", symbol, e)
			}
			st.mark(&st.failed, symbol, e != nil)
		}
	}) {
		st.done = nil
		close(done)
	}
	return done
}

func (s *Server) levelFillStopped(what, symbol string, err error) {
	if s.logger != nil {
		s.logger.Warnf("edge levels: reading %s of %s failed: %v; the next run reads again", what, strings.ToUpper(symbol), err)
	}
}

// levelFillDaily reads a name's daily history through the broker seam and
// keeps it in the exit replay's retained history, merged with what that
// holds.
func (s *Server) levelFillDaily(ctx context.Context, read *replayRead) error {
	a := s.brokerReads()
	if a == nil {
		return fmt.Errorf("gateway unavailable")
	}
	now := s.edgeNow()
	contract, _, _, err := normaliseStockQuoteContract(read.contract)
	if err != nil {
		return err
	}
	days, interval, err := charthistory.Window(read.params.Range, now)
	if err != nil {
		return err
	}
	binding, ok := a.Capture()
	if !ok {
		return fmt.Errorf("gateway unavailable")
	}
	series, err := a.ChartBars(ctx, brokerIBKR.Instrument(contract), days, interval, levelReadTimeout)
	if err != nil {
		return err
	}
	if !a.Current(binding) {
		return fmt.Errorf("broker session changed during the history read")
	}
	read.sources = append(slices.Clone(read.sources), levelDailySource(series, now))
	s.saveReplayHistory(ctx, read.contract, read.retained, read.revision, mergeReplaySources(read.sources), read.sources)
	return nil
}

// levelDailySource is a daily read as a retained-history source, each bar
// labelled with its session date; a bar without a sane range is dropped.
func levelDailySource(series broker.BarSeries, asOf time.Time) replaySource {
	src := replaySource{asOf: asOf, bars: map[string]edgecore.UnderlyingBar{}}
	for _, b := range series.Bars {
		if b.Time.IsZero() || !charthistory.ValidRange(b.Open, b.High, b.Low, b.Close) {
			continue
		}
		y, m, d := b.Time.UTC().Date()
		day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		src.bars[day.Format(time.DateOnly)] = edgecore.UnderlyingBar{Day: day, Close: b.Close, High: b.High, Low: b.Low}
	}
	return src
}

func (s *Server) levelFillSymbol(ctx context.Context, symbol string, sessions []edgecore.LevelSession) error {
	c := s.setupSource()
	if c == nil {
		return fmt.Errorf("gateway unavailable")
	}
	binding, ok := c.Capture()
	if !ok {
		return fmt.Errorf("gateway unavailable")
	}
	requested, _, _, err := normaliseStockQuoteContract(rpc.ContractParams{Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"})
	if err != nil {
		return err
	}
	contract, err := s.resolveSetupContract(ctx, c, binding, brokerIBKR.Instrument(requested))
	if err != nil {
		return fmt.Errorf("contract resolution: %w", err)
	}
	for len(sessions) > 0 {
		window := []edgecore.LevelSession{sessions[0]}
		for _, next := range sessions[1:] {
			if next.Close.Sub(window[0].Open) > 7*24*time.Hour-time.Minute {
				break
			}
			window = append(window, next)
		}
		sessions = sessions[len(window):]
		if err := ctx.Err(); err != nil {
			return err
		}
		bars, err := c.SessionBars(ctx, contract, window[0].Open, window[len(window)-1].Close, levelReadTimeout)
		if err != nil {
			return err
		}
		if !c.Current(binding) {
			return fmt.Errorf("broker session changed")
		}
		readAt := s.edgeNow()
		byMonth := map[string]map[string]levelBarsSession{}
		for _, session := range window {
			kept := levelBarsSession{ReadAt: readAt, Bars: []levelBarRow{}}
			for _, b := range bars {
				if !b.Time.Before(session.Open) && b.Time.Before(session.Close) {
					kept.Bars = append(kept.Bars, levelBarRow{T: b.Time.UTC(), O: b.Open, H: b.High, L: b.Low, C: b.Close})
				}
			}
			month := session.Date[:7]
			if byMonth[month] == nil {
				byMonth[month] = map[string]levelBarsSession{}
			}
			byMonth[month][session.Date] = kept
		}
		for month, kept := range byMonth {
			if err := s.levelSave(ctx, symbol, month, kept); err != nil {
				return err
			}
		}
	}
	return nil
}

// levelSave merges sessions into a month document.
func (s *Server) levelSave(ctx context.Context, symbol, month string, sessions map[string]levelBarsSession) error {
	if s.coreStore == nil {
		return nil
	}
	for range 3 {
		doc, revision := s.levelLoad(ctx, symbol, month)
		maps.Copy(doc.Sessions, sessions)
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		if _, err = s.coreStore.SaveStateDocument(ctx, s.edgeNow(), corestore.StateDocumentCAS{ScopeKey: levelBarsScope(symbol, month), Kind: stateKindLevelBars, ExpectedRevision: revision, JSON: raw}); err == nil {
			return nil
		}
	}
	return fmt.Errorf("keeping the bars of %s %s failed", strings.ToUpper(symbol), month)
}
