// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// orderJournalKeyAliasesQuadratic is the alias pass as it was before it was
// made linear, kept as the reference the linear pass must equal.
func orderJournalKeyAliasesQuadratic(events []OrderJournalEvent) map[string]string {
	aliases := map[string]string{}
	ambiguousOrderIDs := ambiguousReservedOrderIDs(events)
	prelinkedOrderIDs := reservedOrderIDsWithPrelinkedBrokerOnlyEvents(events)
	for _, ev := range events {
		keys := orderJournalIdentityKeysForAliases(ev, ambiguousOrderIDs, prelinkedOrderIDs)
		if len(keys) == 0 {
			continue
		}

		canonical := ""
		for _, key := range keys {
			if resolved := resolveOrderJournalAlias(key, aliases); resolved != "" {
				canonical = resolved
				break
			}
		}
		if ev.OrderRef != "" {
			canonical = orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, ev.Mode) + "|ref:" + ev.OrderRef
		}
		if canonical == "" {
			canonical = keys[0]
		}
		for _, key := range keys {
			aliases[key] = canonical
		}
		for key, resolved := range aliases {
			if resolved == canonical {
				continue
			}
			if slices.Contains(keys, resolved) {
				aliases[key] = canonical
			}
		}
	}
	for key := range aliases {
		aliases[key] = resolveOrderJournalAlias(key, aliases)
	}
	return aliases
}

// The linear alias pass equals the pass it replaced on journals that mix
// references, reserved order ids, permanent ids, clients and routes, reused
// ids and events that link keys late.
func TestOrderJournalKeyAliasesMatchesTheReference(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 11))
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	for round := range 300 {
		var events []OrderJournalEvent
		for i := range 2 + r.IntN(60) {
			ev := OrderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Type: OrderJournalEventStatusUpdated, Account: "U1234567",
				Endpoint: []string{"127.0.0.1:4001", "127.0.0.1:7496"}[r.IntN(2)], ClientID: 15 + r.IntN(2), Mode: "live"}
			if r.IntN(3) > 0 {
				ev.OrderRef = fmt.Sprintf("ref%d", r.IntN(8))
			}
			if r.IntN(3) > 0 {
				ev.ReservedOrderID = 100 + r.IntN(8)
			}
			if r.IntN(2) == 0 {
				ev.PermID = 5000 + r.IntN(8)
			}
			if r.IntN(4) == 0 {
				ev.Type = OrderJournalEventSendAttempted
			}
			events = append(events, ev)
		}
		want, got := orderJournalKeyAliasesQuadratic(events), OrderJournalKeyAliases(events)
		if !maps.Equal(want, got) {
			t.Fatalf("round %d: aliases differ\nwant %v\n got %v", round, want, got)
		}
	}
}

// syntheticOrderJournal is n events over n/10 working sell orders: a send
// attempt and nine status updates each.
func syntheticOrderJournal(n int) []OrderJournalEvent {
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	events := make([]OrderJournalEvent, 0, n)
	for i := range n {
		events = append(events, syntheticOrderJournalEvent(base, i))
	}
	return events
}

func syntheticOrderJournalEvent(base time.Time, i int) OrderJournalEvent {
	order := i / 10
	ev := OrderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Type: OrderJournalEventStatusUpdated, OrderRef: fmt.Sprintf("ref%05d", order),
		ReservedOrderID: 1000 + order, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live", Symbol: "SYNA", SecType: "STK", ConID: 900001,
		Action: "SELL", OrderType: "LMT", Quantity: 10, Status: "Submitted", PermID: 500000 + order}
	if i%10 == 0 {
		ev.Type = OrderJournalEventSendAttempted
	}
	return ev
}

// fastestAlternating times a and b alternately, reps times each after a
// collection, and returns the fastest timing of each. Alternating keeps the
// two in the same stretch of machine load, so a busy machine slows both and
// leaves their ratio alone; timed one after the other, a gate's parallel race
// shards once loaded only the second phase and turned a ratio of 4.1 into
// 13.9. The fastest of each filters a spike that hits single runs.
func fastestAlternating(reps int, a, b func()) (ta, tb time.Duration) {
	ta, tb = time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	timed := func(f func()) time.Duration {
		runtime.GC()
		start := time.Now()
		f()
		return time.Since(start)
	}
	for range reps {
		ta = min(ta, timed(a))
		tb = min(tb, timed(b))
	}
	return ta, tb
}

// linearBound is the largest cost ratio a linear pass may show at four
// times the input: a linear pass costs about four times as much, a pass
// quadratic in the journal about sixteen.
const linearBound = 8

