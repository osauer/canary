// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The scenarios below drive pkg/ibkr's Connector alone against the simulated
// broker, with no daemon: the daemon never opens a short, but the library
// lets a client of its own do so.

const libClientID = 31

var libStock = ibkr.Contract{ConID: 900002, Symbol: "SYNB", SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD"}

// libClient is a library client on the simulated broker and what it heard.
type libClient struct {
	t    *testing.T
	sim  *twssim.Server
	conn *ibkr.Connector
	bind ibkr.ConnectorSessionBinding

	mu    sync.Mutex
	heard []ibkr.OrderLifecycleEvent
}

func startLibClient(t *testing.T, opts twssim.Options) *libClient {
	t.Helper()
	requireSimTier(t)
	return libClientOn(t, startSim(t, opts))
}

// libClientOn is a library client on a simulated broker already running.
func libClientOn(t *testing.T, sim *twssim.Server) *libClient {
	t.Helper()
	c := &libClient{t: t, sim: sim}
	cfg := ibkr.DefaultConfig()
	cfg.Host, cfg.Port, cfg.ClientID, cfg.Account = "127.0.0.1", c.sim.Port(), libClientID, twssim.DefaultAccount
	cfg.UseTLS, cfg.EnableTLSFallback, cfg.AutoReconnect = false, false, false
	c.conn = ibkr.NewConnector(&ibkr.ConnectorConfig{BaseConfig: cfg})
	c.conn.RegisterOrderLifecycleHandler(func(ev ibkr.OrderLifecycleEvent) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.heard = append(c.heard, ev)
	})
	if err := c.conn.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.conn.Stop() })
	if err := c.conn.RequestAccountUpdates(twssim.DefaultAccount); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if c.bind, ok = c.conn.CaptureSession(); !ok {
		t.Fatal("no session")
	}
	return c
}

func (c *libClient) eventually(what string, ok func() bool) {
	c.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatalf("never saw: %s; the broker holds %+v", what, c.sim.Book().Orders())
		}
	}
}

// short sends a short entry with its attached stop and returns both ids.
func (c *libClient) short(ref string, shares int, limit, stop float64) (entry, child int) {
	c.t.Helper()
	var err error
	if entry, err = c.conn.ReserveOrderIDForSession(c.bind); err != nil {
		c.t.Fatal(err)
	}
	if child, err = c.conn.ReserveOrderIDForSession(c.bind); err != nil {
		c.t.Fatal(err)
	}
	contract := libStock
	if err := c.conn.SubmitShortStockEntryStopForSessionGuarded(c.t.Context(), c.bind, &contract, &ibkr.RawOrder{
		OrderID: entry, ClientID: libClientID, Account: twssim.DefaultAccount, OrderRef: ref + "-entry",
		Action: "SELL", OrderType: "LMT", LmtPrice: limit, TotalQty: shares, TIF: "DAY", OpenClose: "O",
	}, child, ref+"-stop", stop, nil); err != nil {
		c.t.Fatal(err)
	}
	return entry, child
}

func (c *libClient) send(o ibkr.RawOrder) {
	c.t.Helper()
	contract := libStock
	o.ClientID, o.Account = libClientID, twssim.DefaultAccount
	if err := c.conn.SubmitOrderForSessionGuarded(c.t.Context(), c.bind, &contract, &o, nil); err != nil {
		c.t.Fatal(err)
	}
}

func (c *libClient) cancel(id int) {
	c.t.Helper()
	if err := c.conn.CancelOrderForSession(c.bind, id); err != nil {
		c.t.Fatal(err)
	}
}

func (c *libClient) whatIf(action string, shares int, limit float64) ibkr.OrderWhatIfResult {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancel()
	contract := libStock
	res, err := c.conn.PreviewOrderWhatIfForSession(ctx, c.bind, &contract, &ibkr.RawOrder{ClientID: libClientID, Account: twssim.DefaultAccount,
		Action: action, OrderType: "LMT", LmtPrice: limit, TotalQty: shares, TIF: "DAY", OpenClose: "O"})
	if err != nil {
		c.t.Fatal(err)
	}
	return res
}

