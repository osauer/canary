// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/chainrec"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// fakeChainLegs is a broker whose option lines deliver the quote, the model
// tick and open interest at set delays after the line opens, and whose pool
// counts the lines other work holds plus the legs held now.
type fakeChainLegs struct {
	quoteAt, modelAt, oiAt time.Duration // negative: never
	seen                   ibkrlib.GreekComponents
	capacity, others       int

	mu          sync.Mutex
	opened      map[string]time.Time
	inFlight    int
	maxInFlight int
	holds       int
}

func newFakeChainLegs(quoteAt, modelAt, oiAt time.Duration) *fakeChainLegs {
	return &fakeChainLegs{quoteAt: quoteAt, modelAt: modelAt, oiAt: oiAt, capacity: 100, opened: map[string]time.Time{},
		seen: ibkrlib.GreekComponents{Delta: true, Gamma: true, Theta: true, Vega: true}}
}

func (f *fakeChainLegs) load() (ibkrlib.MarketDataLoad, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return ibkrlib.MarketDataLoad{LinesCapacity: f.capacity, LinesHeld: f.others + f.inFlight}, true
}

func (f *fakeChainLegs) HoldOption(_ context.Context, underlying, _, expiryYMD string, strike float64, right string) (string, func() error, error) {
	key := ibkrlib.OptionMarketDataKey(underlying, expiryYMD, right, strike)
	f.mu.Lock()
	f.holds++
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.opened[key] = time.Now()
	f.mu.Unlock()
	var once sync.Once
	return key, func() error {
		once.Do(func() {
			f.mu.Lock()
			f.inFlight--
			f.mu.Unlock()
		})
		return nil
	}, nil
}

func (f *fakeChainLegs) arrived(key string, after time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.opened[key]
	return ok && after >= 0 && time.Since(at) >= after
}

func (f *fakeChainLegs) MarketDataForSymbol(key string) (*ibkrlib.MarketData, bool) {
	d := &ibkrlib.MarketData{Symbol: key}
	if f.arrived(key, f.quoteAt) {
		d.Bid, d.Ask, d.Volume, d.VolumeObserved = 1.10, 1.20, 37, true
	}
	if f.arrived(key, f.oiAt) {
		d.OpenInt, d.OpenIntObserved = 4200, true
	}
	return d, true
}

func (f *fakeChainLegs) SubscriptionRejectCh(string) <-chan ibkrlib.SubscriptionRejection { return nil }

func (f *fakeChainLegs) OptionIV(key string) (float64, bool) {
	if f.arrived(key, f.modelAt) {
		return 0.25, true
	}
	return 0, false
}

func (f *fakeChainLegs) OptionGreeksObserved(key string) (ibkrlib.Greeks, ibkrlib.GreekComponents, bool) {
	if !f.arrived(key, f.modelAt) {
		return ibkrlib.Greeks{}, ibkrlib.GreekComponents{}, false
	}
	g := ibkrlib.Greeks{}
	if f.seen.Delta {
		g.Delta = 0.4
	}
	if f.seen.Gamma {
		g.Gamma = 0.03
	}
	if f.seen.Theta {
		g.Theta = -0.05
	}
	if f.seen.Vega {
		g.Vega = 0.11
	}
	return g, f.seen, true
}

func (f *fakeChainLegs) OptionPrevClose(string) (float64, bool) { return 0, false }

func (f *fakeChainLegs) CachedOptionContractID(_, _, _ string, strike float64, right string) (int, bool) {
	id := 100000 + int(strike)*10
	if right == "P" {
		id++
	}
	return id, true
}

func chainTestRows(n int) []rpc.ChainStrike {
	rows := make([]rpc.ChainStrike, n)
	for i := range rows {
		rows[i].Strike = float64(90 + i)
	}
	return rows
}

func testGate(maxLines int) *chainLineGate {
	return &chainLineGate{max: maxLines, reserve: chainrec.LineReserve}
}

