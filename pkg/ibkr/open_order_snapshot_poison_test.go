// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bufio"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A snapshot whose openOrderEnd misses its deadline poisons its socket
// generation; OpenOrderSnapshotPoisoned says so, with the time and the
// cause, for that generation only, so the daemon can redial and read open
// orders again.
func TestOpenOrderSnapshotPoisonedReportsTheCurrentSession(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	if _, _, poisoned := c.OpenOrderSnapshotPoisoned(); poisoned {
		t.Fatal("a fresh session reads poisoned")
	}
	c.openOrderSnapshotTimeout = 50 * time.Millisecond
	c.requestAllOpenOrders = func() error { return nil } // the Gateway never answers
	before := time.Now()
	if _, err := c.SnapshotOpenOrders(t.Context()); !errors.Is(err, ErrOpenOrderSnapshotPoisoned) {
		t.Fatalf("unanswered snapshot err=%v, want poisoned", err)
	}
	since, cause, poisoned := c.OpenOrderSnapshotPoisoned()
	if !poisoned || since.Before(before) || since.After(time.Now()) || !errors.Is(cause, ErrOpenOrderSnapshotPoisoned) {
		t.Fatalf("poisoned=%t since=%s cause=%v, want poisoned at the deadline with its cause", poisoned, since, cause)
	}
	c.conn.resetOrderIDReadiness() // a new socket generation, as a redial makes
	if _, _, poisoned := c.OpenOrderSnapshotPoisoned(); poisoned {
		t.Fatal("the poison outlived its socket generation")
	}
}

// A send that may have been written poisons the generation like a missing
// openOrderEnd, so it takes the same recovery path.
func TestUncertainSnapshotSendPoisonsLikeAMissingEnd(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	setServerVersionReady(c.conn, maxClientVersion)
	c.conn.observeNextValidOrderID(100)
	c.conn.writer = bufio.NewWriterSize(&partialOrderWriteError{}, 64*1024)
	if _, err := c.SnapshotOpenOrders(t.Context()); err == nil || !brokerSendMayHaveBeenWritten(err) {
		t.Fatalf("partial reqAllOpenOrders err=%v, want an uncertain send", err)
	}
	if _, cause, poisoned := c.OpenOrderSnapshotPoisoned(); !poisoned || !brokerSendMayHaveBeenWritten(cause) {
		t.Fatalf("poisoned=%t cause=%v, want poisoned by the uncertain send", poisoned, cause)
	}
}

// After a poisoning the old generation's late callbacks, whether decoded at
// the old epoch or arriving from another Connection, can neither complete a
// new snapshot nor add orders to it: only the new generation's own
// openOrderEnd completes it, with only its own orders.
func TestLateOldSessionCallbacksCannotCompleteANewSnapshot(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	conn := c.conn
	setServerVersionReady(conn, maxClientVersion)
	c.ensureHandlersRegistered(conn)
	c.openOrderSnapshotTimeout = 50 * time.Millisecond
	c.requestAllOpenOrders = func() error { return nil }
	oldEpoch := conn.BrokerSessionEpoch()
	if _, err := c.SnapshotOpenOrders(t.Context()); !errors.Is(err, ErrOpenOrderSnapshotPoisoned) {
		t.Fatalf("first snapshot err=%v, want poisoned", err)
	}
	conn.resetOrderIDReadiness()
	c.openOrderSnapshotTimeout = 2 * time.Second
	// The flight takes its modify-preview tokens just before it sends; a slow
	// flight goroutine must not change the outcome, so wait for the send.
	c.openOrderSnapshotBeforeSend = func() { time.Sleep(10 * time.Millisecond) }
	sent := make(chan struct{})
	signalSent := sync.OnceFunc(func() { close(sent) })
	c.requestAllOpenOrders = func() error { signalSent(); return nil }

	type result struct {
		snap OpenOrderSnapshot
		err  error
	}
	done := make(chan result, 1)
	go func() {
		snap, err := c.SnapshotOpenOrders(t.Context())
		done <- result{snap, err}
	}()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("the new snapshot flight sent no request")
	}

	stale := startupBurstOrder(0)
	conn.processMessageAtEpoch(encodeOpenOrderProtoCallbackForTest(stale), oldEpoch)
	conn.processMessageAtEpoch(conn.encodeMsg(msgOpenOrderEnd, "1"), oldEpoch)
	other := NewConnection(DefaultConfig())
	t.Cleanup(other.rateLimiter.Stop)
	c.finishOpenOrderSnapshotFrom(other, conn.BrokerSessionEpoch())
	select {
	case r := <-done:
		t.Fatalf("a late callback completed the new snapshot: %+v err=%v", r.snap, r.err)
	case <-time.After(50 * time.Millisecond):
	}

	fresh := startupBurstOrder(1)
	conn.processMessage(encodeOpenOrderProtoCallbackForTest(fresh))
	conn.processMessage(conn.encodeMsg(msgOpenOrderEnd, "1"))
	r := <-done
	if r.err != nil || !r.snap.Complete || len(r.snap.Orders) != 1 || r.snap.Orders[0].PermID != fresh.PermID {
		t.Fatalf("new snapshot=%+v err=%v, want complete with only the new generation's order", r.snap, r.err)
	}
	if _, _, poisoned := c.OpenOrderSnapshotPoisoned(); poisoned {
		t.Fatal("the new generation reads poisoned")
	}
}