func (c *libClient) order(id int) twssim.Order {
	for _, o := range c.sim.Book().Orders() {
		if o.OrderID == id {
			return o
		}
	}
	return twssim.Order{}
}

func (c *libClient) status(id int, want string) {
	c.t.Helper()
	c.eventually("order at "+want, func() bool { return c.order(id).Status == want })
}

// position waits until the client's own account stream shows the shares.
func (c *libClient) position(want float64) {
	c.t.Helper()
	c.eventually("the position on the account stream", func() bool {
		rows, _, err := c.conn.CachedPositionsWithHealth()
		got := 0.0
		for _, r := range rows {
			if r.Contract.ConID == libStock.ConID {
				got += r.Position
			}
		}
		return err == nil && got == want
	})
}

// openRefs are the references of the open orders the broker lists.
func (c *libClient) openRefs() []string {
	c.t.Helper()
	snap, err := c.conn.SnapshotOpenOrders(c.t.Context())
	if err != nil || !snap.Complete {
		c.t.Fatalf("open orders: complete=%t %v", snap.Complete, err)
	}
	var refs []string
	for _, o := range snap.Orders {
		if !slices.Contains(refs, o.OrderRef) {
			refs = append(refs, o.OrderRef)
		}
	}
	slices.Sort(refs)
	return refs
}

// filled sums the signed shares the broker's executions report by reference.
func (c *libClient) filled() map[string]float64 {
	c.t.Helper()
	snap, err := c.conn.FetchExecutions(c.t.Context(), twssim.DefaultAccount, 5*time.Second)
	if err != nil || !snap.Complete {
		c.t.Fatalf("executions: complete=%t %v", snap.Complete, err)
	}
	out := map[string]float64{}
	for _, x := range snap.Executions {
		shares := x.Shares
		if x.ExecutionSide == "SLD" {
			shares = -shares
		}
		out[x.OrderRef] += shares
	}
	return out
}

func (c *libClient) heardError(id, code int) {
	c.t.Helper()
	c.eventually("the broker's error", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return slices.ContainsFunc(c.heard, func(ev ibkr.OrderLifecycleEvent) bool { return ev.OrderID == id && ev.ErrorCode == code })
	})
}

// L1. A short entry rests with its buy stop waiting, fills, and the stop
// then works at the broker and closes the short when the price rises. The
// broker's records tie both fills to the client's references.
func TestSimulatedTWSLibraryShortEntryAndItsStop(t *testing.T) {
	c := startLibClient(t, twssim.Options{})
	entry, stop := c.short("s1", 100, 121, 126)
	c.status(entry, "Submitted")
	c.status(stop, "PreSubmitted")
	if refs := c.openRefs(); !slices.Equal(refs, []string{"s1-entry", "s1-stop"}) {
		t.Fatalf("open orders %v", refs)
	}
	// The simulator fills a resting limit when the exchange says so.
	if err := c.sim.Fill(entry, 0, 121); err != nil {
		t.Fatal(err)
	}
	c.status(stop, "Submitted")
	c.position(-100)
	c.sim.Book().SetPrice(libStock.ConID, 125.99)
	if got := c.order(stop).Status; got != "Submitted" {
		t.Fatalf("the stop is %s under its price", got)
	}
	c.sim.Book().SetPrice(libStock.ConID, 126)
	c.status(stop, "Filled")
	c.position(0)
	if got := c.filled(); got["s1-entry"] != -100 || got["s1-stop"] != 100 {
		t.Fatalf("fills by reference %v", got)
	}
}

