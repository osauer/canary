// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The scenarios below start the daemon on a year of records (newAgedStore)
// instead of an empty directory.

// agedReadsAgain counts the reads agedRead had to ask again.
var agedReadsAgain atomic.Int64

// agedRead answers one read as raw JSON, without the time it was answered at.
// It may run beside the test's goroutine, so it never ends the test itself. A
// read of the orders that finds the journal moving on at each of its own three
// tries refuses (orderbook.ErrOrderJournalHeadUnstable); it is asked again, as
// a client would.
func agedRead(t *testing.T, srv *Server, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	res := dispatchRaw(t, srv, method, string(raw))
	for range 50 {
		if res.Ok || res.Error == nil || !strings.Contains(res.Error.Message, orderbook.ErrOrderJournalHeadUnstable.Error()) {
			break
		}
		agedReadsAgain.Add(1)
		time.Sleep(50 * time.Millisecond)
		res = dispatchRaw(t, srv, method, string(raw))
	}
	if !res.Ok {
		return nil, fmt.Errorf("%s %s: %+v", method, raw, res.Error)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(res.Result, &fields); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	delete(fields, "as_of")
	return json.Marshal(fields)
}

// ordersBetween reads the aged orders from:to, by the moments they were
// previewed at, with every event of each.
func (a *agedStore) ordersBetween(from, to int) rpc.OrdersHistoryParams {
	moment := func(i int) string { return a.agedOrderAt(i).Add(-time.Minute).Format(time.RFC3339) }
	return rpc.OrdersHistoryParams{Since: moment(from), Until: moment(to), Limit: 500, EventLimit: 200}
}

// requireAgedOrders fails unless orders.history returns the aged orders
// from:to, each with its identity, its end and all its events.
func (a *agedStore) requireAgedOrders(d *simDesk, from, to int) {
	a.t.Helper()
	hist, rerr := dispatchJSON[rpc.OrdersHistoryResult](a.t, d.srv, rpc.MethodOrdersHistory, a.ordersBetween(from, to))
	if rerr != nil {
		a.t.Fatalf("orders.history %d to %d: %+v", from, to, rerr)
	}
	if hist.TotalCount != to-from || hist.Truncated || hist.EventsTruncated || len(hist.Orders) != to-from {
		a.t.Fatalf("orders.history %d to %d: %d orders of %d, truncated %t, events %t", from, to, len(hist.Orders), hist.TotalCount, hist.Truncated, hist.EventsTruncated)
	}
	byRef := map[string]rpc.OrdersHistoryRow{}
	for _, row := range hist.Orders {
		byRef[row.Order.OrderRef] = row
	}
	for i := from; i < to; i++ {
		row, filled := byRef[agedOrderRef(i)], 0.0
		if agedOrderEnd(i) == "Filled" {
			filled = float64(1 + i%7)
		}
		o := row.Order
		if o.Status != agedOrderEnd(i) || o.Open || o.Filled != filled || o.Quantity != float64(1+i%7) || o.LimitPrice != 100+float64(i%400)/10 ||
			o.ReservedOrderID != agedFirstOrderID+i || o.PermID != agedFirstPermID+i || o.Symbol != "SYNB" || len(row.Events) != 8 {
			a.t.Fatalf("aged order %d reads %+v with %d events", i, o, len(row.Events))
		}
	}
}

// openRefs are the references orders.open lists.
func (a *agedStore) openRefs(d *simDesk) []string {
	a.t.Helper()
	raw, err := agedRead(a.t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if err != nil {
		a.t.Fatal(err)
	}
	var open rpc.OrdersOpenResult
	if err := json.Unmarshal(raw, &open); err != nil {
		a.t.Fatal(err)
	}
	var refs []string
	for _, o := range open.Orders {
		refs = append(refs, o.OrderRef)
	}
	slices.Sort(refs)
	return refs
}

// agedWait waits until the order's record is as ok wants it.
func agedWait(d *simDesk, ref string, ok func(rpc.OrderView) bool) rpc.OrderView {
	d.t.Helper()
	var status rpc.OrderStatusResult
	d.waitFor("order "+ref+" in the expected state", 30*time.Second, func() bool {
		raw, err := agedRead(d.t, d.srv, rpc.MethodOrderStatus, rpc.OrderStatusParams{ID: ref})
		if err == nil {
			err = json.Unmarshal(raw, &status)
		}
		if err != nil {
			d.t.Fatal(err)
		}
		return ok(status.Order)
	})
	return status.Order
}

// agedSent are the transmitted orders of one reference.
func agedSent(d *simDesk, ref string) []twssim.PlaceOrder {
	return slices.DeleteFunc(d.realPlaces(), func(o twssim.PlaceOrder) bool { return o.OrderRef != ref })
}

// agedPlace previews and places the addition p.
func agedPlace(d *simDesk, p rpc.AddParams) rpc.OrderPlaceResult {
	d.t.Helper()
	preview, rerr := d.preview(p)
	if rerr != nil || !preview.TokenMinted || !preview.Executable {
		d.t.Fatalf("add.preview: %+v minted=%t executable=%t", rerr, preview.TokenMinted, preview.Executable)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		d.t.Fatalf("order.place: %+v %+v", rerr, placed)
	}
	return placed
}

// A daemon with a year of records starts, answers what a client asks first,
// lists the orders that still work and only those, and plans, previews and
// places an addition: one frame, right in every field, with an order id above
// all the year's.
func TestSimulatedTWSAgedStoreStartsAndAddsToAPosition(t *testing.T) {
	a := newAgedStore(t)
	d, _ := a.start()
	if got, want := d.srv.currentTradingStatus(), a.status(); got.Endpoint != want.Endpoint || got.ClientID != want.ClientID || got.Account != want.Account || got.Mode != want.Mode {
		t.Fatalf("the daemon trades over %s as client %d, the aged orders went over %s", got.Endpoint, got.ClientID, want.Endpoint)
	}
	for _, method := range []string{rpc.MethodStatusHealth, rpc.MethodAccountSummary, rpc.MethodPositionsList, rpc.MethodBriefSnapshot, rpc.MethodRulesSnapshot,
		rpc.MethodTradeProposalsSnapshot, rpc.MethodAlertCandidates, rpc.MethodReconSnapshot, rpc.MethodEdgeSnapshot} {
		started := time.Now()
		if _, err := agedRead(t, d.srv, method, struct{}{}); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s answered in %s", method, time.Since(started).Round(time.Millisecond))
	}
	if open := a.openRefs(d); !slices.Equal(open, a.working) {
		t.Fatalf("orders.open lists %v, the broker works %v", open, a.working)
	}
	plan := d.plan(synaAdd)
	if len(plan.Blockers) > 0 || plan.Quantity != 10 || plan.Before != 100 {
		t.Fatalf("add.plan: quantity %d, held %v before, blockers %+v", plan.Quantity, plan.Before, plan.Blockers)
	}
	placed := agedPlace(d, synaAdd)
	agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 10 && v.AvgFillPrice == 50.01 })
	sent := agedSent(d, placed.OrderRef)
	if len(sent) != 1 || len(d.realPlaces()) != agedWorking+1 {
		t.Fatalf("%d frames for the addition and %d in all, want one beside the %d working orders'", len(sent), len(d.realPlaces()), agedWorking)
	}
	o := sent[0]
	if o.WhatIf || !o.Transmit || o.Action != "BUY" || o.Quantity != 10 || o.OrderType != "LMT" || o.LimitPrice != 50.10 || o.TIF != "DAY" || o.OutsideRTH ||
		o.Account != SimulatorAccount || o.ConID != 900001 || o.Symbol != "SYNA" || o.SecType != "STK" || o.Currency != "USD" || o.ClientID != 15 ||
		o.OrderID != placed.ReservedOrderID || o.ParentID != 0 || o.AttachedOrders {
		t.Fatalf("the transmitted placeOrder frame: %+v", o)
	}
	if o.OrderID < agedFirstOrderID+agedOrders {
		t.Fatalf("the addition went out under order id %d, the year's reach %d", o.OrderID, agedFirstOrderID+agedOrders-1)
	}
	if p, ok := d.sim.Book().Position(900001); !ok || p.Quantity != 110 {
		t.Fatalf("broker position after the fill: %+v", p)
	}
	a.requireIntact("after the addition", d.srv.coreStore)
}

