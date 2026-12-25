// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"iter"
	"reflect"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// TimedRow is one retained order event: when it happened, and its other
// fields. A working order's acknowledgement and status come back unchanged
// again and again, and nearly all of a long journal is such repeats, so rows
// that differ only in their time share one body. Nothing is dropped: every
// event keeps its place and its time. A shared body is never edited.
type TimedRow[T any] struct {
	at   time.Time
	Body *T
}

// timedRowWindow is how many of the latest rows a new one is compared with.
// An acknowledgement and a status alternate, for a few orders at a time.
const timedRowWindow = 16

// appendTimedRow appends body, which carries no time, as it happened at.
func appendTimedRow[T any](rows []TimedRow[T], at time.Time, body *T) []TimedRow[T] {
	for i := len(rows) - 1; i >= max(0, len(rows)-timedRowWindow); i-- {
		if reflect.DeepEqual(rows[i].Body, body) {
			body = rows[i].Body
			break
		}
	}
	return append(rows, TimedRow[T]{at: at, Body: body})
}

func appendJournalRow(rows []TimedRow[OrderJournalEvent], ev OrderJournalEvent) []TimedRow[OrderJournalEvent] {
	at := ev.At
	ev.At = time.Time{}
	return appendTimedRow(rows, at, &ev)
}

func journalEventOf(row TimedRow[OrderJournalEvent]) OrderJournalEvent {
	ev := *row.Body
	ev.At = row.at
	return ev
}

// OrderJournalRows is a read-only view of the retained order journal: every
// reader shares the rows, and an event is put together only as it is read.
type OrderJournalRows []TimedRow[OrderJournalEvent]

// All yields the events in order. What an event points to is shared.
func (r OrderJournalRows) All() iter.Seq[OrderJournalEvent] {
	return func(yield func(OrderJournalEvent) bool) {
		for _, row := range r {
			if !yield(journalEventOf(row)) {
				return
			}
		}
	}
}

// Backward yields the events from the latest to the first.
func (r OrderJournalRows) Backward() iter.Seq[OrderJournalEvent] {
	return func(yield func(OrderJournalEvent) bool) {
		for _, row := range slices.Backward(r) {
			if !yield(journalEventOf(row)) {
				return
			}
		}
	}
}

// JournalEventsOf is the rows as the events they were made of. The caller
// owns the slice; what an event points to is shared.
func JournalEventsOf(rows []TimedRow[OrderJournalEvent]) []OrderJournalEvent {
	events := make([]OrderJournalEvent, len(rows))
	for i, row := range rows {
		events[i] = journalEventOf(row)
	}
	return events
}

// OrderEventRows is each order's events by its key, as retained rows.
type OrderEventRows map[string][]TimedRow[rpc.OrderEvent]

func appendOrderEventRow(rows []TimedRow[rpc.OrderEvent], ev OrderJournalEvent) []TimedRow[rpc.OrderEvent] {
	event := orderEventFromJournal(ev)
	event.At = time.Time{}
	return appendTimedRow(rows, ev.At, &event)
}

// Events returns one order's events, which the caller owns.
func (r OrderEventRows) Events(key string) []rpc.OrderEvent {
	rows := r[key]
	if rows == nil {
		return nil
	}
	out := make([]rpc.OrderEvent, len(rows))
	for i, row := range rows {
		out[i] = *row.Body
		out[i].At = row.at
		out[i].Trail = CloneTrailSpec(out[i].Trail)
	}
	return out
}

// Of yields one order's events in order. What an event points to is shared
// and never edited.
func (r OrderEventRows) Of(key string) iter.Seq[rpc.OrderEvent] {
	return func(yield func(rpc.OrderEvent) bool) {
		for _, row := range r[key] {
			ev := *row.Body
			ev.At = row.at
			if !yield(ev) {
				return
			}
		}
	}
}

// LatestAt is when the order's last event happened, zero without one.
func (r OrderEventRows) LatestAt(key string) time.Time {
	rows := r[key]
	if len(rows) == 0 {
		return time.Time{}
	}
	return rows[len(rows)-1].at
}
