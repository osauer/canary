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
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/daemon/strategymonth"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Decision-grade daily history (internal-docs/design/mandate-risk-budget.md).
// The chart store serves what it has and labels gaps; the mandate's verdict
// must instead refuse to judge on a missing or stale series, so it keeps its
// own documents with the source time of every read. Reads go through the
// same broker fetch helper as the charts, on the background pacing lane,
// within the sixty-per-ten-minutes historical budget: at most one successful
// refresh per series per broker session, only when the series lacks the
// last completed session.

const (
	stateKindMandateHistory = "mandate_history"
	mandateHistoryDocVer    = 1
	// mandateHistoryKeep bounds the closes a series holds; mandate.Closes
	// are needed after alignment across calendars.
	mandateHistoryKeep = 320
	// mandateHistoryFetchDays is the calendar span one read asks for: about
	// 275 sessions, so a mixed US and European book still shares 253 dates.
	mandateHistoryFetchDays = 400
	// mandateHistoryRefreshTick is how often the worker looks for due series;
	// mandateHistoryRefreshWindow bounds one read behind the pacing queue.
	mandateHistoryRefreshTick   = time.Minute
	mandateHistoryRefreshWindow = 4 * time.Minute
	// mandateHistoryRetryAfter spaces failed attempts within a session, and
	// mandateHistoryAttemptsPerSession bounds them.
	mandateHistoryRetryAfter         = 15 * time.Minute
	mandateHistoryAttemptsPerSession = 3
	// stateKindMandateHistoryRefusals keeps the series IBKR refused for want
	// of a market data permission, so a reconnect or restart does not ask
	// again inside the session the refusal answered.
	stateKindMandateHistoryRefusals = "mandate_history_refusals"
)

// mandateHistoryRefusal is IBKR's refusal of a series for want of a market
// data permission: final for the completed session it answered (Session, on
// Market's calendar), asked again once at the next one so an added
// subscription is picked up without a restart.
type mandateHistoryRefusal struct {
	At      time.Time        `json:"at"`
	Error   string           `json:"error"`
	Session string           `json:"session"`
	Market  marketcal.Market `json:"market,omitempty"`
}

// mandateHistorySeries is one persisted series.
type mandateHistorySeries struct {
	Version  int                `json:"version"`
	Key      string             `json:"key"`
	Contract rpc.ContractParams `json:"contract"`
	Dates    []string           `json:"dates"`
	Closes   []float64          `json:"closes"`
	// FetchedAt is the source time of the last successful broker read and
	// Source the broker's basis label.
	FetchedAt time.Time `json:"fetched_at"`
	Source    string    `json:"source,omitempty"`
	// Market is the calendar the series is judged fresh on, when the need
	// named one (the core's listing exchange); empty is the US calendar.
	Market marketcal.Market `json:"market,omitempty"`
}

// mandateHistoryNeed is one series the book needs: its key, the contract
// the broker is asked for and, for the core's series, the calendar of its
// listing exchange.
type mandateHistoryNeed struct {
	Key       string
	Contract  rpc.ContractParams
	Market    marketcal.Market
	Ambiguous bool
}

type mandateHistoryAttempt struct {
	completedSession string
	market           marketcal.Market
	at               time.Time
	session          broker.SessionBinding
	attempts         int
	succeeded        bool
}

// mandateHistoryFailure is a series' last failed read, kept until a read
// succeeds, so a hold can name the broker's answer.
type mandateHistoryFailure struct {
	at  time.Time
	err string
}

// mandateHistoryStore caches the series in memory, loading each from SQLite
// on first use and writing through on every successful read.
type mandateHistoryStore struct {
	mu        sync.Mutex
	series    map[string]*mandateHistorySeries
	revisions map[string]int64
	loaded    map[string]bool
	attempts  map[string]mandateHistoryAttempt
	failures  map[string]mandateHistoryFailure
	// refusals mirrors stateKindMandateHistoryRefusals, loaded on first use.
	refusals        map[string]mandateHistoryRefusal
	refusalsLoaded  bool
	refusalsVersion int64
	// requested holds series an order asked for that the book does not
	// need (a name or currency not held yet), read on the same background
	// lane and budget until they are fresh or mandateHistoryRequestKeep
	// passes.
	requested map[string]mandateHistoryRequest
}