// L2. The entry is cancelled before it fills. Whether the broker ends the
// stop with it is not documented, so both are driven: a client that cancels
// a stop still listed ends flat with nothing working.
func TestSimulatedTWSLibraryCancelledShortEntry(t *testing.T) {
	for _, tc := range []struct {
		name, option string
		left         []string
	}{
		{"stop stays", "", []string{"s2-stop"}},
		{"stop goes with it", twssim.ChildCancelled, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startLibClient(t, twssim.Options{ChildOnParentCancel: tc.option})
			entry, stop := c.short("s2", 100, 121, 126)
			c.status(stop, "PreSubmitted")
			c.cancel(entry)
			c.status(entry, "Cancelled")
			if len(tc.left) > 0 {
				if refs := c.openRefs(); !slices.Equal(refs, tc.left) {
					t.Fatalf("open after the cancel %v, want %v", refs, tc.left)
				}
				c.cancel(stop)
			}
			c.status(stop, "Cancelled")
			c.sim.Book().SetPrice(libStock.ConID, 130)
			if refs := c.openRefs(); len(refs) != 0 || len(c.filled()) != 0 {
				t.Fatalf("after the clean-up: open %v, fills %v", refs, c.filled())
			}
		})
	}
}

// L3. A short entry fills in part. Its stop waits for the whole entry, so
// the shares sold have none: the client ends the entry and its stop and
// rests a trailing buy stop for what it is short, which then closes it.
func TestSimulatedTWSLibraryPartlyFilledShortIsProtected(t *testing.T) {
	c := startLibClient(t, twssim.Options{})
	c.sim.ArmFault(twssim.Fault{Kind: twssim.FaultPartial, Quantity: 40})
	entry, stop := c.short("s3", 100, 121, 126)
	c.position(-40)
	if o := c.order(stop); o.Status != "PreSubmitted" || o.Quantity != 100 {
		t.Fatalf("the stop of a partly filled entry is %s for %g", o.Status, o.Quantity)
	}
	c.cancel(entry)
	c.cancel(stop)
	c.status(stop, "Cancelled")
	c.send(ibkr.RawOrder{OrderRef: "s3-trail", Action: "BUY", OrderType: "TRAIL", TotalQty: 40, TrailStopPrice: 126, AuxPrice: 6, TIF: "GTC", TriggerMethod: 2, OpenClose: "C"})
	c.eventually("the trailing stop", func() bool { return slices.Equal(c.openRefs(), []string{"s3-trail"}) })
	c.sim.Book().SetPrice(libStock.ConID, 110) // the stop follows down to 116
	c.sim.Book().SetPrice(libStock.ConID, 116)
	c.position(0)
	if got := c.filled(); got["s3-entry"] != -40 || got["s3-trail"] != 40 {
		t.Fatalf("fills by reference %v", got)
	}
}

// L4. Covering does not touch the attached stop: it keeps its full size, so
// the client resizes it after a part cover and cancels it after the last
// share, or its election would open a long.
func TestSimulatedTWSLibraryCoversAShort(t *testing.T) {
	c := startLibClient(t, twssim.Options{})
	entry, stop := c.short("s4", 100, 119, 126)
	c.status(entry, "Filled")
	c.status(stop, "Submitted")
	c.send(ibkr.RawOrder{OrderRef: "s4-part", Action: "BUY", OrderType: "LMT", LmtPrice: 121, TotalQty: 30, TIF: "DAY", OpenClose: "C"})
	c.position(-70)
	if o := c.order(stop); o.Quantity != 100 || o.Status != "Submitted" {
		t.Fatalf("after a part cover the stop is %s for %g, want it untouched", o.Status, o.Quantity)
	}
	c.send(ibkr.RawOrder{OrderID: stop, ParentID: entry, OrderRef: "s4-stop", Action: "BUY", OrderType: "STP", AuxPrice: 126, TotalQty: 70, TIF: "GTC", TriggerMethod: 2, OpenClose: "C"})
	c.eventually("the resized stop", func() bool { o := c.order(stop); return o.Quantity == 70 && o.Status == "Submitted" })
	c.send(ibkr.RawOrder{OrderRef: "s4-rest", Action: "BUY", OrderType: "LMT", LmtPrice: 121, TotalQty: 70, TIF: "DAY", OpenClose: "C"})
	c.position(0)
	if refs := c.openRefs(); !slices.Equal(refs, []string{"s4-stop"}) {
		t.Fatalf("open after the cover %v, want the stop still working", refs)
	}
	c.cancel(stop)
	c.status(stop, "Cancelled")
	c.sim.Book().SetPrice(libStock.ConID, 130)
	c.position(0)
	if refs := c.openRefs(); len(refs) != 0 {
		t.Fatalf("still open %v", refs)
	}
}

