// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func markoutET(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", value, mustLocation(t, "America/New_York"))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func markoutFill(at time.Time, orderRef, execID string) orderbook.OrderJournalEvent {
	return orderbook.OrderJournalEvent{
		Version: 1, At: at, Type: orderbook.OrderJournalEventStatusUpdated, Status: "Execution",
		OrderRef: orderRef, PreviewTokenID: "tok-" + orderRef, ReservedOrderID: 41, ClientID: 15, PermID: 7001,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: "paper",
		Symbol: "SYNX", SecType: "STK", ConID: 9001, Exchange: "SMART", Currency: "USD",
		Action: "BUY", Quantity: 100, Filled: 100, ExecID: execID, ExecShares: 100, ExecSide: "BOT", LastFillPrice: 10,
		ExecTime: at.UTC().Format("20060102-15:04:05"),
	}
}

type markoutTestClock struct{ at time.Time }

func (c *markoutTestClock) now() time.Time { return c.at }

func newMarkoutTestServer(t *testing.T, dbPath string, clock *markoutTestClock) (*Server, *corestore.Store) {
	t.Helper()
	core, err := corestore.Open(t.Context(), corestore.Options{Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	s := &Server{now: clock.now, logger: NewLogger(nil, "error")}
	store, err := setuprecord.OpenMarkouts(t.Context(), core, s.setupMarkoutNow())
	if err != nil {
		t.Fatal(err)
	}
	s.setups.setupMarkouts = newSetupMarkoutRuntime(store)
	return s, core
}

func markoutsByKey(t *testing.T, s *Server) map[string]rpc.SetupMarkoutTarget {
	t.Helper()
	rows, _, err := s.setups.setupMarkouts.store.List(t.Context(), setuprecord.MarkoutFilter{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]rpc.SetupMarkoutTarget{}
	for _, row := range rows {
		out[row.ExecID+"/"+row.Horizon] = row
	}
	return out
}

func TestOrderLifecycleExecutionKeepsItsOwnQuantityAndSide(t *testing.T) {
	t.Parallel()
	ev, ok := orderbook.OrderJournalEventFromLifecycle(ibkrlib.OrderLifecycleEvent{
		Type: ibkrlib.OrderLifecycleEventExecDetails, OrderID: 41, OrderRef: "ref-1", ExecID: "exec-1",
		Shares: 40, CumQty: 100, Price: 10.5, ExecutionSide: "BOT", ExecTime: "20261001-14:00:00",
	}, markoutET(t, "2026-10-01 10:00"))
	if !ok || ev.ExecShares != 40 || ev.Filled != 100 || ev.ExecSide != "BOT" || ev.LastFillPrice != 10.5 {
		t.Fatalf("execution journal event = %+v ok=%t", ev, ok)
	}
}

func TestSetupMarkoutScheduleSurvivesRestartAndRecordsMissedTargets(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(privateTestDir(t), "daemon.db")
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt.Add(time.Second)}
	s, core := newMarkoutTestServer(t, dbPath, clock)
	ev := markoutFill(fillAt, "ref-1", "exec-1")
	ev.At = clock.at // durable receipt one second after the broker fill
	s.scheduleSetupMarkoutFill(t.Context(), ev)
	s.scheduleSetupMarkoutFill(t.Context(), ev)
	if pending := s.setups.setupMarkouts.store.Pending(); len(pending) != 2 {
		t.Fatalf("pending = %d, want two horizons once", len(pending))
	}
	head, err := core.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if head.LastEventSeq != 0 {
		t.Fatalf("markout schedule advanced the order-event frontier to %d", head.LastEventSeq)
	}
	_ = core.Close()

	// The daemon was down across the t30 target.
	clock.at = markoutET(t, "2026-10-01 11:00")
	restarted, _ := newMarkoutTestServer(t, dbPath, clock)
	if pending := restarted.setups.setupMarkouts.store.Pending(); len(pending) != 2 {
		t.Fatalf("restart lost the schedule: %d pending", len(pending))
	}
	restarted.sweepSetupMarkouts(t.Context(), clock.at)
	rows := markoutsByKey(t, restarted)
	t30, closeTarget := rows["exec-1/"+rpc.SetupMarkoutHorizonT30], rows["exec-1/"+rpc.SetupMarkoutHorizonNextClose]
	if t30.Status != rpc.SetupMarkoutMissing || t30.Reason != "capture_window_missed" || t30.Bid != nil || t30.Markout != nil {
		t.Fatalf("missed target = %+v", t30)
	}
	if !t30.TargetAt.Equal(markoutET(t, "2026-10-01 10:30")) || !t30.ResolvedAt.Equal(clock.at.UTC()) {
		t.Fatalf("missed target lost its clocks: %+v", t30)
	}
	if closeTarget.Status != rpc.SetupMarkoutPending {
		t.Fatalf("future target resolved early: %+v", closeTarget)
	}
	// Replaying the same execution never reopens a resolved target.
	restarted.scheduleSetupMarkoutFill(t.Context(), ev)
	if pending := restarted.setups.setupMarkouts.store.Pending(); len(pending) != 1 || pending[0].Horizon != rpc.SetupMarkoutHorizonNextClose {
		t.Fatalf("replay reopened a resolved target: %+v", pending)
	}
}

func TestSetupMarkoutLateScheduleIsMissingNotBackdated(t *testing.T) {
	t.Parallel()
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: markoutET(t, "2026-10-01 10:45")}
	s, _ := newMarkoutTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), clock)
	ev := markoutFill(clock.at, "ref-1", "exec-1")
	ev.ExecTime = fillAt.UTC().Format("20060102-15:04:05")
	s.scheduleSetupMarkoutFill(t.Context(), ev)
	rows := markoutsByKey(t, s)
	if got := rows["exec-1/t30"]; got.Status != rpc.SetupMarkoutMissing || got.Reason != "scheduled_after_target" || !got.FillAt.Equal(fillAt.UTC()) {
		t.Fatalf("late-seen fill = %+v", got)
	}
	if got := rows["exec-1/next_close"]; got.Status != rpc.SetupMarkoutPending {
		t.Fatalf("future horizon = %+v", got)
	}
}

