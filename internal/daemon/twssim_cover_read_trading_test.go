// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// fullBook is the positions list with its quotes and Greeks, as a client
// reads it.
func (d *simDesk) fullBook() *rpc.PositionsResult {
	d.t.Helper()
	pos, err := d.srv.handlePositionsList(d.t.Context(), &rpc.Request{})
	if err != nil {
		return nil
	}
	return pos
}

// CR1. The cover rule reads the held rows alone, without the quotes and
// Greeks of the positions list. It judges every sale on the option book as it
// would on the full list: shares partly under sold calls, a long call held
// against them, and a sold call or a sale of the shares that is still working
// or waits staged. A book the broker has not sent whole holds every sale on
// both.
func TestSimulatedTWSCoverRuleJudgesTheRowsAloneAsTheFullList(t *testing.T) {
	book, longID, shortID := coverBook(t, 350, 1)
	book.SetPosition(shortID, -3, 80)
	d, exps := optionDesk(t, book, true)
	d.waitFor("a current book", 30*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && bookCurrent(*pos.Authority) && len(pos.Options) > 0
	})
	scope := d.srv.currentBrokerStateScope()
	drafts := map[string]rpc.OrderDraft{}
	for _, shares := range []int{50, 150, 151, 250, 350} {
		drafts[fmt.Sprintf("%d shares", shares)] = rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: shares, Contract: rpc.ContractParams{ConID: planSYNA, Symbol: "SYNA", SecType: "STK"}}
	}
	for _, row := range d.fullBook().Options {
		if row.Quantity > 0 {
			drafts[fmt.Sprintf("%s %s %v%s", row.Symbol, row.Expiry, row.Strike, row.Right)] = rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: 1,
				Contract: rpc.ContractParams{ConID: row.ConID, Symbol: row.Symbol, SecType: "OPT", Right: row.Right, Expiry: row.Expiry}}
		}
	}
	otherCall := d.optionContract(exps[2], 55, "C").ConID
	pending := []ibkr.OrderLifecycleEvent{{Type: ibkr.OrderLifecycleEventOpenOrder, Account: scope.Account, Status: "Submitted", Symbol: "SYNA", SecType: "OPT", ConID: otherCall,
		Action: "SELL", Right: "C", Expiry: exps[2], Multiplier: 100, TotalQuantity: 1, Remaining: 1}}
	staged := []rpc.StagedOrder{{Symbol: "SYNA", SecType: "OPT", ConID: otherCall, Action: rpc.OrderActionSell, Right: "C", Expiry: exps[2], Multiplier: 100, Quantity: 1}}
	judge := func(pos *rpc.PositionsResult, draft rpc.OrderDraft, orders []ibkr.OrderLifecycleEvent, staged []rpc.StagedOrder, working map[int]float64) string {
		if b := uncoveredShortBlocker(withPendingSoldCalls(pos, draft.Contract.Symbol, scope, orders, staged), scope, draft, workingSales(working)); b != nil {
			return b.Message
		}
		return ""
	}

	full := d.fullBook()
	rows, skip := d.srv.coverPositions(t.Context())
	if skip || rows == nil || !bookCurrent(*rows.Authority) || rows.Authority.Scope != full.Authority.Scope {
		t.Fatalf("the rows' authority: %+v, want the full list's %+v", rows, full.Authority)
	}
	for _, symbol := range []string{"SYNA", "SYNB"} {
		if got, want := bookdelta.UnderlyingCover(rows, symbol), bookdelta.UnderlyingCover(full, symbol); !reflect.DeepEqual(got, want) || len(want.Options) == 0 {
			t.Fatalf("%s cover from the rows alone %+v, from the full list %+v", symbol, got, want)
		}
	}
	for _, tc := range []struct {
		name    string
		orders  []ibkr.OrderLifecycleEvent
		staged  []rpc.StagedOrder
		working map[int]float64
		refused []string // of the sales of SYNA shares and of the held long call
	}{
		// Three calls sold, one covered by the long call: 200 of the 350
		// shares are spoken for, 300 once the long call goes.
		{"nothing else working", nil, nil, nil, []string{"151 shares", "250 shares", "350 shares"}},
		{"a sold call working", pending, nil, nil, []string{"150 shares", "151 shares", "250 shares", "350 shares", "long call"}},
		{"a sold call staged", nil, staged, nil, []string{"150 shares", "151 shares", "250 shares", "350 shares", "long call"}},
		{"a sale of 100 shares working", nil, nil, map[int]float64{planSYNA: 100}, []string{"150 shares", "151 shares", "250 shares", "350 shares", "long call"}},
	} {
		var refused []string
		for _, name := range slices.Sorted(maps.Keys(drafts)) {
			draft := drafts[name]
			got, want := judge(rows, draft, tc.orders, tc.staged, tc.working), judge(full, draft, tc.orders, tc.staged, tc.working)
			if got != want {
				t.Errorf("%s, sale of %s: %q on the rows alone, %q on the full list", tc.name, name, got, want)
			}
			switch {
			case got == "" || draft.Contract.Symbol != "SYNA":
			case draft.Contract.ConID == longID:
				refused = append(refused, "long call")
			default:
				refused = append(refused, name)
			}
		}
		slices.Sort(refused)
		slices.Sort(tc.refused)
		if !slices.Equal(refused, tc.refused) {
			t.Errorf("%s: refused %v, want %v", tc.name, refused, tc.refused)
		}
	}

	d.sim.SetPortfolioLoaded(false, false)
	d.sim.DropSessions()
	d.driveUntil("a session whose book is held", 90*time.Second, func() bool {
		full = d.fullBook()
		return full != nil && !bookCurrent(*full.Authority)
	})
	rows, _ = d.srv.coverPositions(t.Context())
	for name, draft := range drafts {
		got, want := judge(rows, draft, nil, nil, nil), judge(full, draft, nil, nil, nil)
		if got == "" || got != want {
			t.Errorf("a held book, sale of %s: %q on the rows alone, %q on the full list; want both to wait", name, got, want)
		}
	}
}

