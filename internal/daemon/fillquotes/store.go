// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const scopeKey = "fill-quotes"

// ObservationKind is the kind a fill is kept under in the observation ledger.
const ObservationKind = "fill_quote"

const version = 1

// PollEvery is the reqExecutions cadence while the broker session
// is up; the poll runs on the background pacing lane.
const PollEvery = time.Minute

const PollBudget = 15 * time.Second

const queueSize = 256

// execTimeSkew bounds how far a broker execution time may sit
// after its local receipt before the receipt time is used instead.
const execTimeSkew = time.Minute

const storePage = 10_000

// storedFill is the daemon.db observation payload: the record plus the
// account it belongs to. The account stays in daemon.db; no RPC echoes it.
type storedFill struct {
	Account string              `json:"account"`
	Record  rpc.FillQuoteRecord `json:"record"`
}

// Store keeps the retained fill quotes (daemon.db observations,
// mirrored in memory for lookups), the capture queue and the poll state.
type Store[A comparable] struct {
	core *corestore.Store

	mu      sync.Mutex
	records map[string]storedFill
	claimed map[string]bool
	// pending retains the originally captured payload until its durable commit is confirmed.
	pending map[string]storedFill
	queue   []Fill
	poll    Poll[A]
	// backfill names the broker session (account, mode, client id and
	// session epoch) whose earlier-days request has completed; a new process
	// starts blank, so a daemon restart backfills again.
	backfill backfillMark
}

// Open loads every retained fill quote from daemon.db. Rows
// are paged by execution time; a page boundary re-reads its last millisecond
// and the exec-id map absorbs the overlap.
func Open[A comparable](ctx context.Context, core *corestore.Store) (*Store[A], error) {
	if core == nil {
		return nil, fmt.Errorf("fill quote SQLite authority is unavailable")
	}
	rt := &Store[A]{core: core, records: map[string]storedFill{}, claimed: map[string]bool{}}
	var from int64
	for {
		rows, err := core.ListObservations(ctx, corestore.ObservationQuery{ScopeKey: scopeKey, Kind: ObservationKind, FromObservedAtMS: from, Limit: storePage})
		if err != nil {
			return nil, fmt.Errorf("load fill quotes: %w", err)
		}
		for _, row := range rows {
			var stored storedFill
			if err := json.Unmarshal(row.Payload, &stored); err != nil || stored.Record.ExecID == "" {
				continue
			}
			rt.records[stored.Record.ExecID] = stored
			rt.claimed[stored.Record.ExecID] = true
		}
		if len(rows) < storePage {
			break
		}
		next := rows[len(rows)-1].ObservedAt.UnixMilli()
		if next <= from {
			break
		}
		from = next
	}
	return rt, nil
}

// Enqueue claims an execution for capture. A duplicate exec id (the poll
// re-finding a callback fill, or a repeated callback) is ignored. A full
// queue releases the claim so the next poll finds the fill again.
func (rt *Store[A]) Enqueue(f Fill) bool {
	if rt == nil || strings.TrimSpace(f.Record.ExecID) == "" {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.claimed[f.Record.ExecID] {
		return false
	}
	if len(rt.queue)+len(rt.pending) >= queueSize {
		return false
	}
	rt.claimed[f.Record.ExecID] = true
	rt.queue = append(rt.queue, f)
	return true
}

// Pop takes the fill that has waited longest.
func (rt *Store[A]) Pop() (Fill, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.queue) == 0 {
		return Fill{}, false
	}
	f := rt.queue[0]
	rt.queue = slices.Delete(rt.queue, 0, 1)
	return f, true
}

// RecordPoll keeps the latest answer. That another client was seen stays known
// for the same account, mode and client id.
func (rt *Store[A]) RecordPoll(p Poll[A]) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if p.Scope.Same(rt.poll.Scope) && p.ClientID == rt.poll.ClientID && rt.poll.OtherClientsSeen {
		p.OtherClientsSeen, p.OtherClientsSeenAt = true, rt.poll.OtherClientsSeenAt
	}
	rt.poll = p
}