// A caller that stops waiting does not end the shared flight: its
// openOrderEnd still completes it, nothing is poisoned and nothing asks for a
// reconnect.
func TestCallerCancellationDoesNotPoisonTheSnapshot(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	conn := c.conn
	setServerVersionReady(conn, maxClientVersion)
	c.ensureHandlersRegistered(conn)
	c.openOrderSnapshotTimeout = 2 * time.Second
	c.requestAllOpenOrders = func() error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := c.SnapshotOpenOrders(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want the caller's cancellation", err)
	}
	conn.processMessage(conn.encodeMsg(msgOpenOrderEnd, "1"))
	deadline := time.Now().Add(time.Second)
	for c.OpenOrderSnapshotCompletedAt().IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("the flight did not complete after its caller left")
		}
		time.Sleep(time.Millisecond)
	}
	if _, _, poisoned := c.OpenOrderSnapshotPoisoned(); poisoned {
		t.Fatal("a caller's cancellation poisoned the generation")
	}
}

// An execDetailsEnd that arrives after its flight gave up is the Gateway's
// late answer, not an unknown message. Once one, during IBKR's
// nightly reset, logged "Unhandled message ID 55" at WARN. It is named, with
// how late it was, at WARN while the logging schedule wants attention and at
// INFO otherwise; an end no request ever waited for stays in the debug log.
func TestLateExecDetailsEndIsNamedNotUnhandled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		onDuty   bool
		protobuf bool
		want     string
	}{
		{"legacy frame on duty", true, false, "level=WARN"},
		{"protobuf frame off duty", false, true, "level=INFO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureConnectorLogs(t)
			SetLogLevel("debug")
			t.Cleanup(func() { SetLogLevel("info") })
			c := readyBrokerEvidenceTestConnector(t)
			conn := c.conn
			setServerVersionReady(conn, maxClientVersion)
			c.SetBackendLogRequired(func(time.Time, time.Time) bool { return tc.onDuty })
			c.ensureHandlersRegistered(conn)
			conn.writer = bufio.NewWriterSize(&captureWriter{wrote: make(chan struct{}, 1)}, 64*1024)

			snap, err := c.FetchExecutions(context.Background(), "DU1234567", 50*time.Millisecond)
			if err != nil || snap.Complete {
				t.Fatalf("snapshot=%+v err=%v, want an incomplete answer at the deadline", snap, err)
			}
			end := func(reqID int) []byte {
				if tc.protobuf {
					return encodeProtoCallbackFrameForTest(protoExecDetailsEndMsgID, protoAppendInt32(nil, 1, int32(reqID)))
				}
				return conn.encodeMsg(msgExecDetailsEnd, "1", strconv.Itoa(reqID))
			}
			conn.processMessage(end(snap.RequestID))
			conn.processMessage(end(snap.RequestID + 1000))

			if lines := logLines(buf, "Unhandled message ID"); len(lines) != 0 {
				t.Fatalf("late end logged as unhandled: %q", lines)
			}
			late := logLines(buf, "answered executions request "+strconv.Itoa(snap.RequestID)+" ")
			if len(late) != 1 || !strings.Contains(late[0], tc.want) || !strings.Contains(late[0], "after its deadline") {
				t.Fatalf("late end lines %q, want one at %s", late, tc.want)
			}
			if lines := logLines(buf, "which no request is waiting for"); len(lines) != 1 || !strings.Contains(lines[0], "level=DEBUG") {
				t.Fatalf("unknown end lines %q, want one at DEBUG", lines)
			}
		})
	}
}

// A caller's cancellation is not the broker answering late, and an end
// later than executionsExpiredKeep is no longer attributed: both stay in the
// debug log.
func TestExecDetailsEndAfterCancelOrLongAfterStaysDebug(t *testing.T) {
	buf := captureConnectorLogs(t)
	SetLogLevel("debug")
	t.Cleanup(func() { SetLogLevel("info") })
	c := readyBrokerEvidenceTestConnector(t)
	conn := c.conn
	setServerVersionReady(conn, maxClientVersion)
	c.ensureHandlersRegistered(conn)
	conn.writer = bufio.NewWriterSize(&captureWriter{wrote: make(chan struct{}, 1)}, 64*1024)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	cancelled, err := c.FetchExecutions(ctx, "DU1234567", time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want the caller's cancellation", err)
	}
	conn.processMessage(conn.encodeMsg(msgExecDetailsEnd, "1", strconv.Itoa(cancelled.RequestID)))

	expired, _ := c.FetchExecutions(context.Background(), "DU1234567", 20*time.Millisecond)
	c.noteLateExecDetailsEnd([]string{"55", "1", strconv.Itoa(expired.RequestID)}, time.Now().Add(executionsExpiredKeep+time.Minute))

	if lines := logLines(buf, "answered executions request"); len(lines) != 0 {
		t.Fatalf("a cancelled or long-stale end was named late: %q", lines)
	}
	if lines := logLines(buf, "which no request is waiting for"); len(lines) != 2 {
		t.Fatalf("debug lines %q, want two", lines)
	}
}

