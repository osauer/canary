// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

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
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	proposalStateKind    = "trade_proposals_current"
	proposalEventType    = "trade_proposal_event"
	opportunityStateKind = "opportunities_current"
	opportunityEventType = "opportunity_event"
)

var _ = corestore.StoredAs[rpc.OpportunitySnapshot](opportunityStateKind)

func validateCleanProposalDocument(doc corestore.StateDocument, exists bool) error {
	if !exists {
		return nil
	}
	var snap rpc.TradeProposalSnapshot
	if err := json.Unmarshal(doc.JSON, &snap); err != nil {
		return fmt.Errorf("decode clean proposal state: %w", err)
	}
	if !proposalsClean(snap) {
		return errors.New("clean proposal authority contains a non-empty or malformed current snapshot")
	}
	return nil
}

func validateCleanOpportunityDocument(doc corestore.StateDocument, exists bool) error {
	if !exists {
		return nil
	}
	var snap rpc.OpportunitySnapshot
	if err := json.Unmarshal(doc.JSON, &snap); err != nil {
		return fmt.Errorf("decode clean opportunity state: %w", err)
	}
	if !opportunitiesClean(snap) {
		return errors.New("clean opportunity authority contains a non-empty or malformed current snapshot")
	}
	return nil
}

func writeCleanAuthorityDocument(ctx context.Context, core *corestore.Store, now time.Time, kind string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := core.SaveStateDocument(ctx, now, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope,
		Kind:     kind,
		JSON:     raw,
	}); err != nil {
		return fmt.Errorf("initialize clean %s: %w", kind, err)
	}
	return nil
}

func loadProposalEvents(ctx context.Context, core *corestore.Store) ([]Event, error) {
	records, err := stateio.LoadAllEvents(ctx, core, proposalEventType)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(records))
	for _, record := range records {
		var ev Event
		if err := json.Unmarshal(record.PayloadJSON, &ev); err != nil {
			return nil, fmt.Errorf("decode proposal event: %w", err)
		}
		if !eventValid(ev) || !ev.At.Equal(record.OccurredAt) {
			return nil, errors.New("proposal event row is malformed")
		}
		out = append(out, ev)
	}
	return out, nil
}

func loadOpportunityEvents(ctx context.Context, core *corestore.Store) ([]OpportunityEvent, error) {
	records, err := stateio.LoadAllEvents(ctx, core, opportunityEventType)
	if err != nil {
		return nil, err
	}
	out := make([]OpportunityEvent, 0, len(records))
	for _, record := range records {
		var ev OpportunityEvent
		if err := json.Unmarshal(record.PayloadJSON, &ev); err != nil {
			return nil, fmt.Errorf("decode opportunity event: %w", err)
		}
		if !opportunityEventValid(ev) || !ev.At.Equal(record.OccurredAt) {
			return nil, errors.New("opportunity event row is malformed")
		}
		out = append(out, ev)
	}
	return out, nil
}

type Proposals struct {
	// now dates an event that carries no time of its own.
	now func() time.Time

	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	events   []Event
}

type Opportunities struct {
	// now dates an event that carries no time of its own.
	now func() time.Time

	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	events   []OpportunityEvent
}

// NewProposals returns a store on core, or one that refuses every write
// until BindCore attaches it when core is nil.
func NewProposals(core *corestore.Store, now func() time.Time) *Proposals {
	return &Proposals{core: core, now: now}
}

// NewOpportunities returns a store that refuses every write until BindCore
// attaches it.
func NewOpportunities(now func() time.Time) *Opportunities {
	return &Opportunities{now: now}
}

// WithCore runs fn on the attached database, nil before the attachment, under
// the store's lock: nothing else of this store is written between what fn
// reads and what it writes.
func (s *Proposals) WithCore(fn func(core *corestore.Store) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s.core)
}

