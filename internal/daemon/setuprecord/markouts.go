// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	scopeKey     = "setups/markouts"
	stateKind    = "setup_markouts.schedule.v1"
	resolvedKind = "setup_markouts.target.v1"
	source       = "setup-markout"

	// MaxPendingMarkouts bounds the durable schedule. Scheduling beyond it
	// resolves the oldest pending targets as missing rather than growing the
	// state document or dropping a fill silently.
	MaxPendingMarkouts = 256
)

var _ = corestore.StoredAs[MarkoutSchedule](stateKind)

// MarkoutSchedule is the bounded current schedule. Resolved targets
// leave it atomically with their append-only observation.
type MarkoutSchedule struct {
	Version int `json:"version"`
	// TrackingSince is when this database began scheduling markouts. Fills
	// received earlier are never scheduled or backdated.
	TrackingSince time.Time                `json:"tracking_since"`
	Pending       []rpc.SetupMarkoutTarget `json:"pending"`
}

// Markouts owns the markout schedule in daemon.db. The schedule is a
// state document; each resolved target (captured or missing) is an immutable
// non-decision observation. Neither advances the order-event frontier.
type Markouts struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	doc      MarkoutSchedule
	resolved map[string]bool
}

// OpenMarkouts reads the schedule kept in core, or starts one at now.
func OpenMarkouts(ctx context.Context, core *corestore.Store, now time.Time) (*Markouts, error) {
	if core == nil {
		return nil, fmt.Errorf("setup markout SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, scopeKey, stateKind)
	if err != nil {
		return nil, fmt.Errorf("load setup markout schedule: %w", err)
	}
	state := MarkoutSchedule{Version: 1, TrackingSince: now.UTC(), Pending: []rpc.SetupMarkoutTarget{}}
	if ok {
		if err := json.Unmarshal(doc.JSON, &state); err != nil {
			return nil, fmt.Errorf("decode setup markout schedule: %w", err)
		}
		if state.Version != 1 || state.TrackingSince.IsZero() {
			return nil, fmt.Errorf("setup markout schedule has unsupported version %d", state.Version)
		}
	} else {
		raw, _ := json.Marshal(state)
		doc, err = core.SaveStateDocument(ctx, now, corestore.StateDocumentCAS{ScopeKey: scopeKey, Kind: stateKind, JSON: raw})
		if err != nil {
			return nil, fmt.Errorf("initialize setup markout schedule: %w", err)
		}
	}
	st := &Markouts{core: core, revision: doc.Revision, doc: state, resolved: map[string]bool{}}
	rows, err := st.loadResolved(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		st.resolved[MarkoutKey(row)] = true
	}
	return st, nil
}

func (st *Markouts) loadResolved(ctx context.Context) ([]rpc.SetupMarkoutTarget, error) {
	var out []rpc.SetupMarkoutTarget
	var after int64
	for {
		page, err := st.core.ListObservations(ctx, corestore.ObservationQuery{
			ScopeKey: scopeKey, Source: source, Kind: resolvedKind,
			AfterObservationID: after, Limit: 10000,
		})
		if err != nil {
			return nil, fmt.Errorf("load setup markout targets: %w", err)
		}
		for _, row := range page {
			var target rpc.SetupMarkoutTarget
			if err := json.Unmarshal(row.Payload, &target); err != nil {
				return nil, fmt.Errorf("decode setup markout target %d: %w", row.ID, err)
			}
			out = append(out, target)
			after = max(after, row.ID)
		}
		if len(page) < 10000 {
			return out, nil
		}
	}
}

// TrackingSince is when the schedule began: an earlier fill is never scheduled.
func (st *Markouts) TrackingSince() time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.doc.TrackingSince
}

func (st *Markouts) known(t rpc.SetupMarkoutTarget) bool {
	key := MarkoutKey(t)
	if st.resolved[key] {
		return true
	}
	return slices.ContainsFunc(st.doc.Pending, func(p rpc.SetupMarkoutTarget) bool { return MarkoutKey(p) == key })
}

// Pending copies the targets still to be resolved.
func (st *Markouts) Pending() []rpc.SetupMarkoutTarget {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.doc.Pending)
}

// Add schedules new targets idempotently. A target already resolved is
// returned in its incoming state: callers resolve such targets immediately.
// Overflow beyond the pending bound resolves the oldest pending targets as
// missing in the same commit.
func (st *Markouts) Add(ctx context.Context, targets []rpc.SetupMarkoutTarget, now time.Time) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := slices.Clone(st.doc.Pending)
	var resolved []rpc.SetupMarkoutTarget
	for _, t := range targets {
		if st.known(t) || slices.ContainsFunc(next, func(p rpc.SetupMarkoutTarget) bool { return MarkoutKey(p) == MarkoutKey(t) }) ||
			slices.ContainsFunc(resolved, func(p rpc.SetupMarkoutTarget) bool { return MarkoutKey(p) == MarkoutKey(t) }) {
			continue
		}
		if t.Status != rpc.SetupMarkoutPending {
			resolved = append(resolved, t)
			continue
		}
		next = append(next, t)
	}
	if len(next) > MaxPendingMarkouts {
		slices.SortStableFunc(next, func(a, b rpc.SetupMarkoutTarget) int {
			return cmp.Or(a.ScheduledAt.Compare(b.ScheduledAt), a.FillAt.Compare(b.FillAt), a.TargetAt.Compare(b.TargetAt))
		})
		overflow := len(next) - MaxPendingMarkouts
		for _, t := range next[:overflow] {
			resolved = append(resolved, MissingMarkout(t, "backlog_full", now))
		}
		next = slices.Clone(next[overflow:])
	}
	if len(resolved) == 0 && len(next) == len(st.doc.Pending) {
		return nil
	}
	return st.commitLocked(ctx, next, resolved)
}

