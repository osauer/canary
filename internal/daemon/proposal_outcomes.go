// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

type proposalOutcomeStore struct {
	// now dates a mark that carries no time of its own.
	now func() time.Time

	core        *corestore.Store
	mu          sync.Mutex
	outcomeKeys map[string]struct{}
}

func (s *Server) installProposalOutcomeStore() {
	s.engines.proposalOutcomes = newProposalOutcomeStore(time.Now)
}

// newProposalOutcomeStore returns a store that refuses every mark until
// bindCore attaches it.
func newProposalOutcomeStore(now func() time.Time) *proposalOutcomeStore {
	return &proposalOutcomeStore{now: now}
}

// bindCore attaches the database and reads which marks it already holds, so
// that a mark is not recorded twice across a restart.
func (s *proposalOutcomeStore) bindCore(core *corestore.Store) error {
	s.core = core
	s.mu.Lock()
	defer s.mu.Unlock()
	keys, err := s.loadOutcomeKeysLocked()
	if err != nil {
		return err
	}
	s.outcomeKeys = keys
	return nil
}

func (s *proposalOutcomeStore) AppendMark(mark proposallog.Mark) error {
	if s == nil || s.core == nil {
		return fmt.Errorf("proposal outcome authority is not attached")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendMarkLocked(mark)
}

func (s *proposalOutcomeStore) appendMarkLocked(mark proposallog.Mark) error {
	if mark.At.IsZero() {
		mark.At = s.now().UTC()
	}
	if mark.MarkDate == "" {
		mark.MarkDate = mark.At.Format(time.DateOnly)
	}
	if mark.Version == 0 {
		mark.Version = proposallog.MarkVersion
	}
	if strings.TrimSpace(mark.State) == "" {
		return fmt.Errorf("proposal outcome state is required")
	}
	if strings.TrimSpace(mark.ProposalKey) == "" && strings.TrimSpace(mark.OrderRef) == "" && strings.TrimSpace(mark.PreviewTokenID) == "" {
		return fmt.Errorf("proposal outcome requires proposal_key, order_ref, or preview_token_id")
	}
	if s.outcomeKeys == nil {
		outcomeKeys, err := s.loadOutcomeKeysLocked()
		if err != nil {
			return err
		}
		s.outcomeKeys = outcomeKeys
	}
	identity := proposallog.MarkIdentity(mark)
	if _, seen := s.outcomeKeys[identity]; seen {
		return nil
	}
	data, err := json.Marshal(mark)
	if err != nil {
		return fmt.Errorf("marshal proposal outcome: %w", err)
	}
	key, err := stateio.CoreStoreEventKey(context.Background(), s.core, coreEventProposalOutcome, mark.At, data, 0)
	if err != nil {
		return err
	}
	if _, err := s.core.AppendEvents(context.Background(), []corestore.EventInput{{
		ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: coreEventProposalOutcome,
		Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
		OccurredAt: mark.At, PayloadJSON: data,
		Projection: corestore.EventProjection{ProposalOutcome: &corestore.ProposalOutcomeProjection{
			ProposalKey: proposallog.MarkSubject(mark), Revision: mark.Revision,
			Bucket: mark.Bucket, Symbol: mark.Symbol, SecType: mark.SecType,
			Action: mark.Action, State: mark.State,
		}},
	}}); err != nil {
		return fmt.Errorf("append proposal outcome to SQLite: %w", err)
	}
	s.outcomeKeys[identity] = struct{}{}
	return nil
}

func (s *proposalOutcomeStore) loadOutcomeKeysLocked() (map[string]struct{}, error) {
	out := map[string]struct{}{}
	events, err := stateio.LoadAllEvents(context.Background(), s.core, coreEventProposalOutcome)
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		var mark proposallog.Mark
		if err := json.Unmarshal(event.PayloadJSON, &mark); err != nil {
			return nil, fmt.Errorf("decode proposal outcome event %d: %w", event.EventSeq, err)
		}
		out[proposallog.MarkIdentity(mark)] = struct{}{}
	}
	return out, nil
}

// SessionSummary reports, for the most recent recorded session in the journal,
// how many distinct protection proposals were offered versus acted on. It reads
// the journal read-only and never mutates the append cache. "Offered" is any
// distinct proposal with a recorded outcome that day (marks are shadow-hold
// offers); "acted" is a proposal that was submitted or filled. A mark from a
// shadow-mode bucket keeps its baseline for the retrospective but is not an
// offer and does not count. Raw proposal identities are used only to count
// distinct subjects and never returned.
func (s *proposalOutcomeStore) SessionSummary() (offered, acted int, day string, ok bool, err error) {
	if s == nil || s.core == nil {
		return 0, 0, "", false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var marks []proposallog.Mark
	events, loadErr := stateio.LoadAllEvents(context.Background(), s.core, coreEventProposalOutcome)
	if loadErr != nil {
		return 0, 0, "", false, loadErr
	}
	for _, event := range events {
		var mark proposallog.Mark
		if json.Unmarshal(event.PayloadJSON, &mark) == nil {
			marks = append(marks, mark)
		}
	}
	offeredByDay := map[string]map[string]struct{}{}
	actedByDay := map[string]map[string]struct{}{}
	latest := ""
	for _, mark := range marks {
		subject := proposallog.MarkSubject(mark)
		if subject == "" || mark.MarkDate == "" || mark.Shadow {
			continue
		}
		if mark.MarkDate > latest {
			latest = mark.MarkDate
		}
		if offeredByDay[mark.MarkDate] == nil {
			offeredByDay[mark.MarkDate] = map[string]struct{}{}
			actedByDay[mark.MarkDate] = map[string]struct{}{}
		}
		offeredByDay[mark.MarkDate][subject] = struct{}{}
		if mark.State == proposallog.MarkSubmitted || mark.State == proposallog.MarkFilled {
			actedByDay[mark.MarkDate][subject] = struct{}{}
		}
	}
	if latest == "" {
		return 0, 0, "", false, nil
	}
	return len(offeredByDay[latest]), len(actedByDay[latest]), latest, true, nil
}
