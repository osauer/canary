// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

var answerStart = time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)

func answerEvent(at time.Duration, kind, status string) OrderJournalEvent {
	ev := OrderJournalEvent{
		At: answerStart.Add(at), Type: kind, Status: status, OrderRef: "ref-1", ReservedOrderID: 1001, PermID: 77,
		Endpoint: "127.0.0.1:4002", ClientID: 31, Account: "DU123", Mode: "paper",
		Symbol: "SYNA", SecType: "STK", Action: "SELL", OrderType: "TRAIL", TIF: "GTC", Quantity: 10, Remaining: 10,
		SendState: OrderSendStateBrokerAcknowledged,
	}
	if kind == OrderJournalEventStatusUpdated {
		ev.WhyHeld = "trigger"
	}
	return ev
}

func answerAt(at time.Duration, status string) []OrderJournalEvent {
	return []OrderJournalEvent{
		answerEvent(at, OrderJournalEventBrokerAcknowledged, status),
		answerEvent(at+time.Second, OrderJournalEventStatusUpdated, status),
	}
}

func recordBrokerEvents(t *testing.T, journal *OrderJournalStore, events ...OrderJournalEvent) (recorded int) {
	t.Helper()
	for _, ev := range events {
		wrote, err := journal.AppendBrokerEvent(ev)
		if err != nil {
			t.Fatal(err)
		}
		if wrote {
			recorded++
		}
	}
	return recorded
}

func storedAnswers(t *testing.T, journal *OrderJournalStore) []string {
	t.Helper()
	events, err := journal.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range events {
		out = append(out, fmt.Sprintf("%s %s %s", ev.At.Sub(answerStart), ev.Type, ev.Status))
	}
	return out
}

// An unchanged answer about a waiting order is recorded once every
// UnchangedAnswerEvery, its two messages together. A restart records the next
// answer once more.
func TestUnchangedBrokerAnswersAreRecordedAtIntervals(t *testing.T) {
	journal := openTestJournal(t)
	for minute := range 5 {
		recordBrokerEvents(t, journal, answerAt(time.Duration(minute)*time.Minute, "PreSubmitted")...)
	}
	if got := storedAnswers(t, journal); len(got) != 2 {
		t.Fatalf("five unchanged answers stored %q, want the first alone", got)
	}
	recordBrokerEvents(t, journal, answerAt(UnchangedAnswerEvery, "PreSubmitted")...)
	want := []string{
		"0s broker-acknowledged PreSubmitted", "1s status-updated PreSubmitted",
		"5m0s broker-acknowledged PreSubmitted", "5m1s status-updated PreSubmitted",
	}
	if got := storedAnswers(t, journal); !slices.Equal(got, want) {
		t.Fatalf("stored %q, want %q", got, want)
	}
	restarted := NewOrderJournalStore("")
	store, err := journal.CoreStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if n := recordBrokerEvents(t, restarted, answerAt(6*time.Minute, "PreSubmitted")...); n != 2 {
		t.Fatalf("after a restart %d of 2 messages were recorded", n)
	}
}

// The first unchanged answer after an order's session ended is recorded, so an
// order the broker still reports then is not read as expired once the answers
// stop. It costs one answer an order and session, and none for an order the
// calendar never expires.
func TestTheFirstAnswerAfterASessionEndIsRecorded(t *testing.T) {
	day := func(ev *OrderJournalEvent) { ev.OrderType, ev.TIF, ev.Currency = "LMT", rpc.OrderTIFDay, "USD" }
	utc := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 7, hour, minute, second, 0, time.UTC)
	}
	for name, tc := range map[string]struct {
		terms func(*OrderJournalEvent)
		end   time.Time
		gap   time.Duration // from the acknowledgement to its status
		extra int
	}{
		"US, 16:00 New York": {terms: day, end: utc(21, 0, 0), gap: time.Second, extra: 2},
		"US outside regular hours, 20:00 New York": {terms: func(ev *OrderJournalEvent) { day(ev); ev.OutsideRTH = true },
			end: utc(25, 0, 0), gap: time.Second, extra: 2},
		// The view keeps the mark when the acknowledgement does not repeat it.
		"US marked by the status alone": {terms: func(ev *OrderJournalEvent) {
			day(ev)
			ev.OutsideRTH = ev.Type == OrderJournalEventStatusUpdated
		}, end: utc(25, 0, 0), gap: time.Second, extra: 2},
		"Hong Kong, 16:00 there": {terms: func(ev *OrderJournalEvent) { day(ev); ev.Exchange, ev.Currency = "SEHK", "HKD" },
			end: utc(8, 0, 0), gap: time.Second, extra: 2},
		"good till cancelled": {terms: func(ev *OrderJournalEvent) { day(ev); ev.TIF = "GTC" }, end: utc(21, 0, 0), gap: time.Second},
		"an option":           {terms: func(ev *OrderJournalEvent) { day(ev); ev.SecType = "OPT" }, end: utc(21, 0, 0), gap: time.Second},
		// The answer a minute after the recorded one begins before the close
		// and ends after it.
		"an answer across the close": {terms: day, end: utc(21, 0, 0), gap: 15 * time.Second, extra: 2},
	} {
		t.Run(name, func(t *testing.T) {
			journal := openTestJournal(t)
			answer := func(at time.Time) {
				t.Helper()
				events := answerAt(at.Sub(answerStart), "Submitted")
				events[1].At = at.Add(tc.gap)
				for i := range events {
					tc.terms(&events[i])
				}
				recordBrokerEvents(t, journal, events...)
			}
			// The last answer recorded before the session ended, then one a
			// minute until nearly three minutes after it.
			first := tc.end.Add(-70 * time.Second)
			for minute := range 5 {
				answer(first.Add(time.Duration(minute) * time.Minute))
			}
			stored, err := journal.LoadEvents(0)
			if err != nil {
				t.Fatal(err)
			}
			if len(stored) != 2+tc.extra {
				t.Errorf("stored %q, want %d more than the first answer", storedAnswers(t, journal), tc.extra)
			}
			for i, ev := range stored {
				if want := []string{OrderJournalEventBrokerAcknowledged, OrderJournalEventStatusUpdated}[i%2]; ev.Type != want {
					t.Fatalf("stored %q: an acknowledgement and its status parted", storedAnswers(t, journal))
				}
			}
			open := func(now time.Time) bool {
				views := BuildOrderViews(stored)
				InferDayOrderExpiry(views, now)
				return len(views) == 1 && views[0].Open
			}
			if !open(tc.end.Add(2 * time.Hour)) {
				t.Error("an order the broker reported after its session is read as expired")
			}
			if tc.extra > 0 && open(tc.end.Add(26*time.Hour)) {
				t.Error("it is not read as expired after the next session")
			}
		})
	}
}