// A generation poisoned after a complete snapshot has no completion to
// report: the daemon must not read it as recovered.
func TestPoisonClearsTheSessionsCompletion(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	conn := c.conn
	setServerVersionReady(conn, maxClientVersion)
	c.ensureHandlersRegistered(conn)
	c.openOrderSnapshotTimeout = 2 * time.Second
	// The flight takes its modify-preview tokens just before it sends; an
	// openOrderEnd that arrives earlier reads as an overlapping preview. A slow
	// flight goroutine must not change the outcome, so wait for the send.
	c.openOrderSnapshotBeforeSend = func() { time.Sleep(10 * time.Millisecond) }
	sent := make(chan struct{})
	signalSent := sync.OnceFunc(func() { close(sent) })
	c.requestAllOpenOrders = func() error { signalSent(); return nil }
	done := make(chan error, 1)
	go func() {
		_, err := c.SnapshotOpenOrders(t.Context())
		done <- err
	}()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("the snapshot flight sent no request")
	}
	conn.processMessage(conn.encodeMsg(msgOpenOrderEnd, "1"))
	if err := <-done; err != nil || c.OpenOrderSnapshotCompletedAt().IsZero() {
		t.Fatalf("first snapshot err=%v completed=%s, want complete", err, c.OpenOrderSnapshotCompletedAt())
	}
	c.openOrderSnapshotTimeout = 50 * time.Millisecond
	if _, err := c.SnapshotOpenOrders(t.Context()); !errors.Is(err, ErrOpenOrderSnapshotPoisoned) {
		t.Fatalf("second snapshot err=%v, want poisoned", err)
	}
	if at := c.OpenOrderSnapshotCompletedAt(); !at.IsZero() {
		t.Fatalf("a poisoned generation still reports a completion at %s", at)
	}
}

// An order that changes while the list of open orders is under way is
// reported twice on the socket; the snapshot lists it once, as last reported.
// Orders the reports cannot prove to be one stay apart.
func TestSnapshotListsAnOrderReportedTwiceOnce(t *testing.T) {
	report := func(client, order, perm int, limit float64) OrderLifecycleEvent {
		return OrderLifecycleEvent{ClientID: client, ClientIDPresent: true, OrderID: order, PermID: perm, LimitPrice: limit}
	}
	col := &openOrderSnapshotCollector{end: make(chan struct{})}
	for _, ev := range []OrderLifecycleEvent{
		report(15, 7, 0, 1), report(15, 7, 900, 2), report(15, 7, 900, 3), // one order
		report(16, 7, 901, 4),                      // another client's
		report(0, 0, 902, 5), report(0, 0, 903, 6), // placed by hand
		{LimitPrice: 7}, {LimitPrice: 8}, // no identity at all
	} {
		col.add(ev)
	}
	col.finish(1)
	orders, _ := col.snapshot()
	var limits []float64
	for _, o := range orders {
		limits = append(limits, o.LimitPrice)
	}
	if want := []float64{3, 4, 5, 6, 7, 8}; !slices.Equal(limits, want) {
		t.Fatalf("orders listed at %v, want %v", limits, want)
	}
}

// The same on the wire: the broker answers with the order, reports a change
// of it before the end of the list.
func TestSnapshotOnTheWireListsAChangedOrderOnce(t *testing.T) {
	c := readyBrokerEvidenceTestConnector(t)
	conn := c.conn
	setServerVersionReady(conn, maxClientVersion)
	c.ensureHandlersRegistered(conn)
	c.openOrderSnapshotTimeout = 2 * time.Second
	report := func(perm, bound int, limit float64) {
		conn.processMessage(twsGatewayOpenOrder(twsGatewayOrder{PermID: perm, Bound: bound, Symbol: "SYNX", Action: "BUY", Quantity: 100, LimitPrice: limit, Status: "Submitted"}, 0))
	}
	c.requestAllOpenOrders = func() error {
		report(31, 7, 150)
		report(32, 8, 90)
		report(31, 7, 151)
		conn.processMessage(conn.encodeMsg(msgOpenOrderEnd, "1"))
		return nil
	}
	got, err := c.SnapshotOpenOrders(t.Context())
	if err != nil || !got.Complete || len(got.Orders) != 2 || got.Orders[0].PermID != 31 || got.Orders[0].LimitPrice != 151 || got.Orders[1].PermID != 32 {
		t.Fatalf("snapshot = %+v, %v", got, err)
	}
}
