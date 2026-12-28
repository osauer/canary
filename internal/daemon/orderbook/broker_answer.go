// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// UnchangedAnswerEvery is how often the broker's unchanged answer about a
// waiting order is recorded again. The daemon asks for the open orders about
// once a minute and the broker answers for each with an acknowledgement and a
// status. What still needs the repeats is when the order was last seen: the
// day-order expiry, the reconcile grace and the exit inventory read a view's
// UpdatedAt. This must stay well inside the reconcile grace of ten minutes, or
// an order the broker still reports would look quiet. The first answer after a
// day order's session ended is recorded whatever the interval, because the
// expiry asks whether the order was seen after that end.
const UnchangedAnswerEvery = 5 * time.Minute

// brokerAnswers remembers, per order, the last answer recorded in full.
type brokerAnswers struct {
	mu   sync.Mutex
	last map[answerKey]brokerAnswer
}

type answerKey struct {
	endpoint, account, mode, ref string
	client, order                int
}

// brokerAnswer is an acknowledgement and the status that followed it, without
// their times. seq is the order's newest event when the status was recorded:
// any later one, whoever wrote it, ends the match.
type brokerAnswer struct {
	ack, status *OrderJournalEvent
	at          time.Time
	seq         int64
	// sessionEnd is when the session the recorded answer falls in ends for an
	// order the day expiry judges, zero for any other.
	sessionEnd time.Time
	// held is an acknowledgement that repeats ack and waits for its status: the
	// two are recorded or left out together, because the view takes the order's
	// last event, send state and hold reason from whichever came last.
	held *OrderJournalEvent
}

// waitingAnswer reports whether ev is the broker's answer about an order that
// waits unfilled. Fills, errors, executions and every other status are always
// recorded.
func waitingAnswer(ev OrderJournalEvent) bool {
	if ev.Type != OrderJournalEventBrokerAcknowledged && ev.Type != OrderJournalEventStatusUpdated {
		return false
	}
	return (ev.Status == "PreSubmitted" || ev.Status == "Submitted") && ev.Filled == 0 && ev.ExecID == "" && ev.ErrorCode == 0 &&
		ev.OrderRef != "" && ev.ReservedOrderID > 0 && !ev.At.IsZero()
}

// record returns the events to append for ev, none while it repeats the last
// recorded answer. latest is the order's newest recorded event. The caller
// reports what it appended through recorded.
func (a *brokerAnswer) record(ev OrderJournalEvent, latest int64) []OrderJournalEvent {
	body := ev
	body.At = time.Time{}
	held := a.held
	a.held = nil
	since := ev.At.Sub(a.at)
	matches := a.ack != nil && a.status != nil && latest > 0 && latest == a.seq && since >= 0 && since < UnchangedAnswerEvery &&
		(a.sessionEnd.IsZero() || ev.At.Before(a.sessionEnd))
	switch {
	case matches && held == nil && ev.Type == OrderJournalEventBrokerAcknowledged && reflect.DeepEqual(*a.ack, body):
		a.held = &ev
		return nil
	case matches && held != nil && ev.Type == OrderJournalEventStatusUpdated && reflect.DeepEqual(*a.status, body):
		return nil
	case held != nil && latest == a.seq:
		return []OrderJournalEvent{*held, ev}
	}
	return []OrderJournalEvent{ev}
}

// recorded notes that ev is now the order's newest event, at seq; before is the
// newest one before it.
func (a *brokerAnswer) recorded(ev OrderJournalEvent, before, seq int64) {
	body := ev
	body.At = time.Time{}
	if ev.Type == OrderJournalEventStatusUpdated && a.ack != nil && a.status == nil && a.seq == before {
		a.status, a.seq = &body, seq
		// The expiry reads the order's view, which both messages make.
		var view rpc.OrderView
		mergeOrderJournalEventIntoView(&view, *a.ack)
		mergeOrderJournalEventIntoView(&view, ev)
		a.sessionEnd, _ = dayOrderEnd(marketcal.New(), view)
		return
	}
	*a = brokerAnswer{at: ev.At, seq: seq}
	if ev.Type == OrderJournalEventBrokerAcknowledged {
		a.ack = &body
	}
}

// AppendBrokerEvent records what the broker said about an order. An unchanged
// answer about a waiting order is recorded once every UnchangedAnswerEvery and
// once after its session ended; recorded is false when this one was left out.
func (s *OrderJournalStore) AppendBrokerEvent(ev OrderJournalEvent) (recorded bool, err error) {
	if s == nil {
		return false, fmt.Errorf("order journal is unavailable")
	}
	key := answerKey{ev.Endpoint, ev.Account, ev.Mode, ev.OrderRef, ev.ClientID, ev.ReservedOrderID}
	// The memory is taken out while this event is handled, so no lock is held
	// over the store. Another event of the order at the same moment finds none
	// and is recorded.
	answer := s.answers.take(key)
	if !waitingAnswer(ev) {
		return true, s.Append(ev)
	}
	// An order whose newest event cannot be read is recorded as before.
	latest, latestErr := s.LatestOrderEventSeq(ev)
	if latestErr != nil {
		latest = 0
	}
	events := answer.record(ev, latest)
	if len(events) > 0 {
		seqs, err := s.appendAllSeqs(events)
		if err != nil {
			return true, err
		}
		for i := range events {
			answer.recorded(events[i], latest, seqs[i])
			latest = seqs[i]
		}
	}
	s.answers.put(key, answer)
	return len(events) > 0, nil
}

func (b *brokerAnswers) take(key answerKey) brokerAnswer {
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := b.last[key]
	delete(b.last, key)
	return answer
}

func (b *brokerAnswers) put(key answerKey, answer brokerAnswer) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.last == nil {
		b.last = map[answerKey]brokerAnswer{}
	}
	b.last[key] = answer
}

// appendAllSeqs is AppendAll with the sequence each event was stored at.
func (s *OrderJournalStore) appendAllSeqs(events []OrderJournalEvent) (seqs []int64, err error) {
	err = s.withEvidenceMutation(func() error {
		store, err := s.CoreStore()
		if err != nil {
			return err
		}
		records := make([]corestore.OrderEventRecord, 0, len(events))
		for _, ev := range events {
			record, _, err := coreOrderEventRecord(ev, "", "")
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		if seqs, err = store.AppendOrderEvents(context.Background(), records); err != nil {
			return fmt.Errorf("append authoritative order event: %w", err)
		}
		return nil
	})
	return seqs, err
}