// L5. A name that cannot be borrowed is refused on the preview and on the
// entry, whose stop goes with it. Too few shares hold the entry instead: it
// reads Inactive after 404, stays listed, and fills once shares are found or
// ends when the client cancels it.
func TestSimulatedTWSLibraryShortWithoutSharesToBorrow(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		c := startLibClient(t, twssim.Options{})
		if err := c.sim.Book().SetBorrow(libStock.ConID, twssim.Borrow{NotShortable: true}); err != nil {
			t.Fatal(err)
		}
		res := c.whatIf("SELL", 100, 119)
		if res.Status != ibkr.OrderWhatIfStatusRejected || !strings.Contains(res.Message, "short sale") {
			t.Fatalf("preview %+v, want the refusal", res)
		}
		entry, stop := c.short("s5", 100, 119, 126)
		c.heardError(entry, 201)
		c.status(stop, "Cancelled")
		if refs := c.openRefs(); len(refs) != 0 || len(c.filled()) != 0 {
			t.Fatalf("after the refusal: open %v, fills %v", refs, c.filled())
		}
	})
	t.Run("held", func(t *testing.T) {
		c := startLibClient(t, twssim.Options{})
		if err := c.sim.Book().SetBorrow(libStock.ConID, twssim.Borrow{Shares: 10}); err != nil {
			t.Fatal(err)
		}
		entry, stop := c.short("s5", 100, 119, 126)
		c.heardError(entry, 404)
		c.status(entry, "Inactive")
		c.eventually("why the entry is held", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return slices.ContainsFunc(c.heard, func(ev ibkr.OrderLifecycleEvent) bool {
				return ev.OrderID == entry && ev.Status == "Inactive" && ev.WhyHeld == "locate"
			})
		})
		if refs := c.openRefs(); !slices.Equal(refs, []string{"s5-entry", "s5-stop"}) {
			t.Fatalf("a held entry is not listed open: %v", refs)
		}
		if err := c.sim.LocateShares(libStock.ConID, 5000); err != nil {
			t.Fatal(err)
		}
		c.status(entry, "Filled")
		c.status(stop, "Submitted")
		c.position(-100)
	})
	t.Run("held, then cancelled", func(t *testing.T) {
		c := startLibClient(t, twssim.Options{ChildOnParentCancel: twssim.ChildCancelled})
		if err := c.sim.Book().SetBorrow(libStock.ConID, twssim.Borrow{Shares: 10}); err != nil {
			t.Fatal(err)
		}
		entry, stop := c.short("s5", 100, 119, 126)
		c.heardError(entry, 404)
		c.status(entry, "Inactive")
		c.cancel(entry)
		c.eventually("the cancel at the client", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return slices.ContainsFunc(c.heard, func(ev ibkr.OrderLifecycleEvent) bool { return ev.OrderID == entry && ev.Status == "Cancelled" })
		})
		c.status(stop, "Cancelled")
		if err := c.sim.LocateShares(libStock.ConID, 5000); err != nil {
			t.Fatal(err)
		}
		if refs := c.openRefs(); len(refs) != 0 || len(c.filled()) != 0 {
			t.Fatalf("after cancelling a held entry: open %v, fills %v", refs, c.filled())
		}
	})
}