// mandateHistoryRequest is one series an order asked for, and when.
type mandateHistoryRequest struct {
	need mandateHistoryNeed
	at   time.Time
}

// mandateHistoryRequestKeep bounds how long an order's request for a
// series stands.
const mandateHistoryRequestKeep = 24 * time.Hour

// request asks the background lane for series the book does not need yet: the
// order that needed them was refused unmeasured, and a retry once they are
// fresh is measured.
func (st *mandateHistoryStore) request(now time.Time, needs ...mandateHistoryNeed) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.requested == nil {
		st.requested = map[string]mandateHistoryRequest{}
	}
	for _, need := range needs {
		need = bindMandateHistoryNeed(need)
		if _, ok := st.requested[need.Key]; !ok {
			st.requested[need.Key] = mandateHistoryRequest{need: need, at: now}
		}
	}
}

// requests lists the standing requests, dropping the ones older than
// mandateHistoryRequestKeep.
func (st *mandateHistoryStore) requests(now time.Time) []mandateHistoryNeed {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []mandateHistoryNeed
	for key, req := range st.requested {
		if now.Sub(req.at) > mandateHistoryRequestKeep {
			delete(st.requested, key)
			continue
		}
		out = append(out, req.need)
	}
	slices.SortFunc(out, func(a, b mandateHistoryNeed) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// closeAccess is what the store of daily closes works with and the daemon may
// replace while it runs: the database, nil without one, and the log.
type closeAccess struct {
	core         *corestore.Store
	warnf, infof func(format string, args ...any)
}

func (s *Server) closeAccess() closeAccess {
	return closeAccess{core: s.coreStore, warnf: s.warnf, infof: s.infof}
}

// mandateHistorySeries is the kept series under key.
func (s *Server) mandateHistorySeries(ctx context.Context, key string) *mandateHistorySeries {
	return s.engines.mandateHistory.kept(ctx, s.closeAccess(), key)
}

// mandateHistoryForNeed is the kept series that proves to be need's.
func (s *Server) mandateHistoryForNeed(ctx context.Context, need mandateHistoryNeed) *mandateHistorySeries {
	return s.engines.mandateHistory.forNeed(ctx, s.closeAccess(), need)
}

// saveMandateSeries keeps one series.
func (s *Server) saveMandateSeries(ctx context.Context, series *mandateHistorySeries) error {
	return s.engines.mandateHistory.save(ctx, s.closeAccess(), series)
}

// mandateHistoryNeedsWithRequests is what one background pass reads: the
// book's needs, then the standing requests the book does not already need.
func (s *Server) mandateHistoryNeedsWithRequests(ctx context.Context, pos *rpc.PositionsResult, base string, now time.Time) []mandateHistoryNeed {
	needs := mandateHistoryNeeds(pos, base, s.registerFundLines(ctx))
	for _, req := range s.engines.mandateHistory.requests(now) {
		if !slices.ContainsFunc(needs, func(n mandateHistoryNeed) bool {
			return bindMandateHistoryNeed(n).Key == bindMandateHistoryNeed(req).Key
		}) {
			needs = append(needs, req)
		}
	}
	return needs
}

func mandateHistoryScope(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "mandate/history/" + hex.EncodeToString(sum[:])
}

// mandateHistoryNeeds lists the series a positions read needs: every held
// stock and ETF (a line on mandate.ReturnsProxies reads its proxy's, the
// index, also when lines names its ISIN by leg ID), the underlying of every
// held option, the index proxy and the base currency's pair against every
// other held currency.
func mandateHistoryNeeds(pos *rpc.PositionsResult, base string, lines map[string]string) []mandateHistoryNeed {
	base = normCcy(base)
	needs := map[string]mandateHistoryNeed{}
	add := func(need mandateHistoryNeed) {
		if existing, ok := needs[need.Key]; ok {
			if existing.Ambiguous || mandateHistoryContractsConflict(existing.Contract, need.Contract) {
				existing.Ambiguous = true
				needs[need.Key] = existing
				return
			}
			if existing.Contract.ConID > 0 {
				return
			}
			if need.Contract.PrimaryExch == "" {
				need.Contract.PrimaryExch = existing.Contract.PrimaryExch
			}
		}
		needs[need.Key] = need
	}
	add(mandateIndexHistoryNeed())
	currencies := map[string]bool{}
	if pos != nil {
		for _, row := range pos.Stocks {
			if !rpc.PositionQuotesAsStock(row) || holdings.HasWarning(row.WarningDetails, bookdelta.ZeroValueStockCode) {
				continue
			}
			sym := normSym(row.Symbol)
			currencies[normCcy(row.Currency)] = true
			if mandate.ReturnsSeriesFor(sym, row.Currency, lines[mandatebook.LegID(row)]) != sym {
				continue // moved by its proxy's returns (mandate.ReturnsProxies), which the book always reads
			}
			add(mandateHistoryNeed{Key: "u:" + sym, Contract: rpc.ContractParams{ConID: row.ConID, Symbol: sym, SecType: "STK", Currency: normCcy(row.Currency), Exchange: "SMART", PrimaryExch: strings.ToUpper(strings.TrimSpace(row.PrimaryExch))}})
		}
		for _, row := range pos.Options {
			sym := normSym(row.Symbol)
			add(mandateHistoryNeed{Key: "u:" + sym, Contract: mandateOptionUnderlyingContract(sym, normCcy(row.Currency))})
			currencies[normCcy(row.Currency)] = true
		}
	}
	for ccy := range currencies {
		if ccy == "" || ccy == base || base == "" {
			continue
		}
		add(mandateFXNeed(base, ccy))
	}
	out := make([]mandateHistoryNeed, 0, len(needs))
	for _, need := range needs {
		out = append(out, need)
	}
	slices.SortFunc(out, func(a, b mandateHistoryNeed) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// mandateFXNeed is the rate series a book in base reads for a line in ccy.
// mandateSeriesInput turns its closes into base units per unit of ccy.
func mandateFXNeed(base, ccy string) mandateHistoryNeed {
	return mandateHistoryNeed{Key: "fx:" + ccy, Contract: fxHistoryContract(base, ccy)}
}

// fxHistoryContract is the pair symbol.currency as the broker lists it. A
// pair exists one way round only (EUR.USD, never USD.EUR), in the order of
// the majors canonicalOrderFXContract keeps for order pricing; asked the
// other way the broker has no such contract and the series stays missing
// for good. So a pair of two majors comes back in the listed order,
// whichever way it was asked. A pair outside those majors comes back as
// asked, as every pair did before: for it nothing here knows the listed
// order. Whoever reads the closes checks which way the pair runs
// (fxSeriesQuotedIn).
func fxHistoryContract(symbol, currency string) rpc.ContractParams {
	symbol, currency = normCcy(symbol), normCcy(currency)
	if listed, _, err := canonicalOrderFXContract(symbol, currency); err == nil {
		symbol, currency = listed.Symbol, listed.Currency
	}
	// The venue is left out, as it always was: a kept series is found again
	// by this identity (bindMandateHistoryNeed).
	return rpc.ContractParams{Symbol: symbol, SecType: "CASH", Currency: currency, Exchange: "IDEALPRO"}
}

// fxSeriesQuotedIn reports whether a kept rate series is quoted in ccy: its
// closes are units of ccy per unit of the pair's other currency. A series
// kept without its contract is one from before the pair order was fixed,
// when every pair was asked for quoted in the converted currency.
func fxSeriesQuotedIn(series *mandateHistorySeries, ccy string) bool {
	return normCcy(series.Contract.Symbol) != normCcy(ccy)
}

// mandateOptionUnderlyingContract is the contract an option's underlying
// history is read for: a cash index (rpc.IndexUnderlyingContract: SPX, NDX,
// RUT, VIX) as the index, with the identity the replay and the market tape
// read it by; every other underlying as a stock. The broker lists no stock
// named VIX, so a stock read leaves the series missing and the verdict
// unknown.
func mandateOptionUnderlyingContract(sym, ccy string) rpc.ContractParams {
	if index, ok := rpc.IndexUnderlyingContract(sym); ok {
		index.PrimaryExch = ""
		return index
	}
	return rpc.ContractParams{Symbol: sym, SecType: "STK", Currency: ccy, Exchange: "SMART"}
}

// kept is the series under key, read from daemon.db on first use.
func (st *mandateHistoryStore) kept(ctx context.Context, a closeAccess, key string) *mandateHistorySeries {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.series == nil {
		st.series, st.revisions, st.loaded, st.attempts = map[string]*mandateHistorySeries{}, map[string]int64{}, map[string]bool{}, map[string]mandateHistoryAttempt{}
	}
	if !st.loaded[key] {
		st.loaded[key] = true
		if a.core != nil {
			doc, ok, err := a.core.GetStateDocument(ctx, mandateHistoryScope(key), stateKindMandateHistory)
			if err == nil && ok {
				var saved mandateHistorySeries
				if json.Unmarshal(doc.JSON, &saved) == nil && saved.Version == mandateHistoryDocVer && saved.Key == key && validMandateSeries(saved) == nil {
					st.series[key] = completedMandateSeries(&saved)
					st.revisions[key] = doc.Revision
				}
			}
		}
	}
	return st.series[key]
}

// completedMandateSeries also sanitizes documents retained by older builds:
// a bar dated after the last session settled at fetch time is not a close.
// Keep the original persisted observation until the normal refresh replaces it.
func completedMandateSeries(series *mandateHistorySeries) *mandateHistorySeries {
	last, _, covered := mandateSettledSessionsIn(series.FetchedAt, mandateSeriesMarket(series))
	if !covered {
		return nil
	}
	n := len(series.Dates)
	for n > 0 && series.Dates[n-1] > last {
		n--
	}
	if n == 0 {
		return nil
	}
	if n == len(series.Dates) {
		return series
	}
	out := *series
	out.Dates, out.Closes = slices.Clone(series.Dates[:n]), slices.Clone(series.Closes[:n])
	return &out
}

func validMandateSeries(s mandateHistorySeries) error {
	if len(s.Dates) == 0 || len(s.Dates) != len(s.Closes) || len(s.Dates) > mandateHistoryKeep || s.FetchedAt.IsZero() {
		return errors.New("series shape or clock invalid")
	}
	for i := range s.Dates {
		if _, err := time.Parse(time.DateOnly, s.Dates[i]); err != nil || !markettape.IsFinitePrice(s.Closes[i]) || i > 0 && s.Dates[i] <= s.Dates[i-1] {
			return errors.New("series dates or closes invalid")
		}
	}
	return nil
}

// save writes one series through to SQLite and the cache. A failed write keeps
// the fresh series in memory for this process and says so.
func (st *mandateHistoryStore) save(ctx context.Context, a closeAccess, series *mandateHistorySeries) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.series == nil {
		st.series, st.revisions, st.loaded, st.attempts = map[string]*mandateHistorySeries{}, map[string]int64{}, map[string]bool{}, map[string]mandateHistoryAttempt{}
	}
	st.series[series.Key] = series
	st.loaded[series.Key] = true
	if a.core == nil {
		return nil
	}
	raw, err := json.Marshal(series)
	if err != nil {
		return err
	}
	saved, err := a.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: mandateHistoryScope(series.Key), Kind: stateKindMandateHistory, ExpectedRevision: st.revisions[series.Key], JSON: raw})
	if err != nil {
		var conflict *corestore.RevisionConflictError
		if errors.As(err, &conflict) && conflict.Exists {
			st.revisions[series.Key] = conflict.Actual
		}
		return err
	}
	st.revisions[series.Key] = saved.Revision
	return nil
}

// mandateLastSessionsIn returns the dates of the last completed session of
// a market and the one before it.
func mandateLastSessionsIn(now time.Time, market marketcal.Market) (last, previous string, ok bool) {
	session, _, found := marketcal.LastCompletedSession(now, market)
	if !found {
		return "", "", false
	}
	before, _, foundBefore := marketcal.LastCompletedSession(session.Close.Add(-time.Minute), market)
	if !foundBefore {
		return session.Date, "", false
	}
	return session.Date, before.Date, true
}

// mandateSettledSessionsIn is mandateLastSessionsIn for a broker read: a
// session's daily bar is its close only once strategymonth.DecisionAfter has passed
// since the scheduled close. Until then the closing auction may still run
// and the bar carries the last continuous print, which the next read
// replaces. The store therefore neither asks for a session's bar nor keeps
// one before that, so a decision is never frozen on a close that changes
// (once the core's London line read 40 seconds after the close at
// 155.62, final 155.64, and the month held with core_target_drift).
func mandateSettledSessionsIn(at time.Time, market marketcal.Market) (last, previous string, ok bool) {
	return mandateLastSessionsIn(at.Add(-strategymonth.DecisionAfter), market)
}

// mandateSeriesMarket is the calendar a series' freshness is judged on:
// the one its read named (the core sleeve's own series, core_target.go, on
// its listing exchange's), else the US one every series the book reads is
// judged on.
func mandateSeriesMarket(series *mandateHistorySeries) marketcal.Market {
	if series != nil && series.Market != "" {
		return series.Market
	}
	return marketcal.MarketUSEquity
}

// mandateSeriesStale reports whether a series lags more than one completed
// session, so the evening after a close is current until the refresh
// lands and the next morning is not. For the book the US calendar stands
// in for every venue (a European daily bar dates its own session, one
// holiday apart at most); the core's series is judged on its listing
// exchange's.
func mandateSeriesStale(series *mandateHistorySeries, now time.Time) bool {
	if series == nil || len(series.Dates) == 0 {
		return true
	}
	last, previous, ok := mandateLastSessionsIn(now, mandateSeriesMarket(series))
	if !ok {
		return true
	}
	newest := series.Dates[len(series.Dates)-1]
	return newest < previous && newest != last
}

// mandateSeriesDue reports whether the series lacks the last session whose
// close has settled (mandateSettledSessionsIn), so a refresh is worth a
// broker read.
func mandateSeriesDue(series *mandateHistorySeries, now time.Time) bool {
	if series == nil || len(series.Dates) == 0 {
		return true
	}
	last, _, ok := mandateSettledSessionsIn(now, mandateSeriesMarket(series))
	return ok && series.Dates[len(series.Dates)-1] < last
}

// mandateSeriesInput converts a persisted series to the evaluator's: an FX
// series reads as base units per unit of the other currency. A pair quoted
// in that currency (EUR.USD for a EUR book's dollars) is inverted; one
// quoted in base (EUR.USD for a USD book's euros) already reads that way.
func mandateSeriesInput(series *mandateHistorySeries, now time.Time) mandate.Series {
	out := mandate.Series{Key: series.Key, Dates: slices.Clone(series.Dates), Closes: slices.Clone(series.Closes), AsOf: series.FetchedAt, Stale: mandateSeriesStale(series, now)}
	if ccy, ok := strings.CutPrefix(mandateHistoryLogicalKey(series.Key), "fx:"); ok && fxSeriesQuotedIn(series, ccy) {
		for i, c := range out.Closes {
			out.Closes[i] = 1 / c
		}
	}
	return out
}

func (s *Server) startMandateHistoryRefresh(ctx context.Context) {
	s.marketCaches.marketData.loopWG.Go(func() {
		ticker := time.NewTicker(mandateHistoryRefreshTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			s.refreshMandateHistoryOnce(ctx)
			s.refreshMandateVerdict(ctx)
			s.refreshStrategies(ctx)
		}
	})
}

// refreshMandateHistoryOnce reads every due series once, in key order, on
// the background lane. Nothing runs while the constitution carries no
// [mandate] table, so an inactive mandate costs no broker read.
func (s *Server) refreshMandateHistoryOnce(ctx context.Context) {
	if s.policies.riskPolicies == nil || !s.policies.riskPolicies.snapshot().policy.MandateActive() {
		return
	}
	c := s.brokerReads()
	if c == nil {
		return
	}
	pos, err := s.mandatePositions(ctx)
	if err != nil || pos == nil {
		return
	}
	base := ""
	if pos.Portfolio != nil {
		base = pos.Portfolio.BaseCurrency
	}
	// The core's contract first, from IBKR's record for its ISIN, so the
	// book's needs know its line and the core's read names the listing as
	// IBKR does (core_resolve.go).
	coreLine := s.coreResolve(ctx, s.policies.riskPolicies.snapshot().policy)
	needs := s.mandateHistoryNeedsWithRequests(ctx, pos, base, s.nowUTC())
	if coreLine != nil {
		needs = append(needs, coreSeriesNeed(coreLine))
	}
	for _, need := range needs {
		if ctx.Err() != nil {
			return
		}
		s.refreshMandateSeries(ctx, c, need)
	}
}

// mandateHistorySession is the broker session a read runs on: an attempt counts
// against the session it was made in.
type mandateHistorySession interface {
	Capture() (broker.SessionBinding, bool)
	Current(broker.SessionBinding) bool
}

// refreshMandateSeries reads one series when it is due and the session
// budget allows: one complete read per completed market session, failed attempts
// retried after mandateHistoryRetryAfter up to mandateHistoryAttemptsPerSession.
func (s *Server) refreshMandateSeries(ctx context.Context, c mandateHistorySession, need mandateHistoryNeed) {
	if need.Ambiguous {
		return
	}
	need = bindMandateHistoryNeed(need)
	now := s.nowUTC()
	st := &s.engines.mandateHistory
	completed, due := st.begin(ctx, s.closeAccess(), c, need, now)
	if !due || !s.readMandateSeries(ctx, need, now) {
		return
	}
	st.finish(ctx, s.closeAccess(), need, completed)
}

// begin records an attempt to read need, which bindMandateHistoryNeed has
// bound, and returns the session it is for; due is false when the kept series
// is current, the broker refused this session, or the session budget is spent.
func (st *mandateHistoryStore) begin(ctx context.Context, a closeAccess, c mandateHistorySession, need mandateHistoryNeed, now time.Time) (completed string, due bool) {
	series := st.forNeed(ctx, a, need)
	if !mandateSeriesDue(series, now) {
		return "", false
	}
	session, ok := c.Capture()
	if !ok {
		return "", false
	}
	market := need.Market
	if market == "" {
		market = marketcal.MarketUSEquity
	}
	completed, _, covered := mandateSettledSessionsIn(now, market)
	if !covered {
		return "", false
	}
	if r, ok := st.refusal(ctx, a, need.Key); ok && r.Market == market && completed <= r.Session {
		return "", false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	attempt, seen := st.attempts[need.Key]
	sameSession := seen && c.Current(attempt.session) && attempt.session == session && attempt.market == market && completed <= attempt.completedSession
	if sameSession && (attempt.succeeded || attempt.attempts >= mandateHistoryAttemptsPerSession || now.Before(attempt.at.Add(mandateHistoryRetryAfter))) {
		return "", false
	}
	if !sameSession {
		attempt = mandateHistoryAttempt{session: session, market: market, completedSession: completed}
	}
	attempt.at, attempt.attempts = now, attempt.attempts+1
	st.attempts[need.Key] = attempt
	return completed, true
}

// finish closes the attempt begin recorded: it succeeded when the kept series
// now holds the session it was for.
func (st *mandateHistoryStore) finish(ctx context.Context, a closeAccess, need mandateHistoryNeed, completed string) {
	refreshed := st.forNeed(ctx, a, need)
	complete := refreshed != nil && len(refreshed.Dates) > 0 && refreshed.Dates[len(refreshed.Dates)-1] >= completed
	st.mu.Lock()
	defer st.mu.Unlock()
	attempt := st.attempts[need.Key]
	attempt.succeeded = complete
	st.attempts[need.Key] = attempt
}

// readMandateSeries reads one series on the background lane and keeps it.
// A failed read, other than a gateway that is down or a stop, is kept as
// the series' last failure (the broker's answer, for a hold to name) until
// a read succeeds.
func (s *Server) readMandateSeries(ctx context.Context, need mandateHistoryNeed, now time.Time) bool {
	need = bindMandateHistoryNeed(need)
	readCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), mandateHistoryRefreshWindow)
	fresh, err := s.fetchMandateSeries(readCtx, need, now)
	cancel()
	st := &s.engines.mandateHistory
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			st.fail(ctx, s.closeAccess(), need, now, err)
		}
		return false
	}
	if err := s.saveMandateSeries(ctx, fresh); err != nil {
		s.warnf("mandate history %s: read %d closes but the database save failed: %v", need.Key, len(fresh.Closes), err)
	}
	st.served(ctx, s.closeAccess(), need)
	return true
}

