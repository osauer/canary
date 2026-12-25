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
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	proposalOutcomeFileVersion = 1

	proposalOutcomeStateSubmitted = "submitted"
	proposalOutcomeStateFilled    = "filled"
	proposalOutcomeStateMarked    = "marked"
)

type proposalOutcomeStore struct {
	core        *corestore.Store
	mu          sync.Mutex
	outcomeKeys map[string]struct{}
}

type proposalOutcomeMark struct {
	Version            int                                 `json:"version"`
	At                 time.Time                           `json:"at"`
	MarkDate           string                              `json:"mark_date"`
	State              string                              `json:"state"`
	ProposalKey        string                              `json:"proposal_key,omitempty"`
	Revision           string                              `json:"revision,omitempty"`
	Bucket             string                              `json:"bucket,omitempty"`
	Symbol             string                              `json:"symbol,omitempty"`
	SecType            string                              `json:"sec_type,omitempty"`
	Action             string                              `json:"action,omitempty"`
	Quantity           float64                             `json:"quantity,omitempty"`
	OrderRef           string                              `json:"order_ref,omitempty"`
	PreviewTokenID     string                              `json:"preview_token_id,omitempty"`
	ExecID             string                              `json:"exec_id,omitempty"`
	PolicyID           string                              `json:"policy_id,omitempty"`
	PolicyVersion      int                                 `json:"policy_version,omitempty"`
	PolicyFingerprint  rpc.Fingerprint                     `json:"policy_fingerprint,omitzero"`
	SourceFingerprints rpc.TradeProposalSourceFingerprints `json:"source_fingerprints,omitzero"`
	BaselinePrice      float64                             `json:"baseline_price,omitempty"`
	MarkPrice          float64                             `json:"mark_price,omitempty"`
	AvgFillPrice       float64                             `json:"avg_fill_price,omitempty"`
	ExecutionPnL       float64                             `json:"execution_pnl,omitempty"`
	BenchmarkSymbol    string                              `json:"benchmark_symbol,omitempty"`
	Message            string                              `json:"message,omitempty"`
	// Shadow marks a row generated under a shadow-mode bucket: the mark keeps
	// the baseline for a retrospective, but the row was never offered.
	Shadow bool `json:"shadow,omitempty"`
}

func (s *Server) installProposalOutcomeStore() {
	s.engines.proposalOutcomes = &proposalOutcomeStore{}
}

