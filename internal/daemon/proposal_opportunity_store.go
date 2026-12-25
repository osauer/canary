// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

type proposalStore struct {
	// now dates an event that carries no time of its own.
	now func() time.Time

	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	events   []proposallog.Event
}

type opportunityStore struct {
	// now dates an event that carries no time of its own.
	now func() time.Time

	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	events   []proposallog.OpportunityEvent
}

// newProposalStore returns a store on core, or one that refuses every write
// until bindCore attaches it when core is nil.
func newProposalStore(core *corestore.Store, now func() time.Time) *proposalStore {
	return &proposalStore{core: core, now: now}
}

// newOpportunityStore returns a store that refuses every write until bindCore
// attaches it.
func newOpportunityStore(now func() time.Time) *opportunityStore {
	return &opportunityStore{now: now}
}

// withCore runs fn on the attached database, nil before the attachment, under
// the store's lock: nothing else of this store is written between what fn
// reads and what it writes.
func (s *proposalStore) withCore(fn func(core *corestore.Store) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s.core)
}

// initializeCleanProposalOpportunityAuthority establishes the new semantic
// epoch for proposals and opportunities in an unpublished daemon.db. These
// derived surfaces intentionally do not import their legacy JSON snapshots or
// JSONL histories: the first authoritative generation starts empty.
//
// The caller publishes the database only after this initializer and the
// database integrity/backup checks succeed. Existing rows are accepted only
// when they are the same clean empty epoch, which makes a retried cutover safe
// without permitting a partial or already-live database to masquerade as new.
func initializeCleanProposalOpportunityAuthority(ctx context.Context, core *corestore.Store, now time.Time) error {
	if core == nil {
		return fmt.Errorf("proposal/opportunity SQLite authority is unavailable")
	}
	proposalDoc, proposalExists, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposallog.ProposalStateKind)
	if err != nil {
		return fmt.Errorf("inspect clean proposal authority: %w", err)
	}
	opportunityDoc, opportunityExists, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposallog.OpportunityStateKind)
	if err != nil {
		return fmt.Errorf("inspect clean opportunity authority: %w", err)
	}
	if err := proposallog.ValidateCleanProposalDocument(proposalDoc, proposalExists); err != nil {
		return err
	}
	if err := proposallog.ValidateCleanOpportunityDocument(opportunityDoc, opportunityExists); err != nil {
		return err
	}
	if events, err := stateio.LoadAllEvents(ctx, core, proposallog.ProposalEventType); err != nil {
		return fmt.Errorf("inspect clean proposal events: %w", err)
	} else if len(events) != 0 {
		return fmt.Errorf("clean proposal authority already has %d events", len(events))
	}
	if events, err := stateio.LoadAllEvents(ctx, core, proposallog.OpportunityEventType); err != nil {
		return fmt.Errorf("inspect clean opportunity events: %w", err)
	} else if len(events) != 0 {
		return fmt.Errorf("clean opportunity authority already has %d events", len(events))
	}
	if !proposalExists {
		if err := proposallog.WriteCleanAuthorityDocument(ctx, core, proposallog.ProposalStateKind, proposallog.EmptyProposals(now)); err != nil {
			return err
		}
	}
	if !opportunityExists {
		if err := proposallog.WriteCleanAuthorityDocument(ctx, core, proposallog.OpportunityStateKind, proposallog.EmptyOpportunities(now)); err != nil {
			return err
		}
	}
	return nil
}

// attachProposalOpportunityAuthority is the explicit post-publication
// attachment. Server.Start calls it after daemon.db has passed publication and
// opened, but before RPC or broker activity. It never consults legacy files.
func (s *Server) attachProposalOpportunityAuthority(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return fmt.Errorf("proposal/opportunity SQLite authority is unavailable")
	}
	if s.engines.tradeProposals == nil {
		s.installProposalEngine()
	}
	if s.engines.opportunities == nil {
		s.installOpportunityEngine()
	}
	if err := s.engines.tradeProposals.bindCore(ctx, core); err != nil {
		return fmt.Errorf("attach proposal authority: %w", err)
	}
	if err := s.engines.opportunities.bindCore(ctx, core); err != nil {
		return fmt.Errorf("attach opportunity authority: %w", err)
	}
	return nil
}

