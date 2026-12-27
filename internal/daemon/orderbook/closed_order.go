// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"reflect"
	"time"
)

// StoredOrderEvent is an order event and the sequence it is stored at.
type StoredOrderEvent struct {
	Seq   int64
	Event OrderJournalEvent
}

// ClosedOrderRepeats lists, in stored order, the broker answers that say nothing
// more once their order is closed. events is the whole order history, oldest
// first; an order counts when it closed before closedBefore.
//
// While an order works, its unchanged answers prove when it was last seen and
// its trail's stop is where the broker says it is. Afterwards neither matters:
// of a stretch of answers that differ only in their time and the trail's stop,
// the first, the last and the first of each UTC day stay. They show how the
// order was set, that the stop followed the price, and where it stood at the
// end. Everything else that happened to the order stays, always.
func ClosedOrderRepeats(events []StoredOrderEvent, closedBefore time.Time) []int64 {
	plain := make([]OrderJournalEvent, len(events))
	for i := range events {
		plain[i] = events[i].Event
	}
	closed := map[string]bool{}
	for _, view := range BuildOrderViews(plain) {
		if !view.Open && !view.UpdatedAt.IsZero() && view.UpdatedAt.Before(closedBefore) {
			closed[OrderViewKey(view)] = true
		}
	}
	aliases := OrderJournalKeyAliases(plain)
	byOrder := map[string][]int{}
	for i := range plain {
		if key := OrderJournalCanonicalKey(plain[i], aliases); closed[key] {
			byOrder[key] = append(byOrder[key], i)
		}
	}
	drop := make([]bool, len(events))
	for _, order := range byOrder {
		markRepeatedAnswers(plain, order, drop)
	}
	var seqs []int64
	for i := range events {
		if drop[i] {
			seqs = append(seqs, events[i].Seq)
		}
	}
	return seqs
}

// markRepeatedAnswers marks one order's superfluous answers. An answer is an
// acknowledgement and the status that is the order's next event; both go or
// both stay, because a view follows whichever came last.
func markRepeatedAnswers(events []OrderJournalEvent, order []int, drop []bool) {
	type answer struct {
		ack, status int
		terms       [2]OrderJournalEvent
	}
	var stretch []answer
	end := func() {
		day := ""
		for i, a := range stretch {
			today := events[a.ack].At.UTC().Format(time.DateOnly)
			if today == day && i != len(stretch)-1 {
				drop[a.ack], drop[a.status] = true, true
			}
			day = today
		}
		stretch = stretch[:0]
	}
	for i := 0; i < len(order); i++ {
		at := order[i]
		if i+1 == len(order) || events[at].Type != OrderJournalEventBrokerAcknowledged || events[order[i+1]].Type != OrderJournalEventStatusUpdated ||
			!waitingAnswer(events[at]) || !waitingAnswer(events[order[i+1]]) {
			end()
			continue
		}
		a := answer{ack: at, status: order[i+1], terms: [2]OrderJournalEvent{answerTerms(events[at]), answerTerms(events[order[i+1]])}}
		if len(stretch) > 0 && !reflect.DeepEqual(stretch[len(stretch)-1].terms, a.terms) {
			end()
		}
		stretch = append(stretch, a)
		i++
	}
	end()
}

// answerTerms is what an answer says beside its time and the trail's stop.
func answerTerms(ev OrderJournalEvent) OrderJournalEvent {
	ev.At = time.Time{}
	if ev.Trail != nil {
		trail := *ev.Trail
		trail.InitialStopPrice = 0
		ev.Trail = &trail
	}
	return ev
}
