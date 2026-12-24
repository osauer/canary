// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	ibkr "github.com/osauer/canary/v4/pkg/ibkr"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

const hedgeMandate = `
[mandate]
max_loss_pct = 30.0
vol_target_pct = 15.0
tax_reserve_base = 1000.0
started_at = "2026-10-01"
gap_shock_pct = 25.0
gap_room_pct = 33.3
`

// hedgeDesk is a daemon on a simulated account holding 300 SPY, whose policy
// carries a mandate and then tables.
func hedgeDesk(t *testing.T, tables string) *simDesk {
	t.Helper()
	book := twssim.FuturesBook(simNow(t))
	book.SetPosition(900001, 0, 0)
	book.SetPosition(756733, 300, 580)
	setSessions(t, true)
	return startSimDeskPolicies(t, twssim.Options{Book: book}, true, func(dir string) {
		path := filepath.Join(dir, "risk-policy.toml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, []byte(hedgeMandate+tables)...), 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

// hedgePreview asks for the hedge once the mandate has its price history,
// which the daemon otherwise reads on its own within a minute.
func (d *simDesk) hedgePreview() rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	d.srv.refreshMandateHistoryOnce(d.t.Context())
	if _, rerr := dispatchJSON[rpc.MandateRiskResult](d.t, d.srv, rpc.MethodMandateRisk, rpc.MandateRiskParams{Refresh: true}); rerr != nil {
		d.t.Fatalf("mandate: %+v", rerr)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](d.t, d.srv, rpc.MethodTradeProposalsReducePortfolioPreview, rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeHedge, Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("hedge preview: %+v", rerr)
	}
	return res
}

func (d *simDesk) hedgeSubmit(preview rpc.TradeProposalReducePortfolioResult) rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	if len(preview.Legs) != 1 || preview.Legs[0].PreviewToken == "" {
		d.t.Fatalf("no hedge to submit: %+v, blockers %+v", preview.Legs, preview.Blockers)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](d.t, d.srv, rpc.MethodTradeProposalsReducePortfolioSubmit, rpc.TradeProposalReducePortfolioParams{
		Mode: rpc.ReduceModeHedge, PreviewTokens: []string{preview.Legs[0].PreviewToken}, RequestRef: "hedge-1", Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("hedge submit: %+v", rerr)
	}
	return res
}

func hedgeBlockers(res rpc.TradeProposalReducePortfolioResult) string {
	var codes []string
	for _, b := range res.Blockers {
		codes = append(codes, b.Code)
	}
	for _, l := range res.Legs {
		for _, b := range l.Blockers {
			codes = append(codes, b.Code)
		}
	}
	return strings.Join(codes, " ")
}

const hedgeTable = "\n[mandate.index_hedge]\nmax_contracts = 10\n"

// The hedge from plan to buy-back: 300 SPY at 600 lose 18,000 in a 10% fall
// and one MES at 6,030 offsets 3,015, so five are sold at the bid. The held
// hedge leaves nothing to add, survives the day's cash settlement, and is
// bought back at the ask.
func TestSimulatedTWSIndexHedgeSoldHeldAndBoughtBack(t *testing.T) {
	d := hedgeDesk(t, hedgeTable)
	mes, _ := d.sim.Book().FutureConID("MES", 0)
	contract, _ := d.sim.Book().Contract(mes)

	res := d.hedgeSubmit(d.hedgePreview())
	if len(res.Legs) != 1 || !res.Legs[0].Placed {
		t.Fatalf("submit: %+v, blockers %s", res.Legs, hedgeBlockers(res))
	}
	d.waitStatus(res.Legs[0].OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 5 })
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].ConID != mes || sent[0].Action != "SELL" || sent[0].Quantity != 5 || sent[0].LimitPrice != contract.Price-contract.MinTick ||
		sent[0].OrderType != "LMT" || sent[0].TIF != "DAY" || sent[0].OutsideRTH || sent[0].Expiry != contract.Expiry || sent[0].Exchange != "CME" {
		t.Fatalf("the hedge on the wire: %+v", sent)
	}
	cash := d.sim.Book().Cash("USD")
	if cash > 100_000 || cash < 99_990 {
		t.Fatalf("selling futures moved the cash to %.2f", cash)
	}
	held := func(want float64) {
		t.Helper()
		d.waitFor("the daemon to hold the hedge", 10*time.Second, func() bool {
			pos, rerr := dispatchJSON[rpc.PositionsResult](t, d.srv, rpc.MethodPositionsList, rpc.PositionsListParams{})
			if rerr != nil {
				return false
			}
			got := 0.0
			for _, row := range pos.Stocks {
				if row.ConID == mes {
					got = row.Quantity
				}
			}
			return got == want
		})
	}
	held(-5)

	again := d.hedgePreview()
	if len(again.Legs) != 0 || !strings.Contains(hedgeBlockers(again), "below_one_contract") {
		t.Fatalf("a hedged book: legs %+v, blockers %s; want none and below_one_contract", again.Legs, hedgeBlockers(again))
	}

	d.sim.MovePrice(mes, contract.Price-60)
	d.sim.EndDay()
	if moved := d.sim.Book().Cash("USD") - cash; moved != 1500-5*5*contract.MinTick {
		t.Fatalf("the day settled %.2f, want the gain of 60 points on five less the half spread", moved)
	}
	held(-5)

	close := rpc.TradeProposalReduceParams{ConID: mes, Percent: 100, IncludeHedges: true, Origin: rpc.OrderOriginAgent}
	preview, rerr := dispatchJSON[rpc.TradeProposalReduceResult](t, d.srv, rpc.MethodTradeProposalsReducePreview, close)
	if rerr != nil || preview.PreviewToken == "" {
		t.Fatalf("buy-back preview: %+v %+v", rerr, preview.Blockers)
	}
	close.PreviewToken, close.RequestRef = preview.PreviewToken, "close-1"
	done, rerr := dispatchJSON[rpc.TradeProposalReduceResult](t, d.srv, rpc.MethodTradeProposalsReduceSubmit, close)
	if rerr != nil || !done.Accepted {
		t.Fatalf("buy-back: %+v %+v", rerr, done)
	}
	d.waitFor("the broker flat in MES", 10*time.Second, func() bool { _, ok := d.sim.Book().Position(mes); return !ok })
	held(0)
	if sent = d.realPlaces(); len(sent) != 2 || sent[1].Action != "BUY" || sent[1].Quantity != 5 {
		t.Fatalf("the buy-back on the wire: %+v", sent[1:])
	}
}

// What must be refused, with nothing sent: no written cap, a hedge above it,
// an account without the futures permission, and a stock session that shuts
// between the review and the send, although the future still trades.
func TestSimulatedTWSIndexHedgeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, tables, want string
		before, reviewed   func(*simDesk)
	}{
		{"above the cap", "\n[mandate.index_hedge]\nmax_contracts = 3\n", "index_hedge_over_max", nil, nil},
		{"stock session shut", hedgeTable, "outside_regular_hours", nil, func(d *simDesk) { d.session(twssim.MarketUSEquity, "closed") }},
		{"no futures permission", hedgeTable, "permission", func(d *simDesk) {
			for range 4 {
				d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultWhatIfReject, Code: 201, Message: "Order rejected - reason:No trading permissions for this product."})
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hedgeDesk(t, tc.tables)
			if tc.before != nil {
				tc.before(d)
			}
			res := d.hedgePreview()
			if tc.reviewed != nil {
				tc.reviewed(d)
			}
			codes := hedgeBlockers(res)
			for _, l := range res.Legs {
				if l.PreviewToken != "" {
					sub := d.hedgeSubmit(res)
					codes += " " + hedgeBlockers(sub)
				}
			}
			if !strings.Contains(codes, tc.want) {
				t.Errorf("blockers %q, want %s; legs %+v", codes, tc.want, res.Legs)
			}
			if sent := d.realPlaces(); len(sent) != 0 {
				t.Fatalf("sent %+v", sent)
			}
		})
	}
}