// PollFor is the retained poll state when it belongs to this account, broker
// mode and client scope, and a blank poll otherwise.
func (rt *Store[A]) PollFor(status rpc.TradingStatus) Poll[A] {
	poll := rt.PollStatus()
	if !poll.Scope.Same(stateio.RecordScope(status.Broker, status.Account, status.Mode)) || poll.ClientID != status.ClientID {
		return Poll[A]{}
	}
	return poll
}

// PollStatus is the latest answer, whatever account it is about.
func (rt *Store[A]) PollStatus() Poll[A] {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.poll
}

// Append writes one record durably, then publishes it to the in-memory
// mirror. The write uses its own short context so a daemon shutdown during
// a capture still lands the record.
func (rt *Store[A]) Append(account string, rec rpc.FillQuoteRecord) error {
	if rt == nil || rt.core == nil {
		return fmt.Errorf("fill quote store is unavailable")
	}
	stored := storedFill{Account: strings.ToUpper(strings.TrimSpace(account)), Record: rec}
	rt.mu.Lock()
	if rt.pending == nil {
		rt.pending = map[string]storedFill{}
	}
	if original, ok := rt.pending[rec.ExecID]; ok {
		stored = original
	} else {
		rt.pending[rec.ExecID] = stored
	}
	rt.mu.Unlock()
	return rt.persistCaptured(stored)
}

// persistCaptured reconciles an ambiguous commit before retrying the original
// observation. A watermark failure can follow a successful SQLite commit.
// Never recapture a later quote or publish an unconfirmed observation.
func (rt *Store[A]) persistCaptured(stored storedFill) error {
	if !rt.core.Health().Ready {
		return fmt.Errorf("fill quote store is not ready")
	}
	payload, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("encode fill quote: %w", err)
	}
	rec := stored.Record
	observedAt := rec.ExecTime
	if observedAt.IsZero() {
		observedAt = rec.ObservedAt
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	query := corestore.ObservationQuery{ScopeKey: scopeKey, Source: rec.Source, Kind: ObservationKind,
		FromObservedAtMS: observedAt.UnixMilli(), ToObservedAtMS: observedAt.UnixMilli(), Limit: storePage}
	committed := false
	for {
		rows, err := rt.core.ListObservations(ctx, query)
		if err != nil {
			return fmt.Errorf("reconcile fill quote: %w", err)
		}
		for _, row := range rows {
			if bytes.Equal(row.Payload, payload) {
				committed = true
				break
			}
		}
		if committed || len(rows) < storePage {
			break
		}
		query.AfterObservationID = rows[len(rows)-1].ID
	}
	if !committed {
		if _, err := rt.core.AppendObservation(ctx, corestore.ObservationInput{
			ScopeKey: scopeKey, Source: rec.Source, Kind: ObservationKind, ObservedAt: observedAt.UTC(),
			ContentType: "application/json", Payload: payload,
		}); err != nil {
			return fmt.Errorf("append fill quote: %w", err)
		}
	}
	rt.mu.Lock()
	rt.records[rec.ExecID] = stored
	rt.claimed[rec.ExecID] = true
	delete(rt.pending, rec.ExecID)
	rt.mu.Unlock()
	return nil
}

// RetryCaptured writes the captures again whose commit was not confirmed.
func (rt *Store[A]) RetryCaptured() {
	rt.mu.Lock()
	pending := make([]storedFill, 0, len(rt.pending))
	for _, stored := range rt.pending {
		pending = append(pending, stored)
	}
	rt.mu.Unlock()
	for _, stored := range pending {
		if err := rt.persistCaptured(stored); err != nil {
			return
		}
	}
}

// List returns the retained records of one account and mode, ascending by
// execution time.
func (rt *Store[A]) List(account, mode string) []rpc.FillQuoteRecord {
	if rt == nil || !stateio.BrokerScopeAccountConcrete(account) {
		return nil
	}
	account = strings.ToUpper(strings.TrimSpace(account))
	mode = strings.ToLower(strings.TrimSpace(mode))
	rt.mu.Lock()
	out := make([]rpc.FillQuoteRecord, 0, len(rt.records))
	for _, stored := range rt.records {
		if account != "" && stored.Account != account {
			continue
		}
		record := stored.Record
		// All older rows used order-entry authority, including contradictory
		// paper/live settings. The concrete stored account owns its identity.
		record.Mode = stateio.AccountMode(0, stored.Account)
		if mode != "" && !strings.EqualFold(record.Mode, mode) {
			continue
		}
		out = append(out, record)
	}
	rt.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ExecTime.Equal(out[j].ExecTime) {
			return out[i].ExecTime.Before(out[j].ExecTime)
		}
		return out[i].ExecID < out[j].ExecID
	})
	return out
}

