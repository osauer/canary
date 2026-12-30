// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const historyKind = "data_health.diagnostics.v1"

// diagnosticVersion is written on every retained diagnostic record.
// A version 2 last_success was set only from a producer's source clock. An
// unversioned record may come from an earlier recorder that also advanced
// last_success on not-due and not-applicable verdicts; see
// legacyDiagnosticLastSuccess.
const diagnosticVersion = 2

var _ = corestore.StoredAs[[]diagnostic](historyKind)

type diagnostic struct {
	Version       int                        `json:"version,omitempty"`
	ID            string                     `json:"id"`
	FirstObserved time.Time                  `json:"first_observed"`
	LastSuccess   time.Time                  `json:"last_success,omitzero"`
	Transitions   []rpc.DataHealthTransition `json:"transitions"`
	Truncated     bool                       `json:"truncated,omitempty"`
}

// Restore diagnostic chronology only. No entitlement, current data mode,
// freshness, connector binding or check eligibility is restored from storage.
// borrowFeeReceipt is the newest receipt the borrow-fee authorities prove; it
// can corroborate a legacy record.
func (state *Ledger) LoadHistory(core *corestore.Store, borrowFeeReceipt time.Time, clock func() time.Time) {
	raw, ok, err := stateio.LoadMarketState(core, "data-health-diagnostics", historyKind)
	var records []diagnostic
	if err == nil && ok && (len(raw) > 2<<20 || json.Unmarshal(raw, &records) != nil || len(records) > 2048) {
		err = errors.New("invalid data health history")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if err != nil {
		state.historyUnavailable = true
		return
	}
	if state.observations == nil {
		state.observations = map[string]observation{}
	}
	now := clock()
	for _, record := range records {
		if record.ID == "" || isInstrument(record.ID) || len(record.ID) > 128 || len(record.Transitions) > historyLimit || record.FirstObserved.After(now) || record.LastSuccess.After(now) {
			continue
		}
		if record.Version != diagnosticVersion {
			record.LastSuccess = legacyDiagnosticLastSuccess(record.ID, record.LastSuccess, borrowFeeReceipt)
		}
		history := slices.Clone(record.Transitions)
		if len(history) > 0 && record.FirstObserved.Before(history[0].At) {
			record.Truncated = true
		}
		valid := true
		for _, h := range history {
			if historyReason(h.Reason) != h.Reason || len(h.State) > 32 || len(h.DataType) > 32 {
				valid = false
			}
		}
		if !valid {
			state.historyUnavailable = true
			continue
		}
		history = append(history, rpc.DataHealthTransition{At: now, State: "unknown", Reason: "daemon_restart_observation_gap"})
		history, truncated := retainHistory(history, now)
		row := rpc.DataSourceHealth{ID: record.ID, State: "unknown", Receiving: "Awaiting producer observation", FirstObserved: record.FirstObserved, LastSuccess: record.LastSuccess, History: history, HistoryTruncated: record.Truncated || truncated}
		state.observations[record.ID] = observation{row: row}
	}
	state.diagnosticRevision++
}

// legacyDiagnosticLastSuccess returns the last_success an unversioned record
// keeps. Such a record comes either from the receipt-only recorder before
// records were versioned or from an earlier recorder that set last_success to
// the check time of any row reported current or not due. Of the sources that
// recorder kept (account, positions, IBKR feeds and market-event rows), only
// the borrow-fee fallback reported that without a delivery: it answered "no
// exact held short stock" with status OK, as_of now and not due. Every other
// clock dates a real delivery, if by its observer, and is kept.
// events:borrow_fee keeps at most borrowFeeReceipt, the newest receipt its
// durable authorities prove, and nothing when they have never recorded one.
func legacyDiagnosticLastSuccess(id string, lastSuccess, borrowFeeReceipt time.Time) time.Time {
	if id == "events:borrow_fee" && borrowFeeReceipt.Before(lastSuccess) {
		return borrowFeeReceipt
	}
	return lastSuccess
}

// PersistHistory saves the diagnostic chronology when it changed. The save rule
// holds back one in which only receipt clocks moved: they are display and
// restart context, not a transition. A record may hold transitions older than
// a week until its source makes the next one; LoadHistory drops them.
func (state *Ledger) PersistHistory(ctx context.Context, core *corestore.Store, clock func() time.Time) {
	if core == nil {
		return
	}
	state.mu.Lock()
	revision := state.diagnosticRevision
	successRevision := state.successRevision
	now := clock()
	if revision == state.persistedDiagnosticRevision && successRevision == state.persistedSuccessRevision {
		state.mu.Unlock()
		return
	}
	records := make([]diagnostic, 0, len(state.observations))
	for id, o := range state.observations {
		if isInstrument(id) {
			continue
		}
		records = append(records, diagnostic{Version: diagnosticVersion, ID: id, FirstObserved: o.row.FirstObserved, LastSuccess: o.row.LastSuccess, Transitions: slices.Clone(o.row.History), Truncated: o.row.HistoryTruncated})
	}
	state.mu.Unlock()
	// One order for one set of records: another order would count as a change.
	slices.SortFunc(records, func(a, b diagnostic) int {
		return cmp.Or(a.FirstObserved.Compare(b.FirstObserved), strings.Compare(a.ID, b.ID))
	})
	raw, err := json.Marshal(records)
	if err == nil && len(raw) > 2<<20 {
		err = errors.New("data health history limit")
	}
	if err == nil {
		err = stateio.SaveMarketDocumentAt(ctx, core, now, "data-health-diagnostics", historyKind, raw)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.historyUnavailable = err != nil
	if err == nil {
		state.persistedDiagnosticRevision = revision
		state.persistedSuccessRevision = successRevision
	}
}