// fail keeps the broker's answer to a read of need as its last failure, and a
// refusal for want of a market data permission as final for the session.
func (st *mandateHistoryStore) fail(ctx context.Context, a closeAccess, need mandateHistoryNeed, now time.Time, err error) {
	st.mu.Lock()
	if st.failures == nil {
		st.failures = map[string]mandateHistoryFailure{}
	}
	st.failures[need.Key] = mandateHistoryFailure{at: now, err: briefview.ErrorText(err)}
	st.mu.Unlock()
	if ibkrlib.HistoricalNotEntitled(err) {
		st.refuse(ctx, a, need, now, err)
		return
	}
	a.warnf("mandate history %s: %v; the verdict reads unknown until a read succeeds", need.Key, err)
}

// served clears need's last failure and its refusal after a read succeeded.
func (st *mandateHistoryStore) served(ctx context.Context, a closeAccess, need mandateHistoryNeed) {
	st.mu.Lock()
	delete(st.failures, need.Key)
	st.mu.Unlock()
	if r, ok := st.refusal(ctx, a, need.Key); ok {
		st.setRefusal(ctx, a, need.Key, nil)
		a.infof("mandate history %s: IBKR serves it again; the market data permission refusal of %s is cleared", need.Key, r.At.UTC().Format(time.DateTime))
	}
}