// Another client opens a short in the daemon's account, with its own stop
// attached. The daemon shows the short as a liability and offers no second
// order that would buy it back, on refresh or at preview, and sends nothing.
// Once that stop is gone the short is unprotected, and the daemon's own stop
// becomes ready.
func TestSimulatedTWSShortOpenedByAnotherClient(t *testing.T) {
	setSessions(t, true)
	d := startSimDesk(t, twssim.Options{}, true)
	other := libClientOn(t, d.sim)
	_, stop := other.short("other-short", 50, 119, 126)
	d.waitFor("the short in the daemon's positions", 15*time.Second, func() bool {
		pos, rerr := dispatchJSON[rpc.PositionsResult](t, d.srv, rpc.MethodPositionsList, rpc.PositionsListParams{})
		if rerr != nil {
			return false
		}
		for _, r := range pos.Stocks {
			if r.ConID == libStock.ConID && r.Quantity == -50 {
				if r.MarketValue >= 0 {
					t.Fatalf("a short is worth %.2f to the account, want less than zero", r.MarketValue)
				}
				return true
			}
		}
		return false
	})
	row := func() (rpc.TradeProposal, bool) {
		t.Helper()
		snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
		if rerr != nil {
			t.Fatalf("proposals: %+v", rerr)
		}
		for _, p := range snap.Proposals {
			if p.Contract.ConID == libStock.ConID {
				return p, true
			}
		}
		return rpc.TradeProposal{}, false
	}
	preview := func() rpc.TradeProposalPreviewResult {
		t.Helper()
		p, ok := row()
		if !ok {
			return rpc.TradeProposalPreviewResult{}
		}
		res, rerr := dispatchJSON[rpc.TradeProposalPreviewResult](t, d.srv, rpc.MethodTradeProposalsPreview, rpc.TradeProposalPreviewParams{Key: p.Key, Revision: p.Revision})
		if rerr != nil {
			t.Fatalf("preview: %+v", rerr)
		}
		return res
	}
	competes := func(blockers []rpc.TradingBlocker) bool {
		return slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == protectiveExitCompetingBuyCode })
	}
	d.waitFor("a row for the short", 10*time.Second, func() bool { _, ok := row(); return ok })
	if res := preview(); res.SubmitEligible || !competes(res.Blockers) {
		t.Fatalf("a second stop at preview: eligible %v, blockers %+v", res.SubmitEligible, res.Blockers)
	}
	d.waitFor("the row blocked on refresh", 10*time.Second, func() bool {
		p, ok := row()
		return ok && p.State == rpc.TradeProposalStateBlocked && competes(p.Blockers)
	})

	other.cancel(stop)
	other.eventually("the stop cancelled", func() bool { return brokerOrder(t, d.sim, stop).Status == "Cancelled" })
	d.advance(protectionOrderSnapshotRefreshEvery + time.Second) // the next read of the open orders
	d.waitFor("the daemon's own stop ready once the short is unprotected", 15*time.Second, func() bool { return preview().SubmitEligible })
	for _, o := range d.sim.Book().Orders() {
		if o.ClientID == 15 {
			t.Fatalf("the daemon sent an order: %+v", o)
		}
	}
}

