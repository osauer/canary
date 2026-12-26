// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// sweepDesk is a bond desk with usd in cash whose synthetic owner sweeps it: at most
// 20,000 USD an order, 5,000 USD in reserve. mode is active or shadow;
// eurISIN, when set, is the one EUR bill the owner lists. The USD bills to
// choose from come from TreasuryDirect, which a simulated daemon never reads,
// so the desk's 35-day bill is seeded as that list.
func sweepDesk(t *testing.T, mode, eurISIN string, usd float64) *simDesk {
	t.Helper()
	book := twssim.BondsBook(time.Now())
	book.SetCash("USD", usd)
	d := bondDesk(t, book, func(dir string) {
		path := filepath.Join(dir, "protection-policy.toml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		keys := fmt.Sprintf("[cash.sweep]\nenabled = true\nmode = %q\nmin_order_notional = 1000.0\nmax_order_notional = 20000.0\nmax_order_pct_nlv = 0.0\norder_step_base = 1000.0\nbills_exempt_from_trading_max_notional = true\n", mode)
		text := strings.Replace(string(raw), "\n[cash.sweep]\n", "\n"+keys, 1)
		if text == string(raw) {
			t.Fatal("the simulator's protection policy has no [cash.sweep] table")
		}
		if eurISIN != "" {
			text += fmt.Sprintf("\n[cash.sweep.currency.EUR]\ninstruments = [\"fr_btf\"]\nisins = [%q]\nmin_maturity_days = 28\nmax_maturity_days = 120\nladder_rungs = 1\n", eurISIN)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	line := d.bondLine(twssim.BondBill35)
	b := d.srv.bondSupport()
	universe := bondsource.USBillsForTest(time.Now(), []bondsource.USBill{{CUSIP: line.Bond.CUSIP, IssueDate: isoDay(t, line.Bond.IssueDate), MaturityDate: isoDay(t, line.Bond.Maturity)}})
	b.mu.Lock()
	b.universe = universe
	b.mu.Unlock()
	return d
}

// sweepRow waits for the cash sweep's row in a currency.
func (d *simDesk) sweepRow(ccy, side string) rpc.TradeProposal {
	d.t.Helper()
	var last string
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](d.t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
		if rerr != nil {
			d.t.Fatalf("proposals: %+v", rerr)
		}
		for _, p := range snap.Proposals {
			if p.CashSweep != nil && p.CashSweep.Currency == ccy && p.CashSweep.Side == side {
				return p
			}
		}
		last = "no cash sweep status"
		if st := snap.CashSweep; st != nil {
			last = st.Reason
			for _, c := range st.Currencies {
				last += fmt.Sprintf("\n%s %s: %s %q", c.Currency, c.State, c.Reason, c.Evidence)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	d.t.Fatalf("no %s row in %s:\n%s", side, ccy, last)
	return rpc.TradeProposal{}
}

// sweepPrepare prepares a row. The daemon refreshes its proposals on its own
// clock too, and a refresh between the read and this call makes the row's
// revision stale; the row is then read again, as the refusal asks.
func (d *simDesk) sweepPrepare(p *rpc.TradeProposal) rpc.TradeProposalPrepareResult {
	d.t.Helper()
	for attempt := 0; ; attempt++ {
		res, rerr := dispatchJSON[rpc.TradeProposalPrepareResult](d.t, d.srv, rpc.MethodTradeProposalsPrepare, rpc.TradeProposalPreviewParams{Key: p.Key, Revision: p.Revision})
		if rerr != nil {
			d.t.Fatalf("prepare: %+v", rerr)
		}
		if attempt == 5 || !slices.Contains(sweepBlockerCodes(res.Blockers), "stale_revision") {
			return res
		}
		*p = d.sweepRow(p.CashSweep.Currency, p.CashSweep.Side)
	}
}

func sweepBlockerCodes(blockers []rpc.TradingBlocker) []string {
	var codes []string
	for _, b := range blockers {
		codes = append(codes, b.Code)
	}
	return codes
}

// The sweep from idle cash to a held bill, in the base currency and in
// another: the row names the bill the broker resolves, the owner's approval
// submits exactly the prepared order, the broker receives one limit for the
// day on the contract id in units of 1,000 of face, and the fill moves face ×
// price / 100.
func TestSimulatedTWSCashSweepBuysABill(t *testing.T) {
	for _, tc := range []struct {
		ccy   string
		conID int
		isin  string
		units float64
	}{
		{"USD", twssim.BondBill35, "", 20},
		// 20,000 USD at 1.08 is 18,518 EUR, on the 1,000 USD grid 18 units.
		{"EUR", twssim.BondBTF, "FR0128ZZZZ13", 18},
	} {
		t.Run(tc.ccy, func(t *testing.T) {
			d := sweepDesk(t, rpc.CashSweepModeActive, tc.isin, 100_000)
			book := d.sim.Book()
			limit := d.bondLine(tc.conID).Price // the middle of the quote
			row := d.sweepRow(tc.ccy, rpc.CashSweepSideInvest)
			if row.Contract.ConID != tc.conID || float64(row.Quantity) != tc.units || len(row.Blockers) != 0 {
				t.Fatalf("row: contract %d, quantity %d, blockers %+v, %s", row.Contract.ConID, row.Quantity, row.Blockers, row.Reason)
			}
			prepared := d.sweepPrepare(&row)
			if !prepared.Accepted || prepared.PreparedRef == "" {
				t.Fatalf("prepare: %+v", prepared.Blockers)
			}
			if n := len(d.realPlaces()); n != 0 {
				t.Fatalf("preparing the order sent %d", n)
			}
			cash := book.Cash(tc.ccy)
			res, rerr := dispatchJSON[rpc.TradeProposalSubmitResult](t, d.srv, rpc.MethodTradeProposalsSubmit, rpc.TradeProposalSubmitParams{
				PreparedRef: prepared.PreparedRef, Key: row.Key, Revision: row.Revision, FastPath: true, Origin: rpc.OrderOriginAgent})
			if rerr != nil || !res.Accepted {
				t.Fatalf("submit: %+v blockers %+v", rerr, res.Blockers)
			}
			d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
			sent := d.realPlaces()
			if len(sent) != 1 || sent[0].OrderRef != res.OrderRef {
				t.Fatalf("transmitted frames: %+v", sent)
			}
			d.bondFrame(sent[0], tc.conID, "BUY", tc.units, limit)
			if err := d.sim.Fill(sent[0].OrderID, 0, limit); err != nil {
				t.Fatal(err)
			}
			d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == tc.units })
			fee := book.Executions()[0].Fee
			if p, _ := book.Position(tc.conID); p.Quantity != tc.units || math.Abs(cash-book.Cash(tc.ccy)-(tc.units*1000*limit/100+fee)) > 1e-6 {
				t.Fatalf("broker after the fill: %+v, cash moved %.4f, fee %.2f", p, cash-book.Cash(tc.ccy), fee)
			}
			held := d.heldUnits(tc.conID, tc.units)
			if len(held.Bonds) != 1 || held.Bonds[0].Class != rpc.BondClassBill {
				t.Fatalf("held bill: %+v", held.Bonds)
			}
		})
	}
}

// The next cycle's buy when the best bill is one already held: the row adds
// to the line.
func TestSimulatedTWSCashSweepAddsToAHeldBill(t *testing.T) {
	d := sweepDesk(t, rpc.CashSweepModeActive, "", 100_000)
	limit := d.bondLine(twssim.BondBill35).Price
	d.sim.Book().SetPosition(twssim.BondBill35, 10, limit*10)
	d.sim.PushAccount()
	d.heldUnits(twssim.BondBill35, 10)
	row := d.sweepRow("USD", rpc.CashSweepSideInvest)
	prepared := d.sweepPrepare(&row)
	if !prepared.Accepted {
		t.Fatalf("prepare: %+v", prepared.Blockers)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalSubmitResult](t, d.srv, rpc.MethodTradeProposalsSubmit, rpc.TradeProposalSubmitParams{
		PreparedRef: prepared.PreparedRef, Key: row.Key, Revision: row.Revision, FastPath: true, Origin: rpc.OrderOriginAgent})
	if rerr != nil || !res.Accepted {
		t.Fatalf("submit: %+v blockers %+v", rerr, res.Blockers)
	}
	d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("transmitted frames: %+v", sent)
	}
	d.bondFrame(sent[0], twssim.BondBill35, "BUY", float64(row.Quantity), limit)
}

// A currency below its reserve sells the held bill to restore it.
func TestSimulatedTWSCashSweepRedeemsABill(t *testing.T) {
	d := sweepDesk(t, rpc.CashSweepModeActive, "", 1_500)
	book := d.sim.Book()
	limit := d.bondLine(twssim.BondBill35).Price
	book.SetPosition(twssim.BondBill35, 30, limit*10)
	d.sim.PushAccount()
	d.heldUnits(twssim.BondBill35, 30)
	row := d.sweepRow("USD", rpc.CashSweepSideRedeem)
	// 3,500 short of the reserve, on the 1,000 grid and at under par: 5 units.
	if row.Contract.ConID != twssim.BondBill35 || row.Quantity != 5 || len(row.Blockers) != 0 {
		t.Fatalf("row: contract %d, quantity %d, blockers %+v, %s", row.Contract.ConID, row.Quantity, row.Blockers, row.Reason)
	}
	prepared := d.sweepPrepare(&row)
	if !prepared.Accepted {
		t.Fatalf("prepare: %+v", prepared.Blockers)
	}
	res, rerr := dispatchJSON[rpc.TradeProposalSubmitResult](t, d.srv, rpc.MethodTradeProposalsSubmit, rpc.TradeProposalSubmitParams{
		PreparedRef: prepared.PreparedRef, Key: row.Key, Revision: row.Revision, FastPath: true, Origin: rpc.OrderOriginAgent})
	if rerr != nil || !res.Accepted {
		t.Fatalf("submit: %+v blockers %+v", rerr, res.Blockers)
	}
	d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("transmitted frames: %+v", sent)
	}
	d.bondFrame(sent[0], twssim.BondBill35, "SELL", float64(row.Quantity), limit)
	if err := d.sim.Fill(sent[0].OrderID, 0, limit); err != nil {
		t.Fatal(err)
	}
	d.waitStatus(res.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	if p, _ := book.Position(twssim.BondBill35); p.Quantity != 30-float64(row.Quantity) || book.Cash("USD") < 5000 {
		t.Fatalf("broker after the sale: %+v, cash %.2f", p, book.Cash("USD"))
	}
}

// Sweep orders that must not reach the broker.
func TestSimulatedTWSCashSweepRefused(t *testing.T) {
	refused := func(d *simDesk, row rpc.TradeProposal, code string) {
		d.t.Helper()
		cash := d.sim.Book().Cash("USD")
		prepared := d.sweepPrepare(&row)
		if codes := sweepBlockerCodes(prepared.Blockers); prepared.Accepted || prepared.PreparedRef != "" || !slices.Contains(codes, code) {
			d.t.Errorf("prepared %t, blockers %+v, want %s", prepared.Accepted, prepared.Blockers, code)
		}
		res, rerr := dispatchJSON[rpc.TradeProposalSubmitResult](d.t, d.srv, rpc.MethodTradeProposalsSubmit, rpc.TradeProposalSubmitParams{
			Key: row.Key, Revision: row.Revision, FastPath: true, Origin: rpc.OrderOriginAgent})
		if rerr == nil && (res.Accepted || len(res.Blockers) == 0) {
			d.t.Errorf("the refused order was submitted: %+v", res)
		}
		if sent := d.realPlaces(); len(sent) != 0 || len(d.sim.Book().Orders()) != 0 || d.sim.Book().Cash("USD") != cash {
			d.t.Fatalf("a refused sweep left the broker with %+v", d.sim.Book().Orders())
		}
	}
	t.Run("shadow", func(t *testing.T) {
		d := sweepDesk(t, rpc.CashSweepModeShadow, "", 100_000)
		refused(d, d.sweepRow("USD", rpc.CashSweepSideInvest), "shadow_mode")
		if n := len(d.allPlaces()); n != 0 {
			t.Fatalf("a shadow row asked the broker for %d previews", n)
		}
	})
	t.Run("unit-mismatch", func(t *testing.T) {
		d := sweepDesk(t, rpc.CashSweepModeActive, "", 100_000)
		row := d.sweepRow("USD", rpc.CashSweepSideInvest)
		// The broker margins the order as if a unit were 1 of face.
		if err := d.sim.Book().SetMargin(twssim.BondBill35, twssim.Margin{Initial: 0.000025, Maintenance: 0.000025}); err != nil {
			t.Fatal(err)
		}
		refused(d, row, rpc.CashSweepBlockerBillUnitMismatch)
	})
	t.Run("outside-hours", func(t *testing.T) {
		d := sweepDesk(t, rpc.CashSweepModeActive, "", 100_000)
		row := d.sweepRow("USD", rpc.CashSweepSideInvest)
		if err := d.sim.Book().SetBondHours(twssim.BondBill35, time.Now().Add(2*time.Hour), time.Now().Add(8*time.Hour)); err != nil {
			t.Fatal(err)
		}
		refused(d, row, previewMarketClosedCode)
	})
}