// One leg waits once for its quote, model tick and open interest together and
// stops as soon as all three are in. The read before 2026-12 gave the model
// tick one second after the first quote, so a tick at 1.3 s was lost.
func TestChainLegWaitsOnceForQuoteModelAndOpenInterest(t *testing.T) {
	f := newFakeChainLegs(50*time.Millisecond, 1300*time.Millisecond, 1500*time.Millisecond)
	rows := chainTestRows(1)
	began := time.Now()
	legs, busy := readChainLegs(t.Context(), f, testGate(chainMaxLines), f.load, rows, "SYNA", "SYNA", "20300118", true, false, chainLegWindow, time.Now().Add(10*time.Second))
	took := time.Since(began)
	if legs != 1 || busy != 0 {
		t.Fatalf("legs %d busy %d", legs, busy)
	}
	row := rows[0]
	if row.CallBid == nil || row.CallAsk == nil || row.CallIV == nil || row.CallOI == nil {
		t.Fatalf("leg incomplete: %+v", row)
	}
	if row.CallIVStatus != "ok" || row.CallOIStatus != "ok" || row.CallDataStatus != "quoted" {
		t.Fatalf("statuses %q %q %q", row.CallIVStatus, row.CallOIStatus, row.CallDataStatus)
	}
	if row.CallDelta == nil || row.CallGamma == nil || row.CallTheta == nil || row.CallVega == nil {
		t.Fatalf("greeks missing: %+v", row)
	}
	if *row.CallGamma != 0.03 || *row.CallTheta != -0.05 || *row.CallVega != 0.11 {
		t.Fatalf("greeks %v %v %v", *row.CallGamma, *row.CallTheta, *row.CallVega)
	}
	if row.CallVolume == nil || *row.CallVolume != 37 || row.CallConID != 100900 {
		t.Fatalf("volume %v con id %d", row.CallVolume, row.CallConID)
	}
	if row.PutBid != nil || row.PutDataStatus != "" {
		t.Fatalf("call-only read touched the put: %+v", row)
	}
	if took >= chainLegWindow-500*time.Millisecond {
		t.Fatalf("leg held its line %s although everything had arrived by 1.5 s", took)
	}
}

// A Greek or a model tick the broker never sent stays unobserved: nil, never
// zero, and the leg says IV was unavailable.
func TestChainLegKeepsUnobservedValuesNil(t *testing.T) {
	f := newFakeChainLegs(10*time.Millisecond, -1, -1)
	rows := chainTestRows(1)
	readChainLegs(t.Context(), f, testGate(chainMaxLines), f.load, rows, "SYNA", "SYNA", "20300118", true, true, 300*time.Millisecond, time.Now().Add(5*time.Second))
	row := rows[0]
	if row.CallIV != nil || row.CallDelta != nil || row.CallGamma != nil || row.CallOI != nil || row.PutIV != nil || row.PutVega != nil {
		t.Fatalf("unobserved values reported: %+v", row)
	}
	if row.CallIVStatus != "unavailable" || row.PutOIStatus != "unavailable" || row.CallDataStatus != "quoted" {
		t.Fatalf("statuses %q %q %q", row.CallIVStatus, row.PutOIStatus, row.CallDataStatus)
	}

	f = newFakeChainLegs(10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond)
	f.seen = ibkrlib.GreekComponents{Delta: true}
	rows = chainTestRows(1)
	readChainLegs(t.Context(), f, testGate(chainMaxLines), f.load, rows, "SYNA", "SYNA", "20300118", false, true, time.Second, time.Now().Add(5*time.Second))
	if rows[0].PutDelta == nil || rows[0].PutGamma != nil || rows[0].PutTheta != nil || rows[0].PutVega != nil {
		t.Fatalf("a sentinel Greek read as observed: %+v", rows[0])
	}
}

// With lines free, a read runs far more than four legs at once, and never
// more than the gate's ceiling. The read before 2026-12 ran four.
func TestChainLegsUseFreeLines(t *testing.T) {
	f := newFakeChainLegs(100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond)
	f.others = 10
	rows := chainTestRows(20)
	legs, busy := readChainLegs(t.Context(), f, testGate(chainMaxLines), f.load, rows, "SYNA", "SYNA", "20300118", true, true, chainLegWindow, time.Now().Add(10*time.Second))
	if legs != 40 || busy != 0 {
		t.Fatalf("legs %d busy %d", legs, busy)
	}
	if f.maxInFlight <= 4 || f.maxInFlight > chainMaxLines {
		t.Fatalf("legs in flight peaked at %d, want more than 4 and at most %d", f.maxInFlight, chainMaxLines)
	}
	for _, row := range rows {
		if row.CallIV == nil || row.PutIV == nil {
			t.Fatalf("leg not read: %+v", row)
		}
	}
}

// Legs never take the lines kept free for quotes, protection and order entry:
// with 23 lines free and a reserve of 20, at most 3 legs are in flight (the
// read before 2026-12 ran four whatever the pool held).
func TestChainLegsKeepTheLineReserve(t *testing.T) {
	f := newFakeChainLegs(50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond)
	f.others = 77
	rows := chainTestRows(6)
	_, busy := readChainLegs(t.Context(), f, testGate(chainMaxLines), f.load, rows, "SYNA", "SYNA", "20300118", true, true, chainLegWindow, time.Now().Add(10*time.Second))
	if busy != 0 {
		t.Fatalf("%d legs found no line although lines kept coming free", busy)
	}
	if want := f.capacity - f.others - chainrec.LineReserve; f.maxInFlight > want || f.maxInFlight == 0 {
		t.Fatalf("legs in flight peaked at %d with %d lines above the reserve", f.maxInFlight, want)
	}
}