// Resolve removes targets from the schedule and appends their terminal
// records. Targets no longer pending are ignored, so a late capture cannot
// overwrite a missing record or record a target twice.
func (st *Markouts) Resolve(ctx context.Context, records []rpc.SetupMarkoutTarget) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	byKey := make(map[string]rpc.SetupMarkoutTarget, len(records))
	for _, r := range records {
		byKey[MarkoutKey(r)] = r
	}
	next := make([]rpc.SetupMarkoutTarget, 0, len(st.doc.Pending))
	var resolved []rpc.SetupMarkoutTarget
	for _, p := range st.doc.Pending {
		if r, ok := byKey[MarkoutKey(p)]; ok && r.Status != rpc.SetupMarkoutPending {
			resolved = append(resolved, r)
			continue
		}
		next = append(next, p)
	}
	if len(resolved) == 0 {
		return nil
	}
	return st.commitLocked(ctx, next, resolved)
}

func (st *Markouts) commitLocked(ctx context.Context, pending, resolved []rpc.SetupMarkoutTarget) error {
	if st.core == nil {
		return fmt.Errorf("setup markout SQLite authority is unavailable")
	}
	doc := MarkoutSchedule{Version: 1, TrackingSince: st.doc.TrackingSince, Pending: pending}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode setup markout schedule: %w", err)
	}
	update := corestore.StateDocumentCAS{ScopeKey: scopeKey, Kind: stateKind, ExpectedRevision: st.revision, JSON: raw}
	var saved corestore.StateDocument
	if len(resolved) == 0 {
		saved, err = st.core.SaveStateDocument(ctx, time.Time{}, update)
	} else {
		inputs := make([]corestore.ObservationInput, 0, len(resolved))
		for _, r := range resolved {
			payload, err := json.Marshal(r)
			if err != nil {
				return fmt.Errorf("encode setup markout target: %w", err)
			}
			observed := r.FillAt
			if observed.IsZero() {
				observed = r.ScheduledAt
			}
			inputs = append(inputs, corestore.ObservationInput{
				ScopeKey: scopeKey, Source: source, Kind: resolvedKind,
				ObservedAt: observed, ContentType: "application/json", Payload: payload,
				// An entry diagnostic is never decision or accounting authority.
				DecisionEligible: false,
			})
		}
		saved, _, err = st.core.CompareAndSwapStateDocumentWithObservations(ctx, update, inputs)
	}
	if errors.Is(err, corestore.ErrRevisionConflict) {
		return fmt.Errorf("setup markout schedule changed outside its owner: %w", err)
	}
	if err != nil {
		return fmt.Errorf("persist setup markout schedule: %w", err)
	}
	st.revision = saved.Revision
	st.doc = doc
	for _, r := range resolved {
		st.resolved[MarkoutKey(r)] = true
	}
	return nil
}

// MarkoutFilter selects read-path rows; zero values are open.
type MarkoutFilter struct {
	OrderRef string
	Since    time.Time
	Symbol   string
}

func (f MarkoutFilter) match(t rpc.SetupMarkoutTarget) bool {
	return (f.OrderRef == "" || t.OrderRef == f.OrderRef) &&
		(f.Since.IsZero() || !t.FillAt.Before(f.Since)) &&
		(f.Symbol == "" || strings.EqualFold(t.Contract.Symbol, f.Symbol))
}

// List returns pending and resolved targets matching f in fill order.
func (st *Markouts) List(ctx context.Context, f MarkoutFilter) ([]rpc.SetupMarkoutTarget, MarkoutSchedule, error) {
	st.mu.Lock()
	doc := MarkoutSchedule{Version: st.doc.Version, TrackingSince: st.doc.TrackingSince, Pending: slices.Clone(st.doc.Pending)}
	st.mu.Unlock()
	resolved, err := st.loadResolved(ctx)
	if err != nil {
		return nil, doc, err
	}
	out := []rpc.SetupMarkoutTarget{}
	for _, t := range append(resolved, doc.Pending...) {
		if f.match(t) {
			out = append(out, t)
		}
	}
	slices.SortStableFunc(out, func(a, b rpc.SetupMarkoutTarget) int {
		return cmp.Or(a.FillAt.Compare(b.FillAt), strings.Compare(a.OrderRef, b.OrderRef), strings.Compare(a.ExecID, b.ExecID), a.TargetAt.Compare(b.TargetAt))
	})
	return out, doc, nil
}
