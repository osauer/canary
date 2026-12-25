// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// SeriesStateKind is the kind of a kept series in daemon.db.
const SeriesStateKind = "mandate_history"

// ReadRetryAfter spaces failed attempts within a session.
const ReadRetryAfter = 15 * time.Minute

// ReadAttemptsPerSession bounds the failed attempts of one session.
const ReadAttemptsPerSession = 3

// refusalStateKind keeps the series IBKR refused for want of a market data
// permission, so a reconnect or restart does not ask again inside the session
// the refusal answered.
const refusalStateKind = "mandate_history_refusals"

// SeriesRefusal is IBKR's refusal of a series for want of a market
// data permission: final for the completed session it answered (Session, on
// Market's calendar), asked again once at the next one so an added
// subscription is picked up without a restart.
type SeriesRefusal struct {
	At      time.Time        `json:"at"`
	Error   string           `json:"error"`
	Session string           `json:"session"`
	Market  marketcal.Market `json:"market,omitempty"`
}

type readAttempt struct {
	completedSession string
	market           marketcal.Market
	at               time.Time
	session          broker.SessionBinding
	attempts         int
	succeeded        bool
}

// readFailure is a series' last failed read, kept until a read
// succeeds, so a hold can name the broker's answer.
type readFailure struct {
	at  time.Time
	err string
}

// CloseStore caches the series in memory, loading each from SQLite on first use
// and writing through on every successful read. Its zero value is ready to use.
type CloseStore struct {
	mu        sync.Mutex
	series    map[string]*CloseSeries
	revisions map[string]int64
	loaded    map[string]bool
	attempts  map[string]readAttempt
	failures  map[string]readFailure
	// refusals mirrors refusalStateKind, loaded on first use.
	refusals        map[string]SeriesRefusal
	refusalsLoaded  bool
	refusalsVersion int64
	// requested holds series an order asked for that the book does not
	// need (a name or currency not held yet), read on the same background
	// lane and budget until they are fresh or seriesRequestKeep passes.
	requested map[string]seriesRequest
}

// seriesRequest is one series an order asked for, and when.
type seriesRequest struct {
	need SeriesNeed
	at   time.Time
}

// seriesRequestKeep bounds how long an order's request for a series stands.
const seriesRequestKeep = 24 * time.Hour

// Request asks the background lane for series the book does not need yet: the
// order that needed them was refused unmeasured, and a retry once they are
// fresh is measured.
func (st *CloseStore) Request(now time.Time, needs ...SeriesNeed) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.requested == nil {
		st.requested = map[string]seriesRequest{}
	}
	for _, need := range needs {
		need = BindNeed(need)
		if _, ok := st.requested[need.Key]; !ok {
			st.requested[need.Key] = seriesRequest{need: need, at: now}
		}
	}
}

// Requests lists the standing requests, dropping the ones older than
// seriesRequestKeep.
func (st *CloseStore) Requests(now time.Time) []SeriesNeed {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []SeriesNeed
	for key, req := range st.requested {
		if now.Sub(req.at) > seriesRequestKeep {
			delete(st.requested, key)
			continue
		}
		out = append(out, req.need)
	}
	slices.SortFunc(out, func(a, b SeriesNeed) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// StoreAccess is what the store of daily closes works with and the daemon may
// replace while it runs: the database, nil without one, and the log.
type StoreAccess struct {
	Core         *corestore.Store
	Warnf, Infof func(format string, args ...any)
}

// SeriesScopeKey is where the series under key is kept in daemon.db.
func SeriesScopeKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "mandate/history/" + hex.EncodeToString(sum[:])
}

// Get is the series under key, read from daemon.db on first use.
func (st *CloseStore) Get(ctx context.Context, a StoreAccess, key string) *CloseSeries {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.series == nil {
		st.series, st.revisions, st.loaded, st.attempts = map[string]*CloseSeries{}, map[string]int64{}, map[string]bool{}, map[string]readAttempt{}
	}
	if !st.loaded[key] {
		st.loaded[key] = true
		if a.Core != nil {
			doc, ok, err := a.Core.GetStateDocument(ctx, SeriesScopeKey(key), SeriesStateKind)
			if err == nil && ok {
				var saved CloseSeries
				if json.Unmarshal(doc.JSON, &saved) == nil && saved.Version == SeriesVersion && saved.Key == key && validSeries(saved) == nil {
					st.series[key] = CompletedSeries(&saved)
					st.revisions[key] = doc.Revision
				}
			}
		}
	}
	return st.series[key]
}

// Save writes one series through to SQLite and the cache. A failed write keeps
// the fresh series in memory for this process and says so.
func (st *CloseStore) Save(ctx context.Context, a StoreAccess, series *CloseSeries) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.series == nil {
		st.series, st.revisions, st.loaded, st.attempts = map[string]*CloseSeries{}, map[string]int64{}, map[string]bool{}, map[string]readAttempt{}
	}
	st.series[series.Key] = series
	st.loaded[series.Key] = true
	if a.Core == nil {
		return nil
	}
	raw, err := json.Marshal(series)
	if err != nil {
		return err
	}
	saved, err := a.Core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: SeriesScopeKey(series.Key), Kind: SeriesStateKind, ExpectedRevision: st.revisions[series.Key], JSON: raw})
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

