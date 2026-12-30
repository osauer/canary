// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// This validity dates the health observation, not the market price. Native
// producer freshness and source clocks remain separate and are never extended.
const ObservationValidity = time.Minute
const FeedValidity = 5 * time.Minute
const historyAge = 7 * 24 * time.Hour
const historyLimit = 128

type observation struct {
	row     rpc.DataSourceHealth
	session broker.Session
	binding broker.SessionBinding
	broker  bool
}

// Ledger is what the daemon remembers of its data sources, the reports built
// from it and the state of the last check. The zero value is empty and ready.
type Ledger struct {
	mu sync.Mutex
	// +checklocks:mu
	observations map[string]observation
	// recent has the transitions the stored history does not have yet.
	// +checklocks:mu
	recent map[string][]rpc.DataHealthTransition
	// +checklocks:mu
	checkResult rpc.DataCheckResult
	// +checklocks:mu
	wake chan struct{}
	// +checklocks:mu
	diagnosticRevision uint64
	// LastSuccess-only changes; persisted on a slower clock
	// +checklocks:mu
	successRevision uint64
	// +checklocks:mu
	feedObservations map[string]map[string]observation
	// +checklocks:mu
	reports map[string]rpc.DataHealthResult
	// +checklocks:mu
	latest rpc.DataHealthResult
	// +checklocks:mu
	persistedDiagnosticRevision uint64
	// +checklocks:mu
	persistedSuccessRevision uint64
	// +checklocks:mu
	historyUnavailable bool
	// +checklocks:mu
	historyProbedAt time.Time
}

// record keeps one source's latest observation and the transition it made.
// An observation bound to a broker session ends with that session.
func (state *Ledger) record(row rpc.DataSourceHealth, session broker.Session, binding broker.SessionBinding, bound bool, observedAt time.Time) {
	if row.ID == "" || isInstrument(row.ID) {
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.observations == nil {
		state.observations = make(map[string]observation)
	}
	previous, found := state.observations[row.ID]
	if len(state.observations) >= 2048 && !found {
		return
	} // The fixed source catalogue still lists unobserved services as unknown.
	row.FirstObserved = previous.row.FirstObserved
	// Only actual producer clocks establish successful receipt. Not-due and
	// not-relevant verdicts must not renew that history on every read; their
	// producers report no source clock unless something was delivered.
	if previous.row.LastSuccess.After(row.LastSuccess) {
		row.LastSuccess = previous.row.LastSuccess
	}
	row.History = slices.Clone(previous.row.History)
	row.HistoryTruncated = previous.row.HistoryTruncated
	if row.FirstObserved.IsZero() {
		row.FirstObserved = observedAt
	}
	if row.ReceivedAt.After(row.LastSuccess) && !row.ReceivedAt.After(row.CheckedAt) {
		row.LastSuccess = row.ReceivedAt
	}
	if row.LastSuccess != previous.row.LastSuccess {
		// A receipt clock moves on nearly every check; on its own it is
		// persisted at the pace of its save rule, not every 30 s.
		state.successRevision++
	}
	if !found || condition(row) != condition(previous.row) {
		reason := ""
		if row.Failure != nil {
			reason = row.Failure.Code
		} else if row.Access != nil {
			reason = row.Access.Reason
		} else if row.Usability == "blocked" || row.Usability == "limited" {
			reason = "analytics_" + row.Usability
		}
		state.diagnosticRevision++
		transition := rpc.DataHealthTransition{At: observedAt, State: row.State, DataType: row.DataType, Reason: historyReason(reason)}
		row.History = append(row.History, transition)
		if state.recent == nil {
			state.recent = map[string][]rpc.DataHealthTransition{}
		}
		state.recent[row.ID] = append(state.recent[row.ID], transition)
		// Only here do old transitions leave the ledger. Age alone is no news of
		// a source, and each would cost a save of its own a week after it
		// happened. Every read leaves them out by itself.
		var truncated bool
		row.History, truncated = retainHistory(row.History, observedAt)
		row.HistoryTruncated = row.HistoryTruncated || truncated
	}
	state.observations[row.ID] = observation{row: row, session: session, binding: binding, broker: bound}
}

func condition(row rpc.DataSourceHealth) string {
	code := ""
	if row.Failure != nil {
		code = row.Failure.Code
	}
	access := ""
	if row.Access != nil {
		access = fmt.Sprintf("%d:%s", row.Access.Code, row.Access.Reason)
	}
	return row.State + "|" + row.DataType + "|" + code + "|" + access + "|" + row.Availability + "|" + row.CadenceState + "|" + row.Applicability + "|" + row.Usability
}

func historyReason(reason string) string {
	if len(reason) > 64 {
		return "unclassified_source_failure"
	}
	for _, ch := range reason {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '_' || ch == ':' || ch == '-') {
			return "unclassified_source_failure"
		}
	}
	return reason
}

func retainHistory(history []rpc.DataHealthTransition, now time.Time) ([]rpc.DataHealthTransition, bool) {
	before := len(history)
	cutoff := now.Add(-historyAge)
	history = slices.DeleteFunc(history, func(h rpc.DataHealthTransition) bool { return h.At.IsZero() || h.At.Before(cutoff) || h.At.After(now) })
	if len(history) > historyLimit {
		history = history[len(history)-historyLimit:]
	}
	return history, len(history) != before
}

// Observed is the source's last observation as it reads at now: unknown once
// its session or its own lifetime has ended.
func (state *Ledger) Observed(id string, now time.Time) (rpc.DataSourceHealth, bool) {
	state.mu.Lock()
	o, ok := state.observations[id]
	state.mu.Unlock()
	if !ok {
		return rpc.DataSourceHealth{}, false
	}
	row := o.row
	if o.broker && (o.session == nil || !o.session.Current(o.binding) || o.session.Health().BackendDown) {
		row.State, row.Receiving = "unknown", "Previous session observation"
		row.Detail = "Current availability is unverified after a broker session change. Previous observations are diagnostic history."
		row.ProblemIDs = nil
		row.Action = "Awaiting current-session producer check"
		row.Availability, row.Usability = "unknown", ""
		row.UsabilityReason = ""
	} else if !row.ValidUntil.IsZero() && !now.Before(row.ValidUntil) {
		row.State, row.Receiving = "unknown", "Last observation expired"
		row.Detail = "No current producer observation. Historical data mode and failure do not establish current availability."
		row.ProblemIDs = nil
		row.Availability, row.Usability = "unknown", ""
		row.UsabilityReason = ""
	}
	var truncated bool
	row.History, truncated = retainHistory(slices.Clone(row.History), now)
	row.HistoryTruncated = row.HistoryTruncated || truncated
	return row, true
}

// HistoryLost reports that the diagnostic chronology could not be kept.
func (state *Ledger) HistoryLost() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.historyUnavailable
}

// RecordRetained records the diagnostic state of a row whose owner exposes a
// retained snapshot, and fills the row's chronology from the ledger.
func (state *Ledger) RecordRetained(row *rpc.DataSourceHealth, observedAt time.Time) {
	state.record(*row, nil, broker.SessionBinding{}, false, observedAt)
	state.mu.Lock()
	history := state.observations[row.ID].row
	row.FirstObserved, row.LastSuccess = history.FirstObserved, history.LastSuccess
	var truncated bool
	row.History, truncated = retainHistory(slices.Clone(history.History), observedAt)
	row.HistoryTruncated = history.HistoryTruncated || truncated
	state.mu.Unlock()
}