// With the pool at the reserve, no leg opens a line: each is reported as not
// read, and a chain.fetch would have been refused before it started.
func TestChainLegsAtTheReserveOpenNothing(t *testing.T) {
	f := newFakeChainLegs(10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond)
	f.others = f.capacity - chainrec.LineReserve
	gate := testGate(chainMaxLines)
	if !gate.poolAtReserve(f.load) {
		t.Fatal("pool at the reserve not recognised")
	}
	rows := chainTestRows(3)
	legs, busy := readChainLegs(t.Context(), f, gate, f.load, rows, "SYNA", "SYNA", "20300118", true, true, chainLegWindow, time.Now().Add(200*time.Millisecond))
	if f.holds != 0 || busy != legs {
		t.Fatalf("holds %d busy %d of %d", f.holds, busy, legs)
	}
	if rows[0].CallDataStatus != chainLineBusyStatus || rows[0].CallBid != nil {
		t.Fatalf("busy leg %+v", rows[0])
	}
	if !errors.Is(chainLinesBusyError{}, context.DeadlineExceeded) {
		t.Fatal("a busy pool must read as a retryable timeout")
	}
}

// Concurrent reads share one ceiling: two reads on one gate never hold more
// lines together than the gate allows.
func TestChainLegsShareOneCeiling(t *testing.T) {
	f := newFakeChainLegs(80*time.Millisecond, 80*time.Millisecond, 80*time.Millisecond)
	gate := testGate(6)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			readChainLegs(t.Context(), f, gate, f.load, chainTestRows(8), "SYNA", "SYNA", "20300118", true, true, chainLegWindow, time.Now().Add(10*time.Second))
		})
	}
	wg.Wait()
	if f.maxInFlight > 6 || f.maxInFlight < 2 {
		t.Fatalf("two reads held %d lines at once on a gate of 6", f.maxInFlight)
	}
	if gate.held != 0 || gate.opening != 0 {
		t.Fatalf("gate leaked: held %d opening %d", gate.held, gate.opening)
	}
}

func TestChainFetchRefusesWidthAboveTheLineCap(t *testing.T) {
	s := newTestServer(t)
	for _, params := range []string{
		fmt.Sprintf(`{"symbol":"SYNA","expiry":"2030-01-18","width":%d}`, chainMaxWidth+1),
		`{"symbol":"SYNA","expiry":"2030-01-18","width":-1}`,
		`{"symbol":"SYNA","expiry":"2030-01-18","width":5,"center_strike":-90}`,
	} {
		_, err := s.handleChainFetch(t.Context(), &rpc.Request{ID: "t", Method: rpc.MethodChainFetch, Params: json.RawMessage(params)})
		if _, bad := errors.AsType[*badRequestError](err); !bad {
			t.Fatalf("%s: err %v, want a bad request", params, err)
		}
	}
	_, err := s.handleChainFetch(t.Context(), &rpc.Request{ID: "t", Method: rpc.MethodChainFetch, Params: json.RawMessage(fmt.Sprintf(`{"symbol":"SYNA","expiry":"2030-01-18","width":%d,"center_strike":90}`, chainMaxWidth))})
	if _, bad := errors.AsType[*badRequestError](err); bad || err == nil {
		t.Fatalf("width %d refused or served without a broker: %v", chainMaxWidth, err)
	}
}

// center_strike moves the window; is_atm stays on the strike nearest spot.
func TestChainWindowCentresAwayFromTheMoney(t *testing.T) {
	var listed []float64
	for k := 50.0; k <= 150; k += 5 {
		listed = append(listed, k)
	}
	rows := chainRowsAroundStrike(listed, 101, 88, 2)
	want := []float64{80, 85, 90, 95, 100}
	if len(rows) != len(want) {
		t.Fatalf("rows %+v", rows)
	}
	for i, row := range rows {
		if row.Strike != want[i] || row.IsATM != (row.Strike == 100) {
			t.Fatalf("row %d: %+v", i, row)
		}
	}
	edge := chainRowsAroundStrike(listed, 101, 40, 2)
	if len(edge) != 5 || edge[0].Strike != 50 || edge[4].Strike != 70 || edge[0].IsATM {
		t.Fatalf("window at the listing's edge: %+v", edge)
	}
	grid := heuristicChainRows(100, 5, 88, 1)
	if len(grid) != 3 || grid[0].Strike != 85 || grid[2].Strike != 95 {
		t.Fatalf("generic grid %+v", grid)
	}
	for _, row := range grid {
		if row.IsATM {
			t.Fatalf("an away-from-the-money grid marked %v at the money", row.Strike)
		}
	}
	if spot := chainRowsFromListedStrikes(listed, 101, 1); len(spot) != 3 || spot[1].Strike != 100 || !spot[1].IsATM {
		t.Fatalf("spot-centred rows %+v", spot)
	}
}