// L6. Before a short: the shares to borrow with the time they arrived and
// the day's fee with its date. A name the broker says nothing about reads as
// unobserved and as no fee history, never as zero.
func TestSimulatedTWSLibraryReadsBorrowBeforeAShort(t *testing.T) {
	c := startLibClient(t, twssim.Options{})
	if err := c.sim.Book().SetBorrow(libStock.ConID, twssim.Borrow{Shares: 250_000, FeeRate: 0.35}); err != nil {
		t.Fatal(err)
	}
	quote := func(contract ibkr.Contract, borrow bool) *ibkr.MarketData {
		key, err := c.conn.SubscribeMarketDataWithContractForSession(t.Context(), c.bind, contract, nil)
		if err != nil {
			t.Fatal(err)
		}
		var md *ibkr.MarketData
		c.eventually("the quote of "+contract.Symbol, func() bool {
			var ok bool
			md, ok = c.conn.MarketDataForSymbol(key)
			return ok && md.AvgVolume > 0 && (md.ShortableObserved || !borrow)
		})
		return md
	}
	started := time.Now()
	if md := quote(libStock, true); md.ShortableShares != 250_000 || md.ShortableTickAt.Before(started) {
		t.Fatalf("shares to borrow %d at %s", md.ShortableShares, md.ShortableTickAt)
	}
	bars, err := c.conn.FetchHistoricalDailyFeeRates(t.Context(), libStock, 7, 5*time.Second)
	if err != nil || len(bars) == 0 || bars[len(bars)-1].Close != 0.35 || time.Since(bars[len(bars)-1].Time) > 6*24*time.Hour {
		t.Fatalf("fee history %+v, %v", bars, err)
	}
	unknown := ibkr.Contract{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"}
	if md := quote(unknown, false); md.ShortableObserved || !md.ShortableTickAt.IsZero() {
		t.Fatalf("a name without borrow data reads as %d shares observed", md.ShortableShares)
	}
	if bars, err := c.conn.FetchHistoricalDailyFeeRates(t.Context(), unknown, 7, 5*time.Second); err == nil {
		t.Fatalf("a name without a fee answered %+v", bars)
	}
}

// L7. The pre-trade margin check: the account's excess liquidity from the
// one-shot summary, the preview's margin after the order, and the account
// after the fill agree. An order the account cannot carry is refused on the
// preview and on the entry.
func TestSimulatedTWSLibraryChecksMarginBeforeAShort(t *testing.T) {
	c := startLibClient(t, twssim.Options{})
	read := func() *ibkr.RawAccountSummary {
		s, from, err := c.conn.RequestAccountSummaryWithProvenance(t.Context(), 5*time.Second)
		if err != nil || from != ibkr.AccountSummaryProvenanceRequest || s.ExcessLiquidity == nil || s.MaintenanceMargin == nil || time.Since(s.AsOf) > time.Minute {
			t.Fatalf("account summary %+v from %q: %v", s, from, err)
		}
		return s
	}
	before := read()
	res := c.whatIf("SELL", 100, 119.98)
	if res.Status != ibkr.OrderWhatIfStatusAccepted || res.Margin.MaintenanceMarginBefore == nil || res.Margin.MaintenanceMarginAfter == nil || res.Margin.EquityWithLoanAfter == nil {
		t.Fatalf("preview %+v", res)
	}
	if *res.Margin.MaintenanceMarginBefore != *before.MaintenanceMargin || *res.Margin.MaintenanceMarginAfter <= *before.MaintenanceMargin {
		t.Fatalf("preview margin %.2f to %.2f, the account has %.2f", *res.Margin.MaintenanceMarginBefore, *res.Margin.MaintenanceMarginAfter, *before.MaintenanceMargin)
	}
	want := *res.Margin.EquityWithLoanAfter - *res.Margin.MaintenanceMarginAfter
	entry, _ := c.short("s7", 100, 119.98, 126)
	c.status(entry, "Filled")
	// The mark is the last price, two cents over the sale: 2 dollars of
	// equity and 60 cents of margin.
	if after := read(); math.Abs(*after.ExcessLiquidity-want) > 3 || *after.ExcessLiquidity >= *before.ExcessLiquidity {
		t.Fatalf("excess liquidity %.2f to %.2f, the preview said %.2f", *before.ExcessLiquidity, *after.ExcessLiquidity, want)
	}
	if res := c.whatIf("SELL", 5000, 119.98); res.Status != ibkr.OrderWhatIfStatusRejected || !strings.Contains(res.Message, "MARGIN") {
		t.Fatalf("an oversized short previewed as %+v", res)
	}
	big, stop := c.short("s7b", 5000, 119.98, 126)
	c.heardError(big, 201)
	c.status(stop, "Cancelled")
	c.position(-100)
}