func (e *proposalEngine) bindCore(ctx context.Context, core *corestore.Store) error {
	snap, events, err := e.store.bindCore(ctx, core)
	if err != nil {
		return err
	}
	ignored := map[string]struct{}{}
	for _, ev := range events {
		if ev.Key == "" {
			continue
		}
		scope := stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode)
		if !brokerScopeConcrete(scope) {
			continue
		}
		switch ev.Type {
		case "ignored":
			ignored[proposallog.IgnoreKey(scope, ev.Key)] = struct{}{}
		case "unignored":
			// An explicit stop request cleared the dismissal; replay in
			// event order so a later re-ignore still wins.
			delete(ignored, proposallog.IgnoreKey(scope, ev.Key))
		}
	}
	e.mu.Lock()
	if snap.Kind != "" {
		snap.LoadedFromState = true
		e.snapshot = cloneProposalSnapshot(snap)
	}
	e.ignored = ignored
	e.mu.Unlock()
	if e.automatic != nil {
		if err := e.automatic.bindCore(ctx, core); err != nil {
			return fmt.Errorf("attach automatic submission records: %w", err)
		}
	}
	if e.queued != nil {
		e.queued.onSettled(e.Kick)
		if err := e.queued.bindCore(ctx, core); err != nil {
			return fmt.Errorf("attach queued authorisations: %w", err)
		}
	}
	// The sweep's fee rates are evidence, not authority: an unreadable
	// document leaves selection ranking without a fee, as before any WhatIf.
	if err := e.sweepFees.Bind(ctx, core); err != nil && e.server != nil && e.server.logger != nil {
		e.server.logger.Warnf("cash sweep fee rates not loaded: %v", err)
	}
	return nil
}

func (e *opportunityEngine) bindCore(ctx context.Context, core *corestore.Store) error {
	snap, events, err := e.store.bindCore(ctx, core)
	if err != nil {
		return err
	}
	ignored := map[string]struct{}{}
	for _, ev := range events {
		if ev.Type == "ignored" && ev.Key != "" {
			scope := stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode)
			if brokerScopeConcrete(scope) {
				ignored[proposallog.OpportunityIgnoreKey(scope, ev.Key)] = struct{}{}
			}
		}
	}
	e.mu.Lock()
	if snap.Kind != "" {
		snap.LoadedFromState = true
		e.snapshot = cloneOpportunitySnapshot(snap)
	}
	e.ignored = ignored
	e.mu.Unlock()
	return nil
}

func (s *proposalStore) bindCore(ctx context.Context, core *corestore.Store) (rpc.TradeProposalSnapshot, []proposallog.Event, error) {
	if s == nil || core == nil {
		return rpc.TradeProposalSnapshot{}, nil, errors.New("proposal store is not attached")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposallog.ProposalStateKind)
	if err != nil {
		return rpc.TradeProposalSnapshot{}, nil, err
	}
	if !ok {
		return rpc.TradeProposalSnapshot{}, nil, errors.New("proposal state row is missing")
	}
	var snap rpc.TradeProposalSnapshot
	if err := json.Unmarshal(doc.JSON, &snap); err != nil {
		return snap, nil, fmt.Errorf("decode proposal state: %w", err)
	}
	if !proposallog.ProposalsValid(snap) {
		return snap, nil, errors.New("proposal state row is malformed")
	}
	events, err := proposallog.LoadProposalEvents(ctx, core)
	if err != nil {
		return snap, nil, err
	}
	s.mu.Lock()
	s.core, s.events = core, append([]proposallog.Event(nil), events...)
	s.revision = doc.Revision
	s.mu.Unlock()
	return snap, events, nil
}

func (s *opportunityStore) bindCore(ctx context.Context, core *corestore.Store) (rpc.OpportunitySnapshot, []proposallog.OpportunityEvent, error) {
	if s == nil || core == nil {
		return rpc.OpportunitySnapshot{}, nil, errors.New("opportunity store is not attached")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposallog.OpportunityStateKind)
	if err != nil {
		return rpc.OpportunitySnapshot{}, nil, err
	}
	if !ok {
		return rpc.OpportunitySnapshot{}, nil, errors.New("opportunity state row is missing")
	}
	var snap rpc.OpportunitySnapshot
	if err := json.Unmarshal(doc.JSON, &snap); err != nil {
		return snap, nil, fmt.Errorf("decode opportunity state: %w", err)
	}
	if !proposallog.OpportunitiesValid(snap) {
		return snap, nil, errors.New("opportunity state row is malformed")
	}
	events, err := proposallog.LoadOpportunityEvents(ctx, core)
	if err != nil {
		return snap, nil, err
	}
	s.mu.Lock()
	s.core, s.events = core, append([]proposallog.OpportunityEvent(nil), events...)
	s.revision = doc.Revision
	s.mu.Unlock()
	return snap, events, nil
}