// The alias pass and the projection build are linear in the journal.
func TestOrderJournalProjectionBuildIsLinear(t *testing.T) {
	const small, large = 12500, 50000
	build := func(events []OrderJournalEvent) func() {
		return func() {
			if views := BuildOrderViews(events); len(views) != len(events)/10 {
				t.Fatalf("%d views from %d events", len(views), len(events))
			}
			_ = BuildOrderEventsByKey(events)
		}
	}
	smallEvents, largeEvents := syntheticOrderJournal(small), syntheticOrderJournal(large)
	tSmall, tLarge := fastestAlternating(5, build(smallEvents), build(largeEvents))
	ratio := float64(tLarge) / float64(tSmall)
	if ratio > linearBound {
		t.Fatalf("four times the journal cost %.1f times as much to build (%s at %d events, %s at %d): not linear", ratio, tSmall, small, tLarge, large)
	}
	t.Logf("build: %s at %d events, %s at %d (x%.1f)", tSmall, small, tLarge, large, ratio)
}

// The measurement above still tells a quadratic pass from a linear one: the
// alias pass it replaced exceeds the bound at four times the journal.
func TestLinearityBoundCatchesTheQuadraticAliasPass(t *testing.T) {
	const small, large = 2000, 8000
	smallEvents, largeEvents := syntheticOrderJournal(small), syntheticOrderJournal(large)
	tSmall, tLarge := fastestAlternating(5,
		func() { _ = orderJournalKeyAliasesQuadratic(smallEvents) },
		func() { _ = orderJournalKeyAliasesQuadratic(largeEvents) })
	ratio := float64(tLarge) / float64(tSmall)
	if ratio <= linearBound {
		t.Fatalf("the quadratic reference cost only %.1f times as much at four times the journal (%s at %d, %s at %d); the bound %d would not catch it", ratio, tSmall, small, tLarge, large, linearBound)
	}
	t.Logf("quadratic reference: %s at %d events, %s at %d (x%.1f)", tSmall, small, tLarge, large, ratio)
}

// openTestJournal is an order journal on an empty database.
func openTestJournal(t *testing.T) *OrderJournalStore {
	t.Helper()
	return openObservedTestJournal(t, nil)
}

// openObservedTestJournal is openTestJournal with committed called after every
// write that landed.
func openObservedTestJournal(t *testing.T, committed func(corestore.AuthorityHead) error) *OrderJournalStore {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db"), CommitObserver: committed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	journal := NewOrderJournalStore("")
	if err := journal.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	return journal
}

// The read cache decodes only what was appended since its last read, and the
// projection it builds equals one built from the whole journal.
func TestOrderReadCacheDecodesOnlyNewEvents(t *testing.T) {
	journal, cache := openTestJournal(t), &OrderReadCache{}
	now := time.Now().UTC()
	load := func() []rpc.OrderView {
		t.Helper()
		projection, err := cache.Load(journal)
		if err != nil {
			t.Fatal(err)
		}
		return projection.ViewsAt(now)
	}
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	add := func(from, to int) {
		var batch []OrderJournalEvent
		for i := from; i < to; i++ {
			order := i / 4
			ev := OrderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Type: OrderJournalEventStatusUpdated, OrderRef: fmt.Sprintf("ref%04d", order),
				ReservedOrderID: 1000 + order, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live", Symbol: "SYNA", SecType: "STK", ConID: 900001,
				Action: "SELL", OrderType: "LMT", Quantity: 10, Status: "Submitted"}
			if i%4 == 0 {
				ev.Type = OrderJournalEventSendAttempted
			}
			if i%4 == 3 {
				ev.PermID = 70000 + order
			}
			batch = append(batch, ev)
		}
		if err := journal.AppendAll(batch); err != nil {
			t.Fatal(err)
		}
	}
	add(0, 400)
	load()
	first := journal.history
	add(400, 410)
	views := load()
	if held := journal.history; held.seq <= first.seq || len(held.Rows) != 410 || held.origin != first.origin {
		t.Fatalf("cache holds %d events through %d (was %d), decoded again: %v", len(held.Rows), held.seq, first.seq, held.origin != first.origin)
	}
	all, err := journal.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	want := BuildOrderViews(all)
	key := func(v []rpc.OrderView) map[string]rpc.OrderView {
		out := map[string]rpc.OrderView{}
		for _, x := range v {
			out[OrderViewKey(x)] = x
		}
		return out
	}
	got, exp := key(views), key(inferredAt(t, want, journal, now))
	if len(got) != len(exp) {
		t.Fatalf("%d views, want %d", len(got), len(exp))
	}
	for k, v := range exp {
		if g, ok := got[k]; !ok || !reflect.DeepEqual(g, v) {
			t.Fatalf("view %s differs:\n got %+v\nwant %+v", k, g, v)
		}
	}
}

// inferredAt applies what ViewsAt adds to a freshly built fold.
func inferredAt(t *testing.T, views []rpc.OrderView, journal *OrderJournalStore, now time.Time) []rpc.OrderView {
	t.Helper()
	p := &OrderReadProjection{views: views}
	all, err := journal.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	p.EventsByKey = BuildOrderEventsByKey(all)
	return p.ViewsAt(now)
}