// Every order, rule transition and equity day of the year reads back as it was
// written, and stays so for readers that run while an order is placed and
// fills in parts: none sees an aged row change, a working order missing or the
// new order's fill go backward.
func TestSimulatedTWSAgedHistoryReadsTheSameWhileAnOrderIsWritten(t *testing.T) {
	a := newAgedStore(t)
	d, _ := a.start()
	const page = 500
	for from := 0; from < agedOrders; from += page {
		a.requireAgedOrders(d, from, from+page)
	}
	yearStart := a.end.Add(-agedYear)
	transitions := rpc.RulesHistoryParams{Since: yearStart.Format(time.RFC3339), Until: a.end.Format(time.RFC3339), Limit: 500}
	rules, rerr := dispatchJSON[rpc.RulesHistoryResult](t, d.srv, rpc.MethodRulesHistory, transitions)
	if rerr != nil || rules.TotalCount != agedRuleTransitions || len(rules.Entries) != 500 {
		t.Fatalf("rules.history: %+v, %d of %d", rerr, len(rules.Entries), rules.TotalCount)
	}
	for i, entry := range rules.Entries {
		if want := agedRuleEvidence(agedRuleTransitions - 1 - i); entry.Evidence != want {
			t.Fatalf("rule transition %d reads %q, want %q", i, entry.Evidence, want)
		}
	}
	equityYears := rpc.ReconEquityParams{Since: yearStart.AddDate(0, -2, 0).Format(time.RFC3339), Until: a.end.AddDate(0, 0, 1).Format(time.RFC3339), Limit: 1000}
	equity, rerr := dispatchJSON[rpc.ReconEquityResult](t, d.srv, rpc.MethodReconEquity, equityYears)
	if rerr != nil || equity.TotalCount != agedStatements+agedStatementDays-1 {
		t.Fatalf("recon.equity: %+v, %d days, want %d", rerr, equity.TotalCount, agedStatements+agedStatementDays-1)
	}

	// The readers' reference is what the same reads gave before the order.
	type read struct {
		method string
		params any
	}
	fixed := []read{
		{rpc.MethodOrdersHistory, a.ordersBetween(0, page)},
		{rpc.MethodOrdersHistory, a.ordersBetween(agedOrders-page, agedOrders)},
		{rpc.MethodOrderStatus, rpc.OrderStatusParams{ID: agedOrderRef(agedDamageOrder)}},
		{rpc.MethodRulesHistory, transitions},
		{rpc.MethodReconEquity, equityYears},
	}
	answer := func(r read) (json.RawMessage, error) { return agedRead(t, d.srv, r.method, r.params) }
	var want []json.RawMessage
	for _, r := range fixed {
		raw, err := answer(r)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, raw)
	}
	recent := rpc.OrdersHistoryParams{Limit: 500, EventLimit: 200, Since: a.end.Add(time.Hour).Format(time.RFC3339)}
	checkRecent := func(filled float64) (float64, error) {
		res := dispatchRaw(t, d.srv, rpc.MethodOrdersHistory, string(briefJSON(recent)))
		var hist rpc.OrdersHistoryResult
		if !res.Ok {
			return 0, fmt.Errorf("orders.history of today: %+v", res.Error)
		}
		if err := json.Unmarshal(res.Result, &hist); err != nil {
			return 0, err
		}
		working, last := 0, 0.0
		for _, row := range hist.Orders {
			if slices.Contains(a.working, row.Order.OrderRef) {
				if !row.Order.Open {
					return 0, fmt.Errorf("working order %s reads %s", row.Order.OrderRef, row.Order.Status)
				}
				working++
			} else {
				last = row.Order.Filled
			}
		}
		if working != agedWorking || hist.TotalCount > agedWorking+1 {
			return 0, fmt.Errorf("today's history has %d working orders of %d", working, hist.TotalCount)
		}
		if last < filled {
			return 0, fmt.Errorf("the new order's fill went from %g to %g", filled, last)
		}
		return last, nil
	}
	ctx, done := context.WithCancel(t.Context())
	defer done()
	again := agedReadsAgain.Load()
	failed := make(chan error, 8)
	var reads atomic.Int64
	var readers sync.WaitGroup
	for n := range 4 {
		readers.Go(func() {
			filled := 0.0
			for i := n; ctx.Err() == nil; i++ {
				at := i % len(fixed)
				got, err := answer(fixed[at])
				if err == nil && !bytes.Equal(got, want[at]) {
					err = fmt.Errorf("%s %+v changed while an order was written", fixed[at].method, fixed[at].params)
				}
				if err == nil {
					filled, err = checkRecent(filled)
				}
				if err != nil {
					failed <- err
					return
				}
				reads.Add(1)
			}
		})
	}
	resting := synaAdd
	resting.LimitPrice = 49
	placed := agedPlace(d, resting)
	for _, fill := range []float64{3, 7, 10} {
		order := brokerOrder(t, d.sim, placed.ReservedOrderID)
		if err := d.sim.Fill(placed.ReservedOrderID, fill-order.Filled, 49); err != nil {
			t.Fatal(err)
		}
		agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Filled == fill })
		for seen := reads.Load(); reads.Load() < seen+8 && len(failed) == 0; {
			time.Sleep(10 * time.Millisecond)
		}
	}
	done()
	readers.Wait()
	close(failed)
	for err := range failed {
		t.Error(err)
	}
	t.Logf("%d rounds of reads beside the order, %d reads asked again", reads.Load(), agedReadsAgain.Load()-again)
	agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 10 })
	if n := len(agedSent(d, placed.OrderRef)); n != 1 {
		t.Fatalf("the order went out %d times", n)
	}
	a.requireIntact("after the reads", d.srv.coreStore)
}