func TestSetupMarkoutBacklogIsBoundedOldestFirst(t *testing.T) {
	t.Parallel()
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt}
	s, _ := newMarkoutTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), clock)
	fills := setuprecord.MaxPendingMarkouts/2 + 2
	for i := range fills {
		clock.at = fillAt.Add(time.Duration(i) * time.Second)
		s.scheduleSetupMarkoutFill(t.Context(), markoutFill(clock.at, fmt.Sprintf("ref-%03d", i), fmt.Sprintf("exec-%03d", i)))
	}
	if pending := s.setups.setupMarkouts.store.Pending(); len(pending) != setuprecord.MaxPendingMarkouts {
		t.Fatalf("pending = %d, want bound %d", len(pending), setuprecord.MaxPendingMarkouts)
	}
	rows := markoutsByKey(t, s)
	for _, key := range []string{"exec-000/t30", "exec-000/next_close", "exec-001/t30", "exec-001/next_close"} {
		if rows[key].Status != rpc.SetupMarkoutMissing || rows[key].Reason != "backlog_full" {
			t.Fatalf("%s = %+v, want oldest resolved as backlog_full", key, rows[key])
		}
	}
	if rows["exec-002/t30"].Status != rpc.SetupMarkoutPending {
		t.Fatal("a newer target was dropped before an older one")
	}
}

