// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A week of every source's transitions is some 200 KB, and some source changes
// state every few minutes of a day. The history is therefore saved once an hour,
// and what changed since stands in a small document of its own, saved at once.
// A start reads both. An orderly stop saves the history whole, so a build that
// knows only the history finds all of it; after a crash that build misses the
// transitions of up to an hour.
const (
	historyScope = "data-health-diagnostics"
	historyKind  = "data_health.diagnostics.v1"
	recentKind   = "data_health.recent.v1"
	// historyBytes bounds each of the two documents.
	historyBytes = 2 << 20
)

// diagnosticVersion is written on every retained diagnostic record.
// A version 2 last_success was set only from a producer's source clock. An
// unversioned record may come from an earlier recorder that also advanced
// last_success on not-due and not-applicable verdicts; see
// legacyDiagnosticLastSuccess.
const diagnosticVersion = 2

var (
	_ = corestore.StoredAs[[]diagnostic](historyKind)
	_ = corestore.StoredAs[recentTransitions](recentKind)
)

// recentTransitions are, by source, the transitions since the history was
// saved. Those of an older history may stand here still: a start skips what
// the history has.
type recentTransitions struct {
	Transitions map[string][]rpc.DataHealthTransition `json:"transitions"`
}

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
	raw, ok, err := stateio.LoadMarketState(core, historyScope, historyKind)
	var records []diagnostic
	if err == nil && ok && (len(raw) > historyBytes || json.Unmarshal(raw, &records) != nil || len(records) > 2048) {
		err = errors.New("invalid data health history")
	}
	recent, recentErr := loadRecent(core)
	state.mu.Lock()
	defer state.mu.Unlock()
	if err != nil {
		state.historyUnavailable = true
		return
	}
	if state.observations == nil {
		state.observations = map[string]observation{}
	}
	if state.recent == nil {
		state.recent = map[string][]rpc.DataHealthTransition{}
	}
	state.historyUnavailable = recentErr != nil
	now := clock()
	for _, record := range records {
		if record.ID == "" || isInstrument(record.ID) || len(record.ID) > 128 || len(record.Transitions) > historyLimit || record.FirstObserved.After(now) || record.LastSuccess.After(now) {
			continue
		}
		if record.Version != diagnosticVersion {
			record.LastSuccess = legacyDiagnosticLastSuccess(record.ID, record.LastSuccess, borrowFeeReceipt)
		}
		missing := missingTransitions(recent[record.ID], record.Transitions, now)
		history := slices.Concat(record.Transitions, missing)
		slices.SortStableFunc(history, func(a, b rpc.DataHealthTransition) int { return a.At.Compare(b.At) })
		if len(history) > 0 && record.FirstObserved.Before(history[0].At) {
			record.Truncated = true
		}
		valid := true
		for _, h := range history {
			if !validTransition(h) {
				valid = false
			}
		}
		if !valid {
			state.historyUnavailable = true
			continue
		}
		gap := rpc.DataHealthTransition{At: now, State: "unknown", Reason: "daemon_restart_observation_gap"}
		history = append(history, gap)
		state.recent[record.ID] = append(missing, gap)
		history, truncated := retainHistory(history, now)
		row := rpc.DataSourceHealth{ID: record.ID, State: "unknown", Receiving: "Awaiting producer observation", FirstObserved: record.FirstObserved, LastSuccess: record.LastSuccess, History: history, HistoryTruncated: record.Truncated || truncated}
		state.observations[record.ID] = observation{row: row}
	}
	state.diagnosticRevision++
}

// loadRecent reads the transitions saved since the stored history was.
func loadRecent(core *corestore.Store) (map[string][]rpc.DataHealthTransition, error) {
	raw, ok, err := stateio.LoadMarketState(core, historyScope, recentKind)
	if err != nil || !ok {
		return nil, err
	}
	var recent recentTransitions
	if len(raw) > historyBytes || json.Unmarshal(raw, &recent) != nil {
		return nil, errors.New("invalid recent data health transitions")
	}
	return recent.Transitions, nil
}

// missingTransitions are the usable transitions of recent that history lacks.
func missingTransitions(recent, history []rpc.DataHealthTransition, now time.Time) []rpc.DataHealthTransition {
	return slices.DeleteFunc(slices.Clone(recent), func(h rpc.DataHealthTransition) bool {
		return h.At.After(now) || h.At.Before(now.Add(-historyAge)) || !validTransition(h) || hasTransition(history, h)
	})
}

func validTransition(h rpc.DataHealthTransition) bool {
	return historyReason(h.Reason) == h.Reason && len(h.State) <= 32 && len(h.DataType) <= 32
}

func hasTransition(history []rpc.DataHealthTransition, h rpc.DataHealthTransition) bool {
	return slices.ContainsFunc(history, func(other rpc.DataHealthTransition) bool {
		return other.At.Equal(h.At) && other.State == h.State && other.DataType == h.DataType && other.Reason == h.Reason
	})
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

// PersistHistory saves the diagnostic chronology when it changed: a transition
// at once, in the small document of the recent ones, and the whole history at
// the pace of its save rule. A record may hold transitions older than a week
// until its source makes the next one; LoadHistory drops them.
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
	recent := recentTransitions{Transitions: map[string][]rpc.DataHealthTransition{}}
	for id, transitions := range state.recent {
		recent.Transitions[id] = slices.Clone(transitions)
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
	whole, err := saveHistory(ctx, core, now, records)
	if err == nil && !whole && len(recent.Transitions) > 0 {
		err = saveRecent(ctx, core, recent)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.historyUnavailable = err != nil
	if err == nil && whole {
		for id, saved := range recent.Transitions {
			state.recent[id] = slices.DeleteFunc(state.recent[id], func(h rpc.DataHealthTransition) bool { return hasTransition(saved, h) })
			if len(state.recent[id]) == 0 {
				delete(state.recent, id)
			}
		}
	}
	if err == nil {
		state.persistedDiagnosticRevision = revision
		state.persistedSuccessRevision = successRevision
	}
}

// saveHistory saves records under their save rule and reports whether the
// store has them now, or keeps an older history until the next save.
func saveHistory(ctx context.Context, core *corestore.Store, now time.Time, records []diagnostic) (whole bool, err error) {
	raw, err := json.Marshal(records)
	if err != nil {
		return false, err
	}
	if len(raw) > historyBytes {
		return false, errors.New("data health history limit")
	}
	if err := stateio.SaveMarketDocumentAt(ctx, core, now, historyScope, historyKind, raw); err != nil {
		return false, err
	}
	_, digest, ok, err := core.StateDocumentDigest(ctx, historyScope, historyKind)
	return ok && digest == sha256.Sum256(raw), err
}

func saveRecent(ctx context.Context, core *corestore.Store, recent recentTransitions) error {
	raw, err := json.Marshal(recent)
	if err != nil {
		return err
	}
	if len(raw) > historyBytes {
		return errors.New("recent data health transitions limit")
	}
	return stateio.SaveMarketDocument(ctx, core, historyScope, recentKind, raw)
}