// The daemon stops with an order filled in part, the broker fills more while
// it is away, and the next start on the year's records takes the order up
// where the broker has it: nothing is sent again, the older working orders
// still work, and no aged record is lost.
func TestSimulatedTWSAgedStoreRestartRecoversAnOrderMidway(t *testing.T) {
	a := newAgedStore(t)
	d, stop := a.start()
	resting := synaAdd
	resting.LimitPrice = 49
	placed := agedPlace(d, resting)
	fill := func(shares float64) {
		t.Helper()
		if err := a.sim.Fill(placed.ReservedOrderID, shares, 49); err != nil {
			t.Fatal(err)
		}
	}
	fill(4)
	agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.Filled == 4 })
	stop()
	fill(3)
	d, _ = a.start()
	view := agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Filled == 7 })
	if !view.Open || view.Remaining != 3 || view.ReservedOrderID != placed.ReservedOrderID {
		t.Fatalf("the order after the restart: %+v", view)
	}
	want := slices.Sorted(slices.Values(append(slices.Clone(a.working), placed.OrderRef)))
	if open := a.openRefs(d); !slices.Equal(open, want) {
		t.Fatalf("orders.open lists %v after the restart, want %v", open, want)
	}
	a.requireAgedOrders(d, agedOrders-500, agedOrders)
	a.requireIntact("after the restart", d.srv.coreStore)
	fill(3)
	agedWait(d, placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 10 })
	if sent, all := agedSent(d, placed.OrderRef), d.realPlaces(); len(sent) != 1 || len(all) != agedWorking+1 {
		t.Fatalf("the order went out %d times, %d orders in all", len(sent), len(all))
	}
	if p, ok := a.sim.Book().Position(900001); !ok || p.Quantity != 110 {
		t.Fatalf("broker position after the fills: %+v", p)
	}
}