func (s *proposalOutcomeStore) AppendMark(mark proposalOutcomeMark) error {
	if s == nil || s.core == nil {
		return fmt.Errorf("proposal outcome authority is not attached")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendMarkLocked(mark)
}

func (s *proposalOutcomeStore) appendMarkLocked(mark proposalOutcomeMark) error {
	if mark.At.IsZero() {
		mark.At = time.Now().UTC()
	}
	if mark.MarkDate == "" {
		mark.MarkDate = mark.At.Format(time.DateOnly)
	}
	if mark.Version == 0 {
		mark.Version = proposalOutcomeFileVersion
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
	identity := proposalOutcomeIdentity(mark)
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
			ProposalKey: proposalOutcomeSubject(mark), Revision: mark.Revision,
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
		var mark proposalOutcomeMark
		if err := json.Unmarshal(event.PayloadJSON, &mark); err != nil {
			return nil, fmt.Errorf("decode proposal outcome event %d: %w", event.EventSeq, err)
		}
		out[proposalOutcomeIdentity(mark)] = struct{}{}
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
	var marks []proposalOutcomeMark
	events, loadErr := stateio.LoadAllEvents(context.Background(), s.core, coreEventProposalOutcome)
	if loadErr != nil {
		return 0, 0, "", false, loadErr
	}
	for _, event := range events {
		var mark proposalOutcomeMark
		if json.Unmarshal(event.PayloadJSON, &mark) == nil {
			marks = append(marks, mark)
		}
	}
	offeredByDay := map[string]map[string]struct{}{}
	actedByDay := map[string]map[string]struct{}{}
	latest := ""
	for _, mark := range marks {
		subject := proposalOutcomeSubject(mark)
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
		if mark.State == proposalOutcomeStateSubmitted || mark.State == proposalOutcomeStateFilled {
			actedByDay[mark.MarkDate][subject] = struct{}{}
		}
	}
	if latest == "" {
		return 0, 0, "", false, nil
	}
	return len(offeredByDay[latest]), len(actedByDay[latest]), latest, true, nil
}

// proposalOutcomeSubject is a stable per-proposal identity used only for
// distinct-count aggregation. It never reaches any wire contract.
func proposalOutcomeSubject(mark proposalOutcomeMark) string {
	if key := strings.TrimSpace(mark.ProposalKey); key != "" {
		return key
	}
	if ref := strings.TrimSpace(mark.OrderRef); ref != "" {
		return "order:" + ref
	}
	return strings.TrimSpace(mark.PreviewTokenID)
}

func proposalOutcomeIdentity(mark proposalOutcomeMark) string {
	return strings.Join([]string{
		strings.TrimSpace(mark.ProposalKey),
		strings.TrimSpace(mark.MarkDate),
		strings.TrimSpace(mark.State),
		strings.TrimSpace(mark.OrderRef),
		strings.TrimSpace(mark.PreviewTokenID),
		strings.TrimSpace(mark.ExecID),
	}, "|")
}

func proposalOutcomeSubmitted(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult, place *rpc.OrderPlaceResult, at time.Time) proposalOutcomeMark {
	var orderRef, tokenID string
	var baseline float64
	var qty float64
	if preview != nil {
		orderRef = preview.Draft.OrderRef
		tokenID = preview.PreviewTokenID
		baseline = preview.Draft.LimitPrice
		qty = float64(preview.Draft.Quantity)
	}
	if place != nil {
		if place.OrderRef != "" {
			orderRef = place.OrderRef
		}
		if place.PreviewTokenID != "" {
			tokenID = place.PreviewTokenID
		}
		if qty == 0 {
			qty = float64(place.Draft.Quantity)
		}
	}
	return proposalOutcomeMark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              proposalOutcomeStateSubmitted,
		ProposalKey:        prop.Key,
		Revision:           prop.Revision,
		Bucket:             prop.Bucket,
		Symbol:             prop.Symbol,
		SecType:            prop.SecType,
		Action:             prop.Action,
		Quantity:           qty,
		OrderRef:           orderRef,
		PreviewTokenID:     tokenID,
		PolicyID:           prop.PolicyID,
		PolicyVersion:      prop.PolicyVersion,
		PolicyFingerprint:  prop.PolicyFingerprint,
		SourceFingerprints: prop.SourceFingerprints,
		BaselinePrice:      baseline,
		BenchmarkSymbol:    "SPY",
		Message:            "proposal submitted; daily shadow-hold marks will be recorded",
	}
}

func proposalOutcomeMarked(prop rpc.TradeProposal, at time.Time) proposalOutcomeMark {
	markPrice := 0.0
	if prop.LimitPrice != nil {
		markPrice = *prop.LimitPrice
	}
	return proposalOutcomeMark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              proposalOutcomeStateMarked,
		ProposalKey:        prop.Key,
		Revision:           prop.Revision,
		Bucket:             prop.Bucket,
		Symbol:             prop.Symbol,
		SecType:            prop.SecType,
		Action:             prop.Action,
		Quantity:           float64(prop.Quantity),
		PolicyID:           prop.PolicyID,
		PolicyVersion:      prop.PolicyVersion,
		PolicyFingerprint:  prop.PolicyFingerprint,
		SourceFingerprints: prop.SourceFingerprints,
		BaselinePrice:      markPrice,
		MarkPrice:          markPrice,
		BenchmarkSymbol:    "SPY",
		Shadow:             prop.Shadow,
		Message:            "daily shadow-hold proposal mark",
	}
}

func proposalOutcomeFilledFromJournal(ev orderbook.OrderJournalEvent, submitted proposalEvent, at time.Time) proposalOutcomeMark {
	qty := ev.Filled
	if qty == 0 {
		qty = ev.Quantity
	}
	executionPnL := 0.0
	if ev.AvgFillPrice > 0 && ev.LimitPrice > 0 && qty != 0 {
		switch strings.ToUpper(ev.Action) {
		case rpc.OrderActionSell:
			executionPnL = (ev.AvgFillPrice - ev.LimitPrice) * qty * float64(max(ev.Multiplier, 1))
		case rpc.OrderActionBuy:
			executionPnL = (ev.LimitPrice - ev.AvgFillPrice) * qty * float64(max(ev.Multiplier, 1))
		}
	}
	return proposalOutcomeMark{
		At:                 at,
		MarkDate:           at.Format(time.DateOnly),
		State:              proposalOutcomeStateFilled,
		ProposalKey:        submitted.Key,
		Revision:           submitted.Revision,
		Bucket:             submitted.Bucket,
		Symbol:             ev.Symbol,
		SecType:            ev.SecType,
		Action:             ev.Action,
		Quantity:           qty,
		OrderRef:           ev.OrderRef,
		PreviewTokenID:     ev.PreviewTokenID,
		ExecID:             ev.ExecID,
		PolicyID:           submitted.PolicyID,
		PolicyVersion:      submitted.PolicyVersion,
		PolicyFingerprint:  submitted.PolicyFingerprint,
		SourceFingerprints: submitted.SourceFingerprints,
		BaselinePrice:      ev.LimitPrice,
		AvgFillPrice:       ev.AvgFillPrice,
		ExecutionPnL:       executionPnL,
		BenchmarkSymbol:    "SPY",
		Message:            "proposal order fill observed from order journal lifecycle",
	}
}
