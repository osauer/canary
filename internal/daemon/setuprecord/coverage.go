// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/setups"
)

// CoverageStore is where coverage persists; *corestore.Store
// implements it and daemon tests replace it.
type CoverageStore interface {
	LoadSetupCoverage(context.Context, string) (corestore.StateDocument, bool, error)
	SaveSetupCoverage(context.Context, string, []byte) (corestore.StateDocument, error)
	ListSetupCoverageSessions(context.Context) ([]string, error)
}

const (
	// coverageContractLimit bounds contracts recorded per session.
	coverageContractLimit = 128
	// coverageStateLimit bounds state keys per contract; further
	// unavailable reasons count as unavailable:other.
	coverageStateLimit = 24
	// coverageSaveEvery paces the writes of a session. A crash loses the
	// evaluations counted since the last one, up to this long.
	coverageSaveEvery = 5 * time.Minute
	// coverageWriteTimeout bounds one background read or write.
	coverageWriteTimeout = 5 * time.Second
	// coverageDrainTimeout bounds how long shutdown waits for coverage.
	coverageDrainTimeout = 2 * time.Second
)

// Coverage counts live setup evaluations per contract and
// session. An evaluation only updates memory; every coverageSaveEvery, and at
// each evaluation in the last minutes of a session, one background flusher
// writes the changed sessions to daemon.db, merging a session's persisted document once
// (after a restart) before its first write, so an evaluation never waits on
// SQLite. A failed write leaves memory authoritative until the next
// evaluation of that session marks it for writing again.
type Coverage struct {
	mu       sync.Mutex
	sessions map[string]*coverageSession
	dirty    map[string]bool
	// due says that the dirty sessions are to be written now.
	due       bool
	flushing  bool
	flushDone chan struct{}
	closed    bool
	failing   bool
	// io serializes persisted loads and writes; it is never held by an
	// evaluation.
	io sync.Mutex
}

// CoverageLog is where a recorder says that its writes fail and when they
// work again.
type CoverageLog struct {
	Warnf, Infof func(format string, args ...any)
}

// coverageSession is one session's coverage, as persisted.
type coverageSession struct {
	Version   int            `json:"version"`
	Date      string         `json:"session_date"`
	Open      time.Time      `json:"open"`
	Close     time.Time      `json:"close"`
	Truncated bool           `json:"truncated,omitempty"`
	Contracts []*coverageRow `json:"contracts"`
	// loaded reports that the persisted document has been merged in; saved
	// that memory has been written since it last changed.
	loaded, saved bool
	// writtenAt is the evaluation its last write was due at, zero before the
	// first and after a failed one.
	writtenAt time.Time
}

// writeDue reports whether an evaluation at at is to be written now. The last
// ones of a session are: no later evaluation would bring them to the disk.
func (sess *coverageSession) writeDue(at time.Time) bool {
	since := at.Sub(sess.writtenAt)
	return since < 0 || since >= coverageSaveEvery || !at.Add(coverageSaveEvery).Before(sess.Close)
}

// coverageRow is one contract's evaluations in a session. Slots lists
// the completed-bar slots that received an evaluation, ascending.
type coverageRow struct {
	Symbol          string         `json:"symbol"`
	ConID           int            `json:"con_id,omitempty"`
	Evaluations     int            `json:"evaluations"`
	HistoryRequests int            `json:"history_requests"`
	States          map[string]int `json:"states"`
	Slots           []int          `json:"slots"`
	First           time.Time      `json:"first_evaluated_at"`
	Last            time.Time      `json:"last_evaluated_at"`
}

// Evaluation is one served evaluation. Only live evaluations inside
// a regular session are recorded; replays reconstruct other clocks.
type Evaluation struct {
	Live     bool
	Session  setups.Session
	Contract rpc.ContractParams
	At       time.Time
	Requests int
	State    string
}

// slot is the setup bar interval.
const slot = 5 * time.Minute

// lastSlot is the last completed-bar slot a session evaluation can
// observe: slot k completes at open + 5k minutes, and the bar ending at the
// close completes outside the regular session.
func lastSlot(open, close time.Time) int {
	return max(0, int(close.Sub(open)/slot)-1)
}