func (s *proposalStore) SaveCurrentWithEvents(ctx context.Context, snap rpc.TradeProposalSnapshot, events []proposallog.Event) error {
	// LoadedFromState describes this process's adapter cache, not the durable
	// proposal document. It is restored only after a successful attach.
	snap.LoadedFromState = false
	if !proposallog.ProposalsValid(snap) {
		return errors.New("proposal state is malformed")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("proposal store is not attached")
	}
	events = append([]proposallog.Event(nil), events...)
	for i := range events {
		if events[i].AccountID == "" {
			events[i].AccountID = snap.AccountID
		}
		if events[i].AccountMode == "" {
			events[i].AccountMode = snap.AccountMode
			events[i].Broker = snap.Broker
		}
	}
	inputs, normalized, err := s.eventInputs(ctx, events)
	if err != nil {
		return err
	}
	update := corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: proposallog.ProposalStateKind, ExpectedRevision: s.revision, JSON: raw}
	var saved corestore.StateDocument
	if len(inputs) == 0 {
		saved, err = s.core.CompareAndSwapStateDocument(ctx, update)
	} else {
		saved, _, err = s.core.CompareAndSwapStateDocumentWithEvents(ctx, update, inputs)
	}
	if err != nil {
		return err
	}
	s.revision = saved.Revision
	s.events = append(s.events, normalized...)
	return nil
}

func (s *opportunityStore) SaveCurrent(snap rpc.OpportunitySnapshot) error {
	return s.SaveCurrentWithEvents(context.Background(), snap, nil)
}

func (s *opportunityStore) SaveCurrentWithEvents(ctx context.Context, snap rpc.OpportunitySnapshot, events []proposallog.OpportunityEvent) error {
	snap.LoadedFromState = false
	if !proposallog.OpportunitiesValid(snap) {
		return errors.New("opportunity state is malformed")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("opportunity store is not attached")
	}
	events = append([]proposallog.OpportunityEvent(nil), events...)
	for i := range events {
		if events[i].AccountID == "" {
			events[i].AccountID = snap.AccountID
		}
		if events[i].AccountMode == "" {
			events[i].AccountMode = snap.AccountMode
			events[i].Broker = snap.Broker
		}
	}
	inputs, normalized, err := s.eventInputs(ctx, events)
	if err != nil {
		return err
	}
	update := corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: proposallog.OpportunityStateKind, ExpectedRevision: s.revision, JSON: raw}
	var saved corestore.StateDocument
	if len(inputs) == 0 {
		saved, err = s.core.CompareAndSwapStateDocument(ctx, update)
	} else {
		saved, _, err = s.core.CompareAndSwapStateDocumentWithEvents(ctx, update, inputs)
	}
	if err != nil {
		return err
	}
	s.revision = saved.Revision
	s.events = append(s.events, normalized...)
	return nil
}

func (s *proposalStore) LoadCurrent() (rpc.TradeProposalSnapshot, error) {
	if s == nil {
		return rpc.TradeProposalSnapshot{}, errors.New("proposal store is not attached")
	}
	s.mu.Lock()
	core := s.core
	s.mu.Unlock()
	if core == nil {
		return rpc.TradeProposalSnapshot{}, errors.New("proposal store is not attached")
	}
	doc, ok, err := core.GetStateDocument(context.Background(), stateio.DaemonStateScope, proposallog.ProposalStateKind)
	if err != nil {
		return rpc.TradeProposalSnapshot{}, err
	}
	if !ok {
		return rpc.TradeProposalSnapshot{}, errors.New("proposal state row is missing")
	}
	var snap rpc.TradeProposalSnapshot
	if err := json.Unmarshal(doc.JSON, &snap); err != nil {
		return snap, err
	}
	if !proposallog.ProposalsValid(snap) {
		return snap, errors.New("proposal state row is malformed")
	}
	return snap, nil
}