func TestSetupMarkoutOfferNeverBlocksAndRescanRecoversFromTheJournal(t *testing.T) {
	t.Parallel()
	dir := privateTestDir(t)
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt}
	s, _ := newMarkoutTestServer(t, filepath.Join(dir, "daemon.db"), clock)
	s.orders.orderJournal = newTestOrderJournalStore(t, filepath.Join(dir, "order-journal.jsonl"))
	for i := range setupMarkoutFillQueue + 3 {
		ev := markoutFill(fillAt.Add(time.Duration(i)*time.Millisecond), fmt.Sprintf("ref-%03d", i), fmt.Sprintf("exec-%03d", i))
		if i < 3 {
			if err := s.orders.orderJournal.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		go func() { s.offerSetupMarkoutFill(ev); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("fill handling blocked on the markout queue")
		}
	}
	if !s.setups.setupMarkouts.rescan.Load() {
		t.Fatal("queue overflow did not latch a journal rescan")
	}
	manual := markoutFill(fillAt, "ref-manual", "exec-manual")
	manual.PreviewTokenID = ""
	if err := s.orders.orderJournal.Append(manual); err != nil {
		t.Fatal(err)
	}
	s.rescanSetupMarkoutFills(t.Context())
	rows := markoutsByKey(t, s)
	if len(rows) != 6 || rows["exec-000/t30"].Status != rpc.SetupMarkoutPending {
		t.Fatalf("rescan scheduled %d targets: %+v", len(rows), rows)
	}
	if _, ok := rows["exec-manual/t30"]; ok {
		t.Fatal("rescan scheduled a manual order")
	}
}

func TestSetupMarkoutsReadFiltersAndLabelsTheDiagnostic(t *testing.T) {
	t.Parallel()
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt.Add(time.Second)}
	s, _ := newMarkoutTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), clock)
	first, second := markoutFill(fillAt, "ref-1", "exec-1"), markoutFill(fillAt.Add(24*time.Hour), "ref-2", "exec-2")
	second.Symbol = "AAA"
	first.At = clock.at
	s.scheduleSetupMarkoutFill(t.Context(), first)
	clock.at = fillAt.Add(24*time.Hour + time.Second)
	second.At = clock.at
	s.scheduleSetupMarkoutFill(t.Context(), second)
	s.sweepSetupMarkouts(t.Context(), clock.at)

	read := func(p rpc.SetupMarkoutsParams) *rpc.SetupMarkoutsResult {
		t.Helper()
		raw, _ := json.Marshal(p)
		out, err := s.handleSetupMarkouts(t.Context(), &rpc.Request{Params: raw})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	all := read(rpc.SetupMarkoutsParams{})
	if all.Kind != rpc.SetupMarkoutsKind || len(all.Targets) != 4 || all.Clock.MaxPending != setuprecord.MaxPendingMarkouts || all.Clock.Pending != 3 {
		t.Fatalf("ledger = %+v", all)
	}
	if all.Clock.NextTargetAt == nil || !all.Clock.NextTargetAt.Equal(markoutET(t, "2026-10-02 10:30")) || all.Clock.TrackingSince.IsZero() {
		t.Fatalf("schedule clock = %+v", all.Clock)
	}
	statuses := map[string]string{}
	for _, row := range all.Targets {
		statuses[row.ExecID+"/"+row.Horizon] = row.Status + ":" + row.Reason
	}
	if statuses["exec-1/t30"] != "missing:capture_window_missed" || statuses["exec-1/next_close"] != "pending:" || statuses["exec-2/t30"] != "pending:" {
		t.Fatalf("statuses = %v", statuses)
	}
	if got := read(rpc.SetupMarkoutsParams{OrderRef: "ref-2"}); len(got.Targets) != 2 || got.Targets[0].OrderRef != "ref-2" {
		t.Fatalf("order filter = %+v", got.Targets)
	}
	if got := read(rpc.SetupMarkoutsParams{Since: "2026-10-02"}); len(got.Targets) != 2 || got.Targets[0].ExecID != "exec-2" {
		t.Fatalf("since filter = %+v", got.Targets)
	}
	if got := read(rpc.SetupMarkoutsParams{Symbol: "synx"}); len(got.Targets) != 2 || got.Targets[0].Contract.Symbol != "SYNX" {
		t.Fatalf("symbol filter = %+v", got.Targets)
	}
	if got := read(rpc.SetupMarkoutsParams{Symbol: "BBB"}); got.Targets == nil || len(got.Targets) != 0 {
		t.Fatal("empty ledger is not an empty array")
	}
	raw, _ := json.Marshal(rpc.SetupMarkoutsParams{Since: "10/01/2026"})
	if _, err := s.handleSetupMarkouts(t.Context(), &rpc.Request{Params: raw}); err == nil {
		t.Fatal("malformed since was accepted")
	}
}