// slotAt is the latest completed-bar slot at t, zero before the first.
func slotAt(open, close, t time.Time) int {
	if t.Before(open) {
		return 0
	}
	return min(int(t.Sub(open)/slot), lastSlot(open, close))
}

// EvaluationState keys an evaluation by state, and an unavailable one by
// the stable code that starts its first reason.
func EvaluationState(r *rpc.SetupResult) string {
	if r.State != "unavailable" {
		return r.State
	}
	code := ""
	if len(r.Reasons) > 0 {
		code = r.Reasons[0]
		if i := strings.IndexFunc(code, func(c rune) bool { return (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' }); i >= 0 {
			code = code[:i]
		}
	}
	if code == "" {
		code = "unknown"
	}
	return "unavailable:" + code
}

// Count counts ev in memory and, when daemon.db is attached,
// makes sure a background flusher will write it. It never blocks on I/O.
func (c *Coverage) Count(ev Evaluation, store CoverageStore, log CoverageLog) {
	if c.record(ev, store != nil) {
		go c.flush(store, log)
	}
}

// record counts ev and reports whether the caller must start the flusher.
func (c *Coverage) record(ev Evaluation, persistent bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions == nil {
		c.sessions, c.dirty = map[string]*coverageSession{}, map[string]bool{}
	}
	sess := c.sessions[ev.Session.Date]
	if sess == nil {
		sess = &coverageSession{Version: 1, Date: ev.Session.Date, Open: ev.Session.Open, Close: ev.Session.Close, Contracts: []*coverageRow{}}
		c.sessions[ev.Session.Date] = sess
		// Written sessions leave memory after their write; this bound holds
		// without daemon.db or while writes fail.
		if len(c.sessions) > corestore.SetupCoverageSessions {
			oldest := slices.Min(slices.Collect(maps.Keys(c.sessions)))
			delete(c.sessions, oldest)
			delete(c.dirty, oldest)
		}
	}
	sess.saved = false
	if row := sess.row(ev.Contract.Symbol, ev.Contract.ConID); row != nil {
		row.Evaluations++
		row.HistoryRequests += ev.Requests
		row.addState(ev.State, 1)
		if k := slotAt(sess.Open, sess.Close, ev.At); k > 0 {
			row.addSlot(k)
		}
		if row.First.IsZero() || ev.At.Before(row.First) {
			row.First = ev.At
		}
		if ev.At.After(row.Last) {
			row.Last = ev.At
		}
	}
	if !persistent {
		return false
	}
	c.dirty[ev.Session.Date] = true
	if !sess.writeDue(ev.At) {
		return false
	}
	sess.writtenAt, c.due = ev.At, true
	if c.flushing || c.closed {
		return false
	}
	c.flushing, c.flushDone = true, make(chan struct{})
	return true
}

// row returns the contract's row, adding it within the per-session bound.
func (sess *coverageSession) row(symbol string, conID int) *coverageRow {
	for _, row := range sess.Contracts {
		if row.Symbol == symbol && row.ConID == conID {
			return row
		}
	}
	if len(sess.Contracts) >= coverageContractLimit {
		sess.Truncated = true
		return nil
	}
	row := &coverageRow{Symbol: symbol, ConID: conID, States: map[string]int{}, Slots: []int{}}
	sess.Contracts = append(sess.Contracts, row)
	return row
}

func (row *coverageRow) addState(key string, n int) {
	if row.States == nil {
		row.States = map[string]int{}
	}
	const other = "unavailable:other"
	if _, ok := row.States[key]; !ok && key != other && len(row.States) >= coverageStateLimit-1 {
		key = other
	}
	row.States[key] += n
}

func (row *coverageRow) addSlot(k int) {
	if i, found := slices.BinarySearch(row.Slots, k); !found {
		row.Slots = slices.Insert(row.Slots, i, k)
	}
}

// merge adds a persisted document's counts to this session's.
func (sess *coverageSession) merge(persisted *coverageSession) {
	if sess.Open.IsZero() {
		sess.Open, sess.Close = persisted.Open, persisted.Close
	}
	sess.Truncated = sess.Truncated || persisted.Truncated
	for _, p := range persisted.Contracts {
		row := sess.row(p.Symbol, p.ConID)
		if row == nil {
			continue
		}
		row.Evaluations += p.Evaluations
		row.HistoryRequests += p.HistoryRequests
		for _, k := range slices.Sorted(maps.Keys(p.States)) {
			row.addState(k, p.States[k])
		}
		for _, k := range p.Slots {
			row.addSlot(k)
		}
		if !p.First.IsZero() && (row.First.IsZero() || p.First.Before(row.First)) {
			row.First = p.First
		}
		if p.Last.After(row.Last) {
			row.Last = p.Last
		}
	}
}

func (sess *coverageSession) clone() *coverageSession {
	out := *sess
	out.Contracts = make([]*coverageRow, len(sess.Contracts))
	for i, row := range sess.Contracts {
		r := *row
		r.States, r.Slots = maps.Clone(row.States), slices.Clone(row.Slots)
		out.Contracts[i] = &r
	}
	return &out
}

func decodeCoverage(doc corestore.StateDocument, date string) *coverageSession {
	var sess coverageSession
	if err := json.Unmarshal(doc.JSON, &sess); err != nil || sess.Version != 1 || sess.Date != date {
		return nil
	}
	return &sess
}

// flush writes the changed sessions until none is due.
func (c *Coverage) flush(store CoverageStore, log CoverageLog) {
	for {
		c.mu.Lock()
		if !c.due {
			c.flushing = false
			close(c.flushDone)
			c.mu.Unlock()
			return
		}
		c.due = false
		dates := slices.Sorted(maps.Keys(c.dirty))
		clear(c.dirty)
		c.mu.Unlock()
		for _, date := range dates {
			c.noteWrite(log, date, c.persist(store, date, coverageWriteTimeout))
		}
	}
}

// persist writes one session, first merging its persisted document, and then
// forgets older sessions that are already written.
func (c *Coverage) persist(store CoverageStore, date string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c.io.Lock()
	defer c.io.Unlock()
	if err := c.loadLocked(ctx, store, date); err != nil {
		return err
	}
	c.mu.Lock()
	sess := c.sessions[date]
	if sess == nil {
		c.mu.Unlock()
		return nil
	}
	payload, err := json.Marshal(sess)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if _, err := store.SaveSetupCoverage(ctx, date, payload); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.dirty[date] {
		sess.saved = true
	}
	newest := slices.Max(slices.Collect(maps.Keys(c.sessions)))
	for d, old := range c.sessions {
		if d != newest && old.saved && !c.dirty[d] {
			delete(c.sessions, d)
		}
	}
	return nil
}

// loadLocked merges date's persisted document into memory once. io is held.
func (c *Coverage) loadLocked(ctx context.Context, store CoverageStore, date string) error {
	c.mu.Lock()
	sess := c.sessions[date]
	loaded := sess == nil || sess.loaded
	c.mu.Unlock()
	if loaded {
		return nil
	}
	doc, found, err := store.LoadSetupCoverage(ctx, date)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// An unreadable document is replaced rather than blocking coverage.
	if persisted := decodeCoverage(doc, date); found && persisted != nil {
		sess.merge(persisted)
	}
	sess.loaded = true
	return nil
}

func (c *Coverage) noteWrite(log CoverageLog, date string, err error) {
	c.mu.Lock()
	was := c.failing
	c.failing = err != nil
	if sess := c.sessions[date]; sess != nil && err != nil {
		sess.writtenAt = time.Time{} // the next evaluation tries again
	}
	c.mu.Unlock()
	switch {
	case err != nil && !was:
		log.Warnf("setups coverage: persist session %s: %v", date, err)
	case err == nil && was:
		log.Infof("setups coverage: persistence recovered for session %s", date)
	}
}

// Drain stops background coverage writes and persists what is
// left before daemon.db closes. It is bounded: coverage never holds up
// shutdown for long.
func (c *Coverage) Drain(store CoverageStore, log CoverageLog) {
	c.mu.Lock()
	c.closed = true
	flushing, done := c.flushing, c.flushDone
	c.mu.Unlock()
	if flushing {
		select {
		case <-done:
		case <-time.After(coverageDrainTimeout):
			return
		}
	}
	if store == nil {
		return
	}
	c.mu.Lock()
	dates := slices.Sorted(maps.Keys(c.dirty))
	clear(c.dirty)
	c.mu.Unlock()
	for _, date := range dates {
		c.noteWrite(log, date, c.persist(store, date, coverageDrainTimeout))
	}
}

// retained lists persisted and in-memory session dates, newest first.
func (c *Coverage) retained(ctx context.Context, store CoverageStore) ([]string, error) {
	dates := []string{}
	if store != nil {
		persisted, err := store.ListSetupCoverageSessions(ctx)
		if err != nil {
			return nil, err
		}
		dates = append(dates, persisted...)
	}
	c.mu.Lock()
	for d := range c.sessions {
		dates = append(dates, d)
	}
	c.mu.Unlock()
	slices.Sort(dates)
	dates = slices.Compact(dates)
	slices.Reverse(dates)
	return dates[:min(len(dates), corestore.SetupCoverageSessions)], nil
}

// snapshot returns a copy of date's coverage, persisted counts included.
func (c *Coverage) snapshot(ctx context.Context, store CoverageStore, date string) (*coverageSession, error) {
	c.io.Lock()
	defer c.io.Unlock()
	c.mu.Lock()
	inMemory := c.sessions[date] != nil
	c.mu.Unlock()
	if inMemory {
		if store != nil {
			if err := c.loadLocked(ctx, store, date); err != nil {
				return nil, err
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.sessions[date].clone(), nil
	}
	if store == nil {
		return nil, nil
	}
	doc, found, err := store.LoadSetupCoverage(ctx, date)
	if err != nil || !found {
		return nil, err
	}
	return decodeCoverage(doc, date), nil
}

// Report is one session's coverage as of now, the latest when p names none,
// with the sessions still kept.
func (c *Coverage) Report(ctx context.Context, store CoverageStore, p rpc.SetupCoverageParams, now time.Time) (*rpc.SetupCoverageResult, error) {
	sessions, err := c.retained(ctx, store)
	if err != nil {
		return nil, err
	}
	out := &rpc.SetupCoverageResult{Version: 1, AsOf: now, SessionDate: p.Session, Sessions: sessions, Contracts: []rpc.SetupCoverageContract{}}
	if out.SessionDate == "" && len(sessions) > 0 {
		out.SessionDate = sessions[0]
	}
	if out.SessionDate == "" {
		return out, nil
	}
	sess, err := c.snapshot(ctx, store, out.SessionDate)
	if err != nil || sess == nil {
		return out, err
	}
	completed := slotAt(sess.Open, sess.Close, now)
	out.SessionOpen, out.SessionClose, out.SlotsCompleted, out.Truncated = sess.Open, sess.Close, completed, sess.Truncated
	for _, row := range sess.Contracts {
		if p.Symbol != "" && row.Symbol != p.Symbol {
			continue
		}
		first := max(1, slotAt(sess.Open, sess.Close, row.First))
		states := row.States
		if states == nil {
			states = map[string]int{}
		}
		out.Contracts = append(out.Contracts, rpc.SetupCoverageContract{
			Symbol: row.Symbol, ConID: row.ConID,
			SlotsScheduled: max(0, completed-first+1), SlotsCovered: len(row.Slots),
			Evaluations: row.Evaluations, HistoryRequests: row.HistoryRequests, States: states,
			FirstEvaluatedAt: row.First, LastEvaluatedAt: row.Last,
		})
	}
	slices.SortFunc(out.Contracts, func(a, b rpc.SetupCoverageContract) int {
		return cmp.Or(cmp.Compare(a.Symbol, b.Symbol), cmp.Compare(a.ConID, b.ConID))
	})
	return out, nil
}