// refuse records a series IBKR refused for want of a market data permission as
// final for the session it answered. The first refusal warns once, with what to
// do; a repeat at a later session is INFO.
func (st *mandateHistoryStore) refuse(ctx context.Context, a closeAccess, need mandateHistoryNeed, now time.Time, err error) {
	market := need.Market
	if market == "" {
		market = marketcal.MarketUSEquity
	}
	completed, _, _ := mandateSettledSessionsIn(now, market)
	_, known := st.refusal(ctx, a, need.Key)
	st.setRefusal(ctx, a, need.Key, &mandateHistoryRefusal{At: now, Error: briefview.ErrorText(err), Session: completed, Market: market})
	if known {
		a.infof("mandate history %s: still no market data permission at IBKR (%v); asked again at the next trading session", need.Key, err)
		return
	}
	a.warnf("mandate history %s: IBKR serves neither live nor delayed bars for it (%v); the verdict reads unknown. Add the exchange's market data subscription at IBKR; Canary asks once each trading session and stops warning", need.Key, err)
}

// refusal returns the standing permission refusal of the series, loading the
// record on first use. Without the SQLite authority it is kept in memory.
func (st *mandateHistoryStore) refusal(ctx context.Context, a closeAccess, key string) (mandateHistoryRefusal, bool) {
	st.loadRefusals(ctx, a)
	st.mu.Lock()
	defer st.mu.Unlock()
	r, ok := st.refusals[key]
	return r, ok
}