// Whatever is not the same answer again is recorded: a change in either
// message, with the acknowledgement before it, an event another writer added,
// a fill, an error, another status, a clock set back, another order.
func TestEverythingButTheSameBrokerAnswerIsRecorded(t *testing.T) {
	changed := func(edit func(*OrderJournalEvent)) []OrderJournalEvent {
		events := answerAt(time.Minute, "PreSubmitted")
		for i := range events {
			edit(&events[i])
		}
		return events
	}
	for name, tc := range map[string]struct {
		between *OrderJournalEvent
		next    []OrderJournalEvent
		stored  int
	}{
		"both messages changed": {next: changed(func(ev *OrderJournalEvent) { ev.Quantity = 5 }), stored: 2},
		"only the status changed": {next: changed(func(ev *OrderJournalEvent) {
			if ev.Type == OrderJournalEventStatusUpdated {
				ev.WhyHeld = ""
			}
		}), stored: 2},
		"another status":      {next: answerAt(time.Minute, "Submitted"), stored: 2},
		"pending cancel":      {next: answerAt(time.Minute, "PendingCancel"), stored: 2},
		"a fill":              {next: changed(func(ev *OrderJournalEvent) { ev.Filled = 1 }), stored: 2},
		"an error":            {next: changed(func(ev *OrderJournalEvent) { ev.ErrorCode = 201 }), stored: 2},
		"the clock set back":  {next: answerAt(-time.Hour, "PreSubmitted"), stored: 2},
		"another order":       {next: changed(func(ev *OrderJournalEvent) { ev.OrderRef, ev.ReservedOrderID = "ref-2", 1002 }), stored: 2},
		"another connection":  {next: changed(func(ev *OrderJournalEvent) { ev.ClientID = 32 }), stored: 2},
		"a cancel in between": {between: new(answerEvent(30*time.Second, OrderJournalEventCancelRequested, "")), next: answerAt(time.Minute, "PreSubmitted"), stored: 3},
		"the same again":      {next: answerAt(time.Minute, "PreSubmitted"), stored: 0},
	} {
		t.Run(name, func(t *testing.T) {
			journal := openTestJournal(t)
			recordBrokerEvents(t, journal, answerAt(0, "PreSubmitted")...)
			if tc.between != nil {
				if err := journal.Append(*tc.between); err != nil {
					t.Fatal(err)
				}
			}
			recordBrokerEvents(t, journal, tc.next...)
			if got := storedAnswers(t, journal); len(got) != 2+tc.stored {
				t.Fatalf("stored %q, want %d more than the first answer", got, tc.stored)
			}
		})
	}
}

// Over random histories, an order's view after every complete answer is the one
// the full history gives, but for a last-seen time no older than the interval.
func TestLeavingOutUnchangedAnswersNeverChangesAnOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for round := range 12 {
		journal := openTestJournal(t)
		var full []OrderJournalEvent
		at := time.Duration(0)
		quantity, held := 10.0, "trigger"
		for range 40 {
			at += time.Duration(20+rng.IntN(100)) * time.Second
			switch rng.IntN(12) {
			case 0:
				quantity++
			case 1:
				held = map[string]string{"trigger": "", "": "trigger"}[held]
			case 2:
				ev := answerEvent(at, OrderJournalEventCancelRequested, "")
				if err := journal.Append(ev); err != nil {
					t.Fatal(err)
				}
				full = append(full, ev)
				at += time.Second
			}
			answer := answerAt(at, []string{"PreSubmitted", "PreSubmitted", "PreSubmitted", "Submitted"}[rng.IntN(4)])
			for i := range answer {
				answer[i].Quantity, answer[i].Remaining = quantity, quantity
				if answer[i].Type == OrderJournalEventStatusUpdated {
					answer[i].WhyHeld = held
				}
			}
			recordBrokerEvents(t, journal, answer...)
			full = append(full, answer...)

			stored, err := journal.LoadEvents(0)
			if err != nil {
				t.Fatal(err)
			}
			want, got := BuildOrderViews(full), BuildOrderViews(stored)
			if len(got) != 1 || len(want) != 1 {
				t.Fatalf("round %d: %d and %d orders", round, len(want), len(got))
			}
			if lag := want[0].UpdatedAt.Sub(got[0].UpdatedAt); lag < 0 || lag > UnchangedAnswerEvery {
				t.Fatalf("round %d at %v: last seen lags %v", round, at, lag)
			}
			got[0].UpdatedAt = want[0].UpdatedAt
			if !reflect.DeepEqual(want[0], got[0]) {
				t.Fatalf("round %d at %v:\nwant %+v\ngot  %+v", round, at, want[0], got[0])
			}
		}
	}
}