func (s *proposalStore) AppendEvent(ev proposallog.Event) error {
	return s.appendEvent(context.Background(), ev)
}
func (s *opportunityStore) AppendEvent(ev proposallog.OpportunityEvent) error {
	return s.appendEvent(context.Background(), ev)
}

func (s *proposalStore) appendEvent(ctx context.Context, ev proposallog.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("proposal store is not attached")
	}
	inputs, normalized, err := s.eventInputs(ctx, []proposallog.Event{ev})
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return nil
	}
	if _, err := s.core.AppendEvents(ctx, inputs); err != nil {
		return err
	}
	s.events = append(s.events, normalized[0])
	return nil
}

func (s *opportunityStore) appendEvent(ctx context.Context, ev proposallog.OpportunityEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("opportunity store is not attached")
	}
	inputs, normalized, err := s.eventInputs(ctx, []proposallog.OpportunityEvent{ev})
	if err != nil {
		return err
	}
	if len(inputs) == 0 {
		return nil
	}
	if _, err := s.core.AppendEvents(ctx, inputs); err != nil {
		return err
	}
	s.events = append(s.events, normalized[0])
	return nil
}

// eventsSince returns the events at or after since, oldest first.
func (s *proposalStore) eventsSince(since time.Time) []proposallog.Event {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []proposallog.Event
	for _, ev := range s.events {
		if !ev.At.Before(since) {
			out = append(out, ev)
		}
	}
	return out
}

func (s *proposalStore) FindSubmittedEvent(orderRef, tokenID string) (proposallog.Event, bool, error) {
	if s == nil {
		return proposallog.Event{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return proposallog.Event{}, false, errors.New("proposal store is not attached")
	}
	orderRef, tokenID = strings.TrimSpace(orderRef), strings.TrimSpace(tokenID)
	if orderRef == "" && tokenID == "" {
		return proposallog.Event{}, false, nil
	}
	for _, ev := range slices.Backward(s.events) {

		if ev.Type == "submitted" && (orderRef != "" && ev.OrderRef == orderRef || tokenID != "" && ev.PreviewTokenID == tokenID) {
			return ev, true, nil
		}
	}
	return proposallog.Event{}, false, nil
}

func (s *proposalStore) eventInputs(ctx context.Context, events []proposallog.Event) ([]corestore.EventInput, []proposallog.Event, error) {
	inputs := make([]corestore.EventInput, 0, len(events))
	normalized := make([]proposallog.Event, 0, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = s.now().UTC()
		}
		if ev.Version == 0 {
			ev.Version = proposallog.EventVersion
		}
		if !proposallog.EventValid(ev) {
			return nil, nil, errors.New("proposal event is malformed")
		}
		if !proposallog.OperationalEvent(ev.Type) {
			continue
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return nil, nil, err
		}
		key, err := stateio.CoreStoreEventKey(ctx, s.core, "proposal", ev.At, raw, i)
		if err != nil {
			return nil, nil, err
		}
		inputs = append(inputs, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: proposallog.ProposalEventType, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: ev.At, PayloadJSON: raw})
		normalized = append(normalized, ev)
	}
	return inputs, normalized, nil
}

func (s *opportunityStore) eventInputs(ctx context.Context, events []proposallog.OpportunityEvent) ([]corestore.EventInput, []proposallog.OpportunityEvent, error) {
	inputs := make([]corestore.EventInput, 0, len(events))
	normalized := make([]proposallog.OpportunityEvent, 0, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = s.now().UTC()
		}
		if ev.Version == 0 {
			ev.Version = 1
		}
		if !proposallog.OpportunityEventValid(ev) {
			return nil, nil, errors.New("opportunity event is malformed")
		}
		if !proposallog.OperationalOpportunityEvent(ev.Type) {
			continue
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return nil, nil, err
		}
		key, err := stateio.CoreStoreEventKey(ctx, s.core, "opportunity", ev.At, raw, i)
		if err != nil {
			return nil, nil, err
		}
		inputs = append(inputs, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: proposallog.OpportunityEventType, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: ev.At, PayloadJSON: raw})
		normalized = append(normalized, ev)
	}
	return inputs, normalized, nil
}