func (st *mandateHistoryStore) loadRefusals(ctx context.Context, a closeAccess) {
	st.mu.Lock()
	loaded := st.refusalsLoaded
	st.mu.Unlock()
	if loaded {
		return
	}
	records, revision := map[string]mandateHistoryRefusal{}, int64(0)
	if a.core != nil {
		doc, ok, err := a.core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindMandateHistoryRefusals)
		if err != nil {
			a.warnf("mandate history refusals: %v", err)
			return
		}
		if ok {
			if err := json.Unmarshal(doc.JSON, &records); err != nil {
				a.warnf("mandate history refusals: decode: %v", err)
			}
			revision = doc.Revision
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.refusalsLoaded {
		st.refusals, st.refusalsVersion, st.refusalsLoaded = records, revision, true
	}
}

// setRefusal records r for the series, or clears it when r is nil, and writes
// the record through.
func (st *mandateHistoryStore) setRefusal(ctx context.Context, a closeAccess, key string, r *mandateHistoryRefusal) {
	st.loadRefusals(ctx, a)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.refusals == nil {
		st.refusals = map[string]mandateHistoryRefusal{}
	}
	if r == nil {
		delete(st.refusals, key)
	} else {
		st.refusals[key] = *r
	}
	if a.core == nil {
		return
	}
	raw, err := json.Marshal(st.refusals)
	if err == nil {
		var doc corestore.StateDocument
		doc, err = a.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: stateKindMandateHistoryRefusals, ExpectedRevision: st.refusalsVersion, JSON: raw})
		if err == nil {
			st.refusalsVersion = doc.Revision
		}
	}
	if err != nil {
		a.warnf("mandate history refusals: save: %v", err)
	}
}