// agedTempEnv names the directory SQLite keeps its temporary files in. SQLite
// reads the environment once in a process, so the scenario that watches the
// directory runs in a copy of the test binary started with it.
const agedTempEnv = "SQLITE_TMPDIR"

// Reads leave a year of records as it is: the Flex reports keep their bytes
// and times, the database does not grow, no history is sorted through a
// temporary file, and reads of the open orders, each of which the alert
// producer looks at, neither save the alert record nor commit once a read.
func TestSimulatedTWSReadsLeaveTheAgedStoreAsItIs(t *testing.T) {
	requireSimTier(t)
	temp := os.Getenv(agedTempEnv)
	if temp == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^"+t.Name()+"$", "-test.v", "-test.timeout", "10m")
		cmd.Env = append(os.Environ(), agedTempEnv+"="+t.TempDir(), "CANARY_TEST_SIM=1", simClaimsEnv+"=")
		out, err := cmd.CombinedOutput()
		t.Logf("%s", out)
		if err != nil || !bytes.Contains(out, []byte("--- PASS: "+t.Name())) {
			t.Fatalf("the scenario in its own process: %v", err)
		}
		return
	}
	// A file made and removed again changes the directory's time.
	tempUsed := func(what func()) bool {
		t.Helper()
		long := time.Now().Add(-time.Hour)
		if err := os.Chtimes(temp, long, long); err != nil {
			t.Fatal(err)
		}
		what()
		info, err := os.Stat(temp)
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime().After(long.Add(time.Minute))
	}
	if !tempUsed(func() { agedSortOnDisk(t) }) {
		t.Fatalf("a sort of 20 MB left no trace in %s: the watch sees nothing", temp)
	}

	a := newAgedStore(t)
	d, _ := a.start()
	reads := func() {
		t.Helper()
		for _, r := range []struct {
			method string
			params any
		}{
			{rpc.MethodOrdersHistory, a.ordersBetween(0, 500)},
			{rpc.MethodOrdersHistory, a.ordersBetween(agedOrders-500, agedOrders)},
			{rpc.MethodOrderStatus, rpc.OrderStatusParams{ID: agedOrderRef(7)}},
			{rpc.MethodRulesHistory, rpc.RulesHistoryParams{Since: a.end.Add(-agedYear).Format(time.RFC3339), Limit: 500}},
			{rpc.MethodReconEquity, rpc.ReconEquityParams{Since: a.end.Add(-agedYear).Format(time.RFC3339), Limit: 1000}},
			{rpc.MethodBriefSnapshot, struct{}{}},
			{rpc.MethodTradeProposalsSnapshot, struct{}{}},
			{rpc.MethodAlertCandidates, struct{}{}},
			{rpc.MethodOrdersOpen, struct{}{}},
		} {
			if _, err := agedRead(t, d.srv, r.method, r.params); err != nil {
				t.Fatal(err)
			}
		}
	}
	reads() // what the first read of each has to build
	type state struct {
		commits, alerts int64
		size            int64
	}
	measure := func() state {
		t.Helper()
		head, err := d.srv.coreStore.AuthorityHead(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		alerts, _, _, err := d.srv.coreStore.StateDocumentDigest(t.Context(), stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
		if err != nil {
			t.Fatal(err)
		}
		s := state{commits: head.HeadGeneration, alerts: alerts}
		for _, path := range []string{a.db, a.db + "-wal"} {
			info, err := os.Stat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if err == nil {
				s.size += info.Size()
			}
		}
		return s
	}
	const passes, burst = 20, 60
	files, before, started := a.statementFiles(), measure(), time.Now()
	spilled := tempUsed(func() {
		for range passes {
			reads()
		}
	})
	after := measure()
	t.Logf("%d passes in %s: %d commits, %d of them alert records, %d KB more on disk, a temporary file: %t",
		passes, time.Since(started).Round(time.Millisecond), after.commits-before.commits, after.alerts-before.alerts, (after.size-before.size)>>10, spilled)
	if spilled {
		t.Error("a read went through a temporary file")
	}
	if now := a.statementFiles(); !maps.Equal(now, files) {
		t.Errorf("the reads changed the kept Flex reports: %d files, were %d", len(now), len(files))
	}
	if grown := after.size - before.size; grown > 8<<20 {
		t.Errorf("the reads left %d MB more on disk", grown>>20)
	}
	// The daemon commits a little on its own with time, so commits are
	// counted over a burst of one quick read.
	before, started = measure(), time.Now()
	for range burst {
		a.openRefs(d)
	}
	after = measure()
	t.Logf("%d reads of the open orders in %s: %d commits, %d of them alert records",
		burst, time.Since(started).Round(time.Millisecond), after.commits-before.commits, after.alerts-before.alerts)
	if commits, alerts := after.commits-before.commits, after.alerts-before.alerts; commits > burst/2 || alerts > burst/4 {
		t.Errorf("%d reads of the open orders made %d commits and saved the alert record %d times", burst, commits, alerts)
	}
	a.requireIntact("after the reads", d.srv.coreStore)
}

// agedSortOnDisk sorts more in a scratch database than SQLite keeps in memory,
// as an event read did before it sorted sequence numbers alone.
func agedSortOnDisk(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sort.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, query := range []string{
		`CREATE TABLE rows (n INTEGER, payload TEXT)`,
		`INSERT INTO rows WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n < 10000) SELECT (n*7919)%10007, hex(randomblob(1000)) FROM c`,
	} {
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.QueryContext(t.Context(), `SELECT payload FROM rows ORDER BY n`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// Must fail: one old order event whose bytes changed stops the start, as
// docs/docs/internals/storage.md says (Recover from a failed startup check):
// the error names the check, the damaged database is copied aside and left as
// it was, nothing reaches the broker, and with the record put back the daemon
// starts on all of it. One kept Flex report cut short stops the start too
// today, rather than leave it out unsaid; no page promises which, so a change
// that starts and reports the file is no loss here.
func TestSimulatedTWSDamagedAgedRecordStopsTheStart(t *testing.T) {
	a := newAgedStore(t)
	refused := func(name string, wants ...string) {
		t.Helper()
		frames := len(a.sim.Recorder().Frames())
		failure, log := a.startRefused()
		t.Logf("%s: %s", name, failure)
		for _, want := range wants {
			if !strings.Contains(failure, want) {
				t.Errorf("%s: the start failed with %q, want %q in it\n%s", name, failure, want, tail(log, 2000))
			}
		}
		if n := len(a.sim.Recorder().Frames()); n != frames {
			t.Errorf("%s: the refused daemon sent the broker %d frames", name, n-frames)
		}
	}
	rewrite := func(path string, change func([]byte) []byte) (restore func()) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, change(bytes.Clone(raw)), 0o600); err != nil {
			t.Fatal(err)
		}
		return func() {
			t.Helper()
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	reports := slices.Sorted(maps.Keys(a.statementFiles()))
	cut := reports[len(reports)/2]
	restore := rewrite(cut, func(raw []byte) []byte { return raw[:len(raw)/2] })
	refused("a report cut short", "refresh retained statement projection")
	restore()

	restore = rewrite(a.db, func(raw []byte) []byte {
		if n := bytes.Count(raw, []byte(agedDamageMark)); n != 1 {
			t.Fatalf("the record to damage stands %d times in daemon.db", n)
		}
		return bytes.Replace(raw, []byte(agedDamageMark), []byte(strings.ToUpper(agedDamageMark)), 1)
	})
	damaged, err := os.ReadFile(a.db)
	if err != nil {
		t.Fatal(err)
	}
	refused("a changed order event", "table=event_log rows=1", "automatic repair refused")
	if left, err := os.ReadFile(a.db); err != nil || !bytes.Equal(left, damaged) {
		t.Errorf("the refused start changed the damaged database: %v", err)
	}
	kept, err := filepath.Glob(filepath.Join(filepath.Dir(a.db), "damaged", "*", "daemon.db"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("the damaged database is kept in %v: %v", kept, err)
	}
	if copied, err := os.ReadFile(kept[0]); err != nil || !bytes.Equal(copied, damaged) {
		t.Errorf("the copy kept aside is not the damaged database: %v", err)
	}
	restore()

	d, _ := a.start()
	a.requireAgedOrders(d, agedDamageOrder, agedDamageOrder+1)
	a.requireIntact("with the records put back", d.srv.coreStore)
}
