// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	ProposalStateKind    = "trade_proposals_current"
	ProposalEventType    = "trade_proposal_event"
	OpportunityStateKind = "opportunities_current"
	OpportunityEventType = "opportunity_event"
)

func ValidateCleanProposalDocument(doc corestore.StateDocument, exists bool) error {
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

func ValidateCleanOpportunityDocument(doc corestore.StateDocument, exists bool) error {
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

func WriteCleanAuthorityDocument(ctx context.Context, core *corestore.Store, kind string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope,
		Kind:     kind,
		JSON:     raw,
	}); err != nil {
		return fmt.Errorf("initialize clean %s: %w", kind, err)
	}
	return nil
}

func LoadProposalEvents(ctx context.Context, core *corestore.Store) ([]Event, error) {
	records, err := stateio.LoadAllEvents(ctx, core, ProposalEventType)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(records))
	for _, record := range records {
		var ev Event
		if err := json.Unmarshal(record.PayloadJSON, &ev); err != nil {
			return nil, fmt.Errorf("decode proposal event: %w", err)
		}
		if !EventValid(ev) || !ev.At.Equal(record.OccurredAt) {
			return nil, errors.New("proposal event row is malformed")
		}
		out = append(out, ev)
	}
	return out, nil
}

func LoadOpportunityEvents(ctx context.Context, core *corestore.Store) ([]OpportunityEvent, error) {
	records, err := stateio.LoadAllEvents(ctx, core, OpportunityEventType)
	if err != nil {
		return nil, err
	}
	out := make([]OpportunityEvent, 0, len(records))
	for _, record := range records {
		var ev OpportunityEvent
		if err := json.Unmarshal(record.PayloadJSON, &ev); err != nil {
			return nil, fmt.Errorf("decode opportunity event: %w", err)
		}
		if !OpportunityEventValid(ev) || !ev.At.Equal(record.OccurredAt) {
			return nil, errors.New("opportunity event row is malformed")
		}
		out = append(out, ev)
	}
	return out, nil
}