// CR2. A basket reads the market for the legs it sells, not the whole book
// again for each of them: every leg's cover check once asked for a quote of
// every held stock, and 25 legs did not fit the basket's deadline.
func TestSimulatedTWSBasketPreviewQuotesEachLineOnlyForItself(t *testing.T) {
	const first, lines = 920000, 8
	setSessions(t, true)
	book := twssim.Default()
	for i := range lines {
		symbol := fmt.Sprintf("SYQ%c", 'A'+i)
		book.AddInstrument(twssim.Instrument{ConID: first + i, Symbol: symbol, SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", LongName: "SYNTHETIC " + symbol, Price: 40, Spread: 0.02})
		book.SetPosition(first+i, 4, 40)
	}
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	d.waitFor("the whole book", 30*time.Second, func() bool { pos := d.fullBook(); return pos != nil && len(pos.Stocks) == lines+1 })
	quoted := func(i int) (n int) {
		for _, f := range d.sim.Recorder().Frames() {
			if f.Name == "reqMktData" && (slices.Contains(f.Fields, strconv.Itoa(first+i)) || slices.Contains(f.Fields, fmt.Sprintf("SYQ%c", 'A'+i))) {
				n++
			}
		}
		return n
	}
	before := make([]int, lines)
	for i := range before {
		before[i] = quoted(i)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, Origin: rpc.OrderOriginAgent})
	if rerr != nil || res.EligibleCount != lines+1 {
		t.Fatalf("basket preview: %+v, %d of %d legs eligible", rerr, res.EligibleCount, lines+1)
	}
	// Each line is quoted once for its leg and once for the basket's own
	// positions list. The daemon's other readers add a few on single lines, so
	// the whole book is counted; a quote of every line for every leg makes nine
	// a line.
	total := 0
	for i := range before {
		total += quoted(i) - before[i]
	}
	t.Logf("%d quotes of %d lines", total, lines)
	if total < lines || total > 5*lines {
		t.Errorf("%d lines were quoted %d times for a basket that sells each once", lines, total)
	}
}

// CR3. A later leg's cover check sees the fill of the leg before it. 100
// shares and a long call each cover the one sold call, so either may be sold;
// the basket's first leg sells the call and fills, and the leg that would sell
// the shares is refused and sends nothing.
func TestSimulatedTWSALaterLegSeesTheFillThatTookTheOtherCover(t *testing.T) {
	book, longID, _ := coverBook(t, 100, 1)
	d, _ := optionDesk(t, book, true)
	d.waitFor("a current book", 30*time.Second, func() bool {
		pos := d.fullBook()
		return pos != nil && bookCurrent(*pos.Authority) && len(pos.Options) > 0
	})
	pos, err := d.srv.reducePositions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leg := func(conID int) reduction.Candidate {
		for _, row := range append(slices.Clone(pos.Stocks), pos.Options...) {
			if row.ConID == conID {
				return reduction.Candidate{Row: row, Qty: int(row.Quantity)}
			}
		}
		t.Fatalf("contract %d is not held", conID)
		return reduction.Candidate{}
	}
	call, shares := leg(longID), leg(planSYNA)
	if got, _ := d.srv.reduceLegPrepare(t.Context(), shares, 0, "", nil); len(got.Blockers) > 0 {
		t.Fatalf("the shares while the long call still covers: %+v", got.Blockers)
	}
	sold := d.srv.reduceLegSubmit(t.Context(), call, 0, rpc.OrderOriginAgent, "", nil)
	if !sold.Placed {
		t.Fatalf("the sale of the long call: %+v", sold.Blockers)
	}
	d.waitStatus(sold.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	got := d.srv.reduceLegSubmit(t.Context(), shares, 0, rpc.OrderOriginAgent, "", nil)
	if got.Placed || len(got.Blockers) == 0 || !strings.Contains(got.Blockers[0].Message, "would leave 1 short call on SYNA uncovered") {
		t.Fatalf("the shares after the long call was sold: placed %v, blockers %+v; want the uncovered-short refusal", got.Placed, got.Blockers)
	}
	if sent := d.realPlaces(); len(sent) != 1 || sent[0].ConID != longID {
		t.Fatalf("orders on the wire: %+v, want the call alone", sent)
	}
}