// failure is a series' last failed read since its last successful one: the
// broker's answer and when it came.
func (st *mandateHistoryStore) failure(a closeAccess, key string) (string, time.Time) {
	st.mu.Lock()
	f := st.failures[key]
	st.mu.Unlock()
	if f.err == "" {
		if r, ok := st.refusal(context.Background(), a, key); ok {
			return r.Error, r.At
		}
	}
	return f.err, f.at
}

// fetchMandateSeries reads mandateHistoryFetchDays of daily closes through
// the charts' broker fetch helper.
func (s *Server) fetchMandateSeries(ctx context.Context, need mandateHistoryNeed, now time.Time) (*mandateHistorySeries, error) {
	need = bindMandateHistoryNeed(need)
	if need.Ambiguous {
		return nil, errors.New("history identity is ambiguous")
	}
	fetch := s.fetchMarketHistoryDays
	if s.testSeams.marketHistoryFetchForTest != nil {
		fetch = s.testSeams.marketHistoryFetchForTest
	}
	res, err := fetch(ctx, rpc.MarketHistoryParams{Contract: need.Contract, Range: "5Y"}, -mandateHistoryFetchDays, now)
	if err != nil {
		return nil, err
	}
	return mandateSeriesFrom(res, need, now)
}

// mandateSeriesFrom is the broker's answer as the series need keeps: the
// newest mandateHistoryKeep closes of completed sessions. It refuses an answer
// for another contract, another interval, or dates out of order.
func mandateSeriesFrom(res *rpc.MarketHistoryResult, need mandateHistoryNeed, now time.Time) (*mandateHistorySeries, error) {
	if res == nil || len(res.Points) == 0 {
		return nil, errors.New("no daily bars")
	}
	if !mandateHistoryContractMatches(res.Contract, need.Contract) {
		return nil, errors.New("daily history belongs to a different or unproven contract")
	}
	if res.Interval != "1 day" {
		return nil, fmt.Errorf("broker answered with %s bars, not daily", res.Interval)
	}
	series := &mandateHistorySeries{Version: mandateHistoryDocVer, Key: need.Key, Contract: res.Contract, FetchedAt: res.AsOf, Source: res.Source, Market: need.Market}
	for _, p := range res.Points {
		if !markettape.IsFinitePrice(p.Value) || math.IsNaN(p.Value) {
			return nil, fmt.Errorf("invalid close on %s", p.At.UTC().Format(time.DateOnly))
		}
		day := p.At.UTC().Format(time.DateOnly)
		if n := len(series.Dates); n > 0 && day <= series.Dates[n-1] {
			return nil, errors.New("unordered daily bars")
		}
		series.Dates = append(series.Dates, day)
		series.Closes = append(series.Closes, p.Value)
	}
	if len(series.Dates) > mandateHistoryKeep {
		series.Dates = series.Dates[len(series.Dates)-mandateHistoryKeep:]
		series.Closes = series.Closes[len(series.Closes)-mandateHistoryKeep:]
	}
	if err := validMandateSeries(*series); err != nil {
		return nil, err
	}
	if series.FetchedAt.After(now) {
		series.FetchedAt = now
	}
	series = completedMandateSeries(series)
	if series == nil {
		return nil, errors.New("no completed daily bars")
	}
	return series, nil
}

// mandatePositions is the positions read the mandate uses: the full view
// with marks, IV, spot and FX rates, bounded by the method's own deadline.
func (s *Server) mandatePositions(ctx context.Context) (*rpc.PositionsResult, error) {
	readCtx, cancel := requestCtx(ctx, rpc.MethodPositionsList)
	defer cancel()
	if s.testSeams.positionsForTest != nil {
		return s.testSeams.positionsForTest(readCtx)
	}
	return s.handlePositionsList(readCtx, &rpc.Request{})
}