// The library alone hedges with futures and rolls the hedge into the next
// month: cash moves by gains and commissions only.
func TestSimulatedTWSLibraryFuturesHedgeRolls(t *testing.T) {
	c := startLibClient(t, twssim.Options{Book: twssim.FuturesBook(time.Now())})
	book := c.sim.Book()
	front := func(days int) ibkr.Contract {
		t.Helper()
		now := time.Now()
		f, err := c.conn.FrontFutureAfter(t.Context(), ibkr.Contract{Symbol: "MES", SecType: "FUT", Exchange: "CME", Currency: "USD"}, now, now.AddDate(0, 0, days))
		if err != nil || f.Multiplier != 5 {
			t.Fatalf("front MES: %+v, %v", f, err)
		}
		return f
	}
	trade := func(f ibkr.Contract, action string, limit float64) {
		t.Helper()
		id, err := c.conn.ReserveOrderIDForSession(c.bind)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.conn.SubmitOrderForSessionGuarded(t.Context(), c.bind, &f, &ibkr.RawOrder{OrderID: id, ClientID: libClientID, Account: twssim.DefaultAccount,
			OrderRef: fmt.Sprintf("fut-%d", id), Action: action, OrderType: "LMT", LmtPrice: limit, TotalQty: 2, TIF: "DAY"}, nil); err != nil {
			t.Fatal(err)
		}
		c.eventually("the futures order filled", func() bool {
			return slices.ContainsFunc(book.Orders(), func(o twssim.Order) bool { return o.OrderID == id && o.Status == "Filled" })
		})
	}
	first := front(0)
	price, _ := book.Contract(first.ConID)
	start := book.Cash("USD")
	trade(first, "SELL", price.Price-5)
	c.sim.MovePrice(first.ConID, price.Price-100)
	c.sim.EndDay()
	gain := book.Cash("USD") - start
	if gain < 990 || gain > 1000 {
		t.Fatalf("a 100-point fall on two short contracts settled %.2f, want about 1000", gain)
	}
	trade(first, "BUY", price.Price-90)
	next := front(95)
	if next.ConID == first.ConID || next.Expiry <= first.Expiry {
		t.Fatalf("rolled from %+v into %+v", first, next)
	}
	far, _ := book.Contract(next.ConID)
	trade(next, "SELL", far.Price-5)
	if p, ok := book.Position(next.ConID); !ok || p.Quantity != -2 {
		t.Fatalf("after the roll: %+v", p)
	}
	if err := c.sim.ExpireFuture(next.ConID, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := book.Position(next.ConID); ok {
		t.Fatal("an expired line is still held")
	}
}