// BrokerSession is the broker session a read runs on: an attempt counts
// against the session it was made in.
type BrokerSession interface {
	Capture() (broker.SessionBinding, bool)
	Current(broker.SessionBinding) bool
}

// Begin records an attempt to read need, which BindNeed has bound, and returns
// the session it is for; due is false when the kept series is current, the
// broker refused this session, or the session budget is spent.
func (st *CloseStore) Begin(ctx context.Context, a StoreAccess, c BrokerSession, need SeriesNeed, now time.Time) (completed string, due bool) {
	series := st.ForNeed(ctx, a, need)
	if !SeriesDue(series, now) {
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
	completed, _, covered := settledSessions(now, market)
	if !covered {
		return "", false
	}
	if r, ok := st.Refusal(ctx, a, need.Key); ok && r.Market == market && completed <= r.Session {
		return "", false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	attempt, seen := st.attempts[need.Key]
	sameSession := seen && c.Current(attempt.session) && attempt.session == session && attempt.market == market && completed <= attempt.completedSession
	if sameSession && (attempt.succeeded || attempt.attempts >= ReadAttemptsPerSession || now.Before(attempt.at.Add(ReadRetryAfter))) {
		return "", false
	}
	if !sameSession {
		attempt = readAttempt{session: session, market: market, completedSession: completed}
	}
	attempt.at, attempt.attempts = now, attempt.attempts+1
	st.attempts[need.Key] = attempt
	return completed, true
}

// Finish closes the attempt Begin recorded: it succeeded when the kept series
// now holds the session it was for.
func (st *CloseStore) Finish(ctx context.Context, a StoreAccess, need SeriesNeed, completed string) {
	refreshed := st.ForNeed(ctx, a, need)
	complete := refreshed != nil && len(refreshed.Dates) > 0 && refreshed.Dates[len(refreshed.Dates)-1] >= completed
	st.mu.Lock()
	defer st.mu.Unlock()
	attempt := st.attempts[need.Key]
	attempt.succeeded = complete
	st.attempts[need.Key] = attempt
}

// Fail keeps the broker's answer to a read of need as its last failure, and a
// refusal for want of a market data permission as final for the session.
func (st *CloseStore) Fail(ctx context.Context, a StoreAccess, need SeriesNeed, now time.Time, err error) {
	st.mu.Lock()
	if st.failures == nil {
		st.failures = map[string]readFailure{}
	}
	st.failures[need.Key] = readFailure{at: now, err: briefview.ErrorText(err)}
	st.mu.Unlock()
	if ibkrlib.HistoricalNotEntitled(err) {
		st.refuse(ctx, a, need, now, err)
		return
	}
	a.Warnf("mandate history %s: %v; the verdict reads unknown until a read succeeds", need.Key, err)
}

// Served clears need's last failure and its refusal after a read succeeded.
func (st *CloseStore) Served(ctx context.Context, a StoreAccess, need SeriesNeed) {
	st.mu.Lock()
	delete(st.failures, need.Key)
	st.mu.Unlock()
	if r, ok := st.Refusal(ctx, a, need.Key); ok {
		st.setRefusal(ctx, a, need.Key, nil)
		a.Infof("mandate history %s: IBKR serves it again; the market data permission refusal of %s is cleared", need.Key, r.At.UTC().Format(time.DateTime))
	}
}

// refuse records a series IBKR refused for want of a market data permission as
// final for the session it answered. The first refusal warns once, with what to
// do; a repeat at a later session is INFO.
func (st *CloseStore) refuse(ctx context.Context, a StoreAccess, need SeriesNeed, now time.Time, err error) {
	market := need.Market
	if market == "" {
		market = marketcal.MarketUSEquity
	}
	completed, _, _ := settledSessions(now, market)
	_, known := st.Refusal(ctx, a, need.Key)
	st.setRefusal(ctx, a, need.Key, &SeriesRefusal{At: now, Error: briefview.ErrorText(err), Session: completed, Market: market})
	if known {
		a.Infof("mandate history %s: still no market data permission at IBKR (%v); asked again at the next trading session", need.Key, err)
		return
	}
	a.Warnf("mandate history %s: IBKR serves neither live nor delayed bars for it (%v); the verdict reads unknown. Add the exchange's market data subscription at IBKR; Canary asks once each trading session and stops warning", need.Key, err)
}

// Refusal returns the standing permission refusal of the series, loading the
// record on first use. Without the SQLite authority it is kept in memory.
func (st *CloseStore) Refusal(ctx context.Context, a StoreAccess, key string) (SeriesRefusal, bool) {
	st.loadRefusals(ctx, a)
	st.mu.Lock()
	defer st.mu.Unlock()
	r, ok := st.refusals[key]
	return r, ok
}

func (st *CloseStore) loadRefusals(ctx context.Context, a StoreAccess) {
	st.mu.Lock()
	loaded := st.refusalsLoaded
	st.mu.Unlock()
	if loaded {
		return
	}
	records, revision := map[string]SeriesRefusal{}, int64(0)
	if a.Core != nil {
		doc, ok, err := a.Core.GetStateDocument(ctx, stateio.DaemonStateScope, refusalStateKind)
		if err != nil {
			a.Warnf("mandate history refusals: %v", err)
			return
		}
		if ok {
			if err := json.Unmarshal(doc.JSON, &records); err != nil {
				a.Warnf("mandate history refusals: decode: %v", err)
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
func (st *CloseStore) setRefusal(ctx context.Context, a StoreAccess, key string, r *SeriesRefusal) {
	st.loadRefusals(ctx, a)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.refusals == nil {
		st.refusals = map[string]SeriesRefusal{}
	}
	if r == nil {
		delete(st.refusals, key)
	} else {
		st.refusals[key] = *r
	}
	if a.Core == nil {
		return
	}
	raw, err := json.Marshal(st.refusals)
	if err == nil {
		var doc corestore.StateDocument
		doc, err = a.Core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: refusalStateKind, ExpectedRevision: st.refusalsVersion, JSON: raw})
		if err == nil {
			st.refusalsVersion = doc.Revision
		}
	}
	if err != nil {
		a.Warnf("mandate history refusals: save: %v", err)
	}
}

// Failure is a series' last failed read since its last successful one: the
// broker's answer and when it came.
func (st *CloseStore) Failure(a StoreAccess, key string) (string, time.Time) {
	st.mu.Lock()
	f := st.failures[key]
	st.mu.Unlock()
	if f.err == "" {
		if r, ok := st.Refusal(context.Background(), a, key); ok {
			return r.Error, r.At
		}
	}
	return f.err, f.at
}

// ForNeed is the kept series whose contract and calendar are need's.
func (st *CloseStore) ForNeed(ctx context.Context, a StoreAccess, need SeriesNeed) *CloseSeries {
	if need.Ambiguous {
		return nil
	}
	need = BindNeed(need)
	if series := st.Get(ctx, a, need.Key); seriesMatches(series, need) {
		return series
	}
	// Old symbol-only documents remain reusable only with complete, matching
	// broker identity. Never relabel their closes to satisfy a different need.
	if series := st.Get(ctx, a, SeriesLogicalKey(need.Key)); seriesMatches(series, need) {
		return series
	}
	// A concrete held contract may already have been loaded with a more
	// detailed routing hint. Reuse only a proven matching positive ConID;
	// unresolved symbol requests must obtain their own broker resolution.
	if need.Contract.ConID > 0 {
		st.mu.Lock()
		defer st.mu.Unlock()
		var latest *CloseSeries
		for key, candidate := range st.series {
			if SeriesLogicalKey(key) == SeriesLogicalKey(need.Key) && seriesMatches(candidate, need) &&
				(latest == nil || candidate.FetchedAt.After(latest.FetchedAt)) {
				latest = candidate
			}
		}
		return latest
	}
	return nil
}

// AgreedFor is the series loaded for need's symbol that match it, when all of
// them name one contract ID: the latest read. Two distinct contracts serve
// none.
func (st *CloseStore) AgreedFor(need SeriesNeed) *CloseSeries {
	logical := SeriesLogicalKey(need.Key)
	st.mu.Lock()
	defer st.mu.Unlock()
	var found *CloseSeries
	for key, candidate := range st.series {
		if candidate == nil || SeriesLogicalKey(key) != logical || !seriesMatches(candidate, need) {
			continue
		}
		if found != nil && found.Contract.ConID != candidate.Contract.ConID {
			return nil
		}
		if found == nil || candidate.FetchedAt.After(found.FetchedAt) {
			found = candidate
		}
	}
	return found
}