// Folding appended events into the kept state gives exactly what folding the
// whole journal gives, whether an append folds in place or falls back, over
// journals with new orders, first acknowledgements, fills, cancels, send
// attempts, reused order ids and late links.
func TestOrderReadStateAppendEqualsAWholeFold(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 5))
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	statuses := []string{"Submitted", "PreSubmitted", "Filled", "Cancelled", "Inactive", ""}
	types := []string{OrderJournalEventStatusUpdated, OrderJournalEventBrokerAcknowledged, OrderJournalEventSendAttempted, OrderJournalEventSendCompleted, OrderJournalEventBrokerError}
	inPlace := 0
	for round := range 200 {
		var all []OrderJournalEvent
		state := newOrderReadState(nil)
		for i := range 5 + r.IntN(80) {
			order := r.IntN(10)
			ev := OrderJournalEvent{At: base.Add(time.Duration(i) * time.Second), Type: types[r.IntN(len(types))], Account: "U1234567", Endpoint: "127.0.0.1:4001",
				ClientID: 15, Mode: "live", Symbol: "SYNA", SecType: "OPT", ConID: 910000 + order, Action: "SELL", OrderType: "LMT", Quantity: 20,
				Status: statuses[r.IntN(len(statuses))]}
			if r.IntN(5) > 0 {
				ev.OrderRef = fmt.Sprintf("ref%d", order)
			}
			if r.IntN(4) > 0 {
				ev.ReservedOrderID = 100 + order + r.IntN(2)*r.IntN(2)
			}
			if r.IntN(3) == 0 {
				ev.PermID = 5000 + order
			}
			if ev.Status == "Filled" || r.IntN(4) == 0 {
				ev.Filled = float64(r.IntN(21))
			}
			if r.IntN(3) == 0 {
				ev.BrokerParentID = new(0)
			}
			if ev.Type == OrderJournalEventSendAttempted || ev.Type == OrderJournalEventSendCompleted {
				ev.AttemptID, ev.ActionKind = fmt.Sprintf("a%d", order), "place"
			}
			all = append(all, ev)
			if next, ok := state.apply([]OrderJournalEvent{ev}); ok {
				state = next
				inPlace++
			} else {
				state = newOrderReadState(all)
			}
		}
		want := newOrderReadState(all)
		byKey := func(v []rpc.OrderView) map[string]rpc.OrderView {
			out := map[string]rpc.OrderView{}
			for _, x := range v {
				out[OrderViewKey(x)] = x
			}
			return out
		}
		got, exp := byKey(state.views), byKey(want.views)
		if !reflect.DeepEqual(got, exp) {
			for k, v := range exp {
				if !reflect.DeepEqual(got[k], v) {
					t.Fatalf("round %d: view %s\n got %+v\nwant %+v", round, k, got[k], v)
				}
			}
			t.Fatalf("round %d: %d views, want %d", round, len(got), len(exp))
		}
		if !reflect.DeepEqual(state.eventsBy, want.eventsBy) {
			t.Fatalf("round %d: event history differs", round)
		}
		if !reflect.DeepEqual(buildOrderViewsByKey(BuildOrderViews(all)), exp) {
			t.Fatalf("round %d: the kept fold differs from buildOrderViews", round)
		}
	}
	if inPlace == 0 {
		t.Fatal("no append folded in place")
	}
	t.Logf("%d appends folded in place", inPlace)
}

func buildOrderViewsByKey(v []rpc.OrderView) map[string]rpc.OrderView {
	out := map[string]rpc.OrderView{}
	for _, x := range v {
		out[OrderViewKey(x)] = x
	}
	return out
}

// An appended status folds into its one order: it never folds the whole
// journal again. Timed in the same process, an append at 50,000 events costs
// a small fraction of a whole fold of them (about a hundredth measured;
// failing at a tenth), so an append that refolds the journal fails on any
// machine and a slow one passes.
func TestOrderReadStateAppendIsFast(t *testing.T) {
	const n = 50000
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	events := syntheticOrderJournal(n)
	var state *orderReadState
	const appends = 32
	whole, batch := fastestAlternating(5, func() { state = newOrderReadState(events) }, func() {
		st := state
		for i := range appends {
			next, ok := st.apply([]OrderJournalEvent{syntheticOrderJournalEvent(base, n-10+i%10)})
			if !ok {
				t.Fatal("an acknowledged order's status did not fold in place")
			}
			st = next
		}
	})
	perAppend := batch / appends
	if perAppend*10 > whole {
		t.Fatalf("an append took %s against %s for a whole fold of %d events: it is not folding in place", perAppend, whole, n)
	}
	t.Logf("an append took %s, a whole fold %s, at %d events", perAppend, whole, n)
}