// FillsBetween returns the retained executions of one account with an
// execution time in (from, to], ascending, and whether they are all of
// them: the last poll of that account and mode completed without error,
// proves account-wide visibility and covers from, started after to, and
// no execution it found still waits for its capture. The caller pins the
// poll's broker authority so a replacement answer cannot inherit its proof.
// The mandate's flow check reads it (mandateTradesExplain).
func (rt *Store[A]) FillsBetween(scope stateio.BrokerScope, from, to time.Time, authority A) ([]rpc.FillQuoteRecord, bool) {
	if rt == nil || !stateio.BrokerScopeAccountConcrete(scope.Account) {
		return nil, false
	}
	account := strings.ToUpper(strings.TrimSpace(scope.Account))
	rt.mu.Lock()
	defer rt.mu.Unlock()
	p := rt.poll
	if p.Authority != authority || !p.AllClients || p.CoverageFrom.IsZero() || from.Before(p.CoverageFrom) ||
		!to.After(from) || !p.Scope.Same(scope) || !p.Complete || p.Err != "" || !p.At.After(to) || len(rt.queue) > 0 || len(rt.pending) > 0 {
		return nil, false
	}
	var out []rpc.FillQuoteRecord
	for _, stored := range rt.records {
		at := stored.Record.ExecTime
		if at.IsZero() {
			at = stored.Record.ObservedAt
		}
		if stored.Account != account || !at.After(from) || at.After(to) {
			continue
		}
		out = append(out, stored.Record)
	}
	slices.SortFunc(out, func(a, b rpc.FillQuoteRecord) int {
		if c := a.ExecTime.Compare(b.ExecTime); c != 0 {
			return c
		}
		return strings.Compare(a.ExecID, b.ExecID)
	})
	return out, true
}

// ByExecID returns the retained quote for one execution. It is the
// lookup the scorecard can use in place of its no_fill_quote reason.
func (rt *Store[A]) ByExecID(execID string) (rpc.FillQuoteRecord, bool) {
	if rt == nil {
		return rpc.FillQuoteRecord{}, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	stored, ok := rt.records[strings.TrimSpace(execID)]
	return stored.Record, ok
}

// Near returns the retained quote of the fill on conID whose
// execution time is closest to at, within tolerance, skipping the execution
// ids in exclude (records another match already claimed).
func (rt *Store[A]) Near(conID int, at time.Time, tolerance time.Duration, exclude map[string]bool) (rpc.FillQuoteRecord, bool) {
	if rt == nil || conID <= 0 || at.IsZero() || tolerance < 0 {
		return rpc.FillQuoteRecord{}, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var best rpc.FillQuoteRecord
	found := false
	for _, stored := range rt.records {
		rec := stored.Record
		if rec.Contract.ConID != conID || rec.ExecTime.IsZero() || exclude[rec.ExecID] {
			continue
		}
		gap := rec.ExecTime.Sub(at).Abs()
		if gap > tolerance {
			continue
		}
		if !found || gap < best.ExecTime.Sub(at).Abs() {
			best, found = rec, true
		}
	}
	return best, found
}

// backfillMark is the broker session whose backfill completed.
type backfillMark struct {
	scope    stateio.BrokerScope
	clientID int
	epoch    uint64
	done     bool
}

// BackfillDue reports whether this broker session still owes its
// earlier-days request.
func (rt *Store[A]) BackfillDue(scope stateio.BrokerScope, clientID int, epoch uint64) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	m := rt.backfill
	return !(m.done && m.scope.Same(scope) && m.clientID == clientID && m.epoch == epoch)
}

// MarkBackfilled settles the earlier-days request of a broker session.
func (rt *Store[A]) MarkBackfilled(scope stateio.BrokerScope, clientID int, epoch uint64) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.backfill = backfillMark{scope: scope, clientID: clientID, epoch: epoch, done: true}
}