// InitializeEmpty establishes the new semantic
// epoch for proposals and opportunities in an unpublished daemon.db. These
// derived surfaces intentionally do not import their legacy JSON snapshots or
// JSONL histories: the first authoritative generation starts empty.
//
// The caller publishes the database only after this initializer and the
// database integrity/backup checks succeed. Existing rows are accepted only
// when they are the same clean empty epoch, which makes a retried cutover safe
// without permitting a partial or already-live database to masquerade as new.
func InitializeEmpty(ctx context.Context, core *corestore.Store, now time.Time) error {
	if core == nil {
		return fmt.Errorf("proposal/opportunity SQLite authority is unavailable")
	}
	proposalDoc, proposalExists, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposalStateKind)
	if err != nil {
		return fmt.Errorf("inspect clean proposal authority: %w", err)
	}
	opportunityDoc, opportunityExists, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, opportunityStateKind)
	if err != nil {
		return fmt.Errorf("inspect clean opportunity authority: %w", err)
	}
	if err := validateCleanProposalDocument(proposalDoc, proposalExists); err != nil {
		return err
	}
	if err := validateCleanOpportunityDocument(opportunityDoc, opportunityExists); err != nil {
		return err
	}
	if events, err := stateio.LoadAllEvents(ctx, core, proposalEventType); err != nil {
		return fmt.Errorf("inspect clean proposal events: %w", err)
	} else if len(events) != 0 {
		return fmt.Errorf("clean proposal authority already has %d events", len(events))
	}
	if events, err := stateio.LoadAllEvents(ctx, core, opportunityEventType); err != nil {
		return fmt.Errorf("inspect clean opportunity events: %w", err)
	} else if len(events) != 0 {
		return fmt.Errorf("clean opportunity authority already has %d events", len(events))
	}
	if !proposalExists {
		if err := writeCleanAuthorityDocument(ctx, core, now, proposalStateKind, EmptyProposals(now)); err != nil {
			return err
		}
	}
	if !opportunityExists {
		if err := writeCleanAuthorityDocument(ctx, core, now, opportunityStateKind, EmptyOpportunities(now)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Proposals) BindCore(ctx context.Context, core *corestore.Store) (rpc.TradeProposalSnapshot, []Event, error) {
	if s == nil || core == nil {
		return rpc.TradeProposalSnapshot{}, nil, errors.New("proposal store is not attached")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, proposalStateKind)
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
	if !ProposalsValid(snap) {
		return snap, nil, errors.New("proposal state row is malformed")
	}
	events, err := loadProposalEvents(ctx, core)
	if err != nil {
		return snap, nil, err
	}
	s.mu.Lock()
	s.core, s.events = core, append([]Event(nil), events...)
	s.revision = doc.Revision
	s.mu.Unlock()
	return snap, events, nil
}

func (s *Opportunities) BindCore(ctx context.Context, core *corestore.Store) (rpc.OpportunitySnapshot, []OpportunityEvent, error) {
	if s == nil || core == nil {
		return rpc.OpportunitySnapshot{}, nil, errors.New("opportunity store is not attached")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, opportunityStateKind)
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
	if !opportunitiesValid(snap) {
		return snap, nil, errors.New("opportunity state row is malformed")
	}
	events, err := loadOpportunityEvents(ctx, core)
	if err != nil {
		return snap, nil, err
	}
	s.mu.Lock()
	s.core, s.events = core, append([]OpportunityEvent(nil), events...)
	s.revision = doc.Revision
	s.mu.Unlock()
	return snap, events, nil
}

// SaveCurrentWithEvents stores the proposals, and in the same transaction the
// events that must land with them. Every call writes: the engine holds back a
// refresh that is not due before it comes here (ProposalsDigest).
func (s *Proposals) SaveCurrentWithEvents(ctx context.Context, snap rpc.TradeProposalSnapshot, events []Event) error {
	// LoadedFromState describes this process's adapter cache, not the durable
	// proposal document. It is restored only after a successful attach.
	snap.LoadedFromState = false
	// The recorded sweep decisions have a document of their own, saved before
	// this one and as large as all the proposals. The engine reads them back
	// from there when it attaches.
	if sweep := snap.CashSweep; sweep != nil && sweep.TraceState == "recorded" {
		stored := *sweep
		stored.DecisionTrace = nil
		snap.CashSweep = &stored
	}
	if !ProposalsValid(snap) {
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
	events = append([]Event(nil), events...)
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
	update := corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: proposalStateKind, ExpectedRevision: s.revision, JSON: raw}
	var saved corestore.StateDocument
	if len(inputs) == 0 {
		saved, err = s.core.SaveStateDocument(ctx, snap.AsOf, update)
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

// SaveCurrent saves the opportunities under their rule in
// corestore/save_rules.go: one that differs from the stored list only in when
// it was read waits, anything else is stored at once.
func (s *Opportunities) SaveCurrent(ctx context.Context, snap rpc.OpportunitySnapshot) error {
	snap.LoadedFromState = false
	if !opportunitiesValid(snap) {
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
	saved, err := s.core.SaveStateDocument(ctx, snap.AsOf, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: opportunityStateKind, ExpectedRevision: s.revision, JSON: raw})
	if err != nil {
		return err
	}
	s.revision = saved.Revision
	return nil
}

func (s *Proposals) LoadCurrent() (rpc.TradeProposalSnapshot, error) {
	if s == nil {
		return rpc.TradeProposalSnapshot{}, errors.New("proposal store is not attached")
	}
	s.mu.Lock()
	core := s.core
	s.mu.Unlock()
	if core == nil {
		return rpc.TradeProposalSnapshot{}, errors.New("proposal store is not attached")
	}
	doc, ok, err := core.GetStateDocument(context.Background(), stateio.DaemonStateScope, proposalStateKind)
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
	if !ProposalsValid(snap) {
		return snap, errors.New("proposal state row is malformed")
	}
	return snap, nil
}

func (s *Proposals) AppendEvent(ev Event) error {
	return s.appendEvent(context.Background(), ev)
}

func (s *Opportunities) AppendEvent(ev OpportunityEvent) error {
	return s.appendEvent(context.Background(), ev)
}

func (s *Proposals) appendEvent(ctx context.Context, ev Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("proposal store is not attached")
	}
	inputs, normalized, err := s.eventInputs(ctx, []Event{ev})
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

func (s *Opportunities) appendEvent(ctx context.Context, ev OpportunityEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("opportunity store is not attached")
	}
	inputs, normalized, err := s.eventInputs(ctx, []OpportunityEvent{ev})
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

// EventsSince returns the events at or after since, oldest first.
func (s *Proposals) EventsSince(since time.Time) []Event {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Event
	for _, ev := range s.events {
		if !ev.At.Before(since) {
			out = append(out, ev)
		}
	}
	return out
}

func (s *Proposals) FindSubmittedEvent(orderRef, tokenID string) (Event, bool, error) {
	if s == nil {
		return Event{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return Event{}, false, errors.New("proposal store is not attached")
	}
	orderRef, tokenID = strings.TrimSpace(orderRef), strings.TrimSpace(tokenID)
	if orderRef == "" && tokenID == "" {
		return Event{}, false, nil
	}
	for _, ev := range slices.Backward(s.events) {

		if ev.Type == "submitted" && (orderRef != "" && ev.OrderRef == orderRef || tokenID != "" && ev.PreviewTokenID == tokenID) {
			return ev, true, nil
		}
	}
	return Event{}, false, nil
}

func (s *Proposals) eventInputs(ctx context.Context, events []Event) ([]corestore.EventInput, []Event, error) {
	inputs := make([]corestore.EventInput, 0, len(events))
	normalized := make([]Event, 0, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = s.now().UTC()
		}
		if ev.Version == 0 {
			ev.Version = eventVersion
		}
		if !eventValid(ev) {
			return nil, nil, errors.New("proposal event is malformed")
		}
		if !operationalEvent(ev.Type) {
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
		inputs = append(inputs, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: proposalEventType, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: ev.At, PayloadJSON: raw})
		normalized = append(normalized, ev)
	}
	return inputs, normalized, nil
}

func (s *Opportunities) eventInputs(ctx context.Context, events []OpportunityEvent) ([]corestore.EventInput, []OpportunityEvent, error) {
	inputs := make([]corestore.EventInput, 0, len(events))
	normalized := make([]OpportunityEvent, 0, len(events))
	for i, ev := range events {
		if ev.At.IsZero() {
			ev.At = s.now().UTC()
		}
		if ev.Version == 0 {
			ev.Version = 1
		}
		if !opportunityEventValid(ev) {
			return nil, nil, errors.New("opportunity event is malformed")
		}
		if !operationalOpportunityEvent(ev.Type) {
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
		inputs = append(inputs, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: opportunityEventType, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: ev.At, PayloadJSON: raw})
		normalized = append(normalized, ev)
	}
	return inputs, normalized, nil
}
