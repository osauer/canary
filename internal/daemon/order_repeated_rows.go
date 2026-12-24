// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// timedRow is one retained order event: when it happened, and its other
// fields. A working order's acknowledgement and status come back unchanged
// again and again, and nearly all of a long journal is such repeats, so rows
// that differ only in their time share one body. Nothing is dropped: every
// event keeps its place and its time. A shared body is never edited.
type timedRow[T any] struct {
	at   time.Time
	body *T
}

// timedRowWindow is how many of the latest rows a new one is compared with.
// An acknowledgement and a status alternate, for a few orders at a time.
const timedRowWindow = 16

// appendTimedRow appends body, which carries no time, as it happened at.
func appendTimedRow[T any](rows []timedRow[T], at time.Time, body *T) []timedRow[T] {
	for i := len(rows) - 1; i >= max(0, len(rows)-timedRowWindow); i-- {
		if reflect.DeepEqual(rows[i].body, body) {
			body = rows[i].body
			break
		}
	}
	return append(rows, timedRow[T]{at: at, body: body})
}

func appendJournalRow(rows []timedRow[orderJournalEvent], ev orderJournalEvent) []timedRow[orderJournalEvent] {
	at := ev.At
	ev.At = time.Time{}
	return appendTimedRow(rows, at, &ev)
}

func journalEventOf(row timedRow[orderJournalEvent]) orderJournalEvent {
	ev := *row.body
	ev.At = row.at
	return ev
}

// journalEventsOf is the rows as the events they were made of. The caller
// owns the slice; what an event points to is shared.
func journalEventsOf(rows []timedRow[orderJournalEvent]) []orderJournalEvent {
	events := make([]orderJournalEvent, len(rows))
	for i, row := range rows {
		events[i] = journalEventOf(row)
	}
	return events
}

// orderEventRows is each order's events by its key, as retained rows.
type orderEventRows map[string][]timedRow[rpc.OrderEvent]

func appendOrderEventRow(rows []timedRow[rpc.OrderEvent], ev orderJournalEvent) []timedRow[rpc.OrderEvent] {
	event := orderEventFromJournal(ev)
	event.At = time.Time{}
	return appendTimedRow(rows, ev.At, &event)
}

// events returns one order's events, which the caller owns.
func (r orderEventRows) events(key string) []rpc.OrderEvent {
	rows := r[key]
	if rows == nil {
		return nil
	}
	out := make([]rpc.OrderEvent, len(rows))
	for i, row := range rows {
		out[i] = *row.body
		out[i].At = row.at
		out[i].Trail = cloneTrailSpec(out[i].Trail)
	}
	return out
}

// all returns every order's events, which the caller owns.
func (r orderEventRows) all() map[string][]rpc.OrderEvent {
	out := make(map[string][]rpc.OrderEvent, len(r))
	for key := range r {
		out[key] = r.events(key)
	}
	return out
}
