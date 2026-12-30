// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A held option is sold through a staged order that a person transmits and
// that fills; the account then falls into the drawdown brake, with a contract
// cap of 1 and an order cap below the buy-back's value in the policy. Buying the 2 contracts back is refused as a plain
// buy and for 3 contracts, and admitted for the 2 sold: the line reaches the
// broker held, a person transmits it, and the position is what it was. The
// same sale is then used up.
func TestSimulatedTWSBuysBackAStagedSaleUnderTheBrake(t *testing.T) {
	setSessions(t, true)
	// Without the put spread the book is long, so the sale of 2 lowers its
	// delta and may exceed the contract cap of 1 as an exit does.
	book, expiry := simOptionsBook(t), twssim.OptionExpiries(simNow(t))[3]
	for _, strike := range []float64{120, 110} {
		id, ok := book.OptionConIDFor(900002, expiry, strike, "P")
		if !ok {
			t.Fatalf("the option book lists no SYNB %g put", strike)
		}
		book.ClosePosition(id)
	}
	d := startSimDeskPolicies(t, twssim.Options{Book: book}, true, func(dir string) {
		path := filepath.Join(dir, "risk-policy.toml")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for key, value := range map[string]string{"max_option_contracts": "1", "max_order_floor_base": "6.0", "max_order_ceiling_base": "6.0"} {
			line := regexp.MustCompile(`(?m)^` + key + `\s*=.*$`)
			if !line.Match(body) {
				t.Fatalf("the simulator's policy has no %s", key)
			}
			body = line.ReplaceAll(body, []byte(key+" = "+value))
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	contract := d.optionContract(expiry, 55, "C")
	held := func() float64 { p, _ := d.sim.Book().Position(contract.ConID); return p.Quantity }
	if held() != 2 {
		t.Fatalf("the book holds %g contracts, want 2", held())
	}
	review := func(action string, qty int, limit float64, saleRef string) (rpc.OrderPreviewResult, *rpc.Error) {
		t.Helper()
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: action, BuyBackOf: saleRef,
			Contract: contract, Quantity: qty, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	}
	// transmitted stages a review's order, has a person transmit it and fills
	// it, and waits for the staging record to say so.
	transmitted := func(pv rpc.OrderPreviewResult) rpc.StagedOrder {
		t.Helper()
		staged, rerr := d.stage(rpc.OrderStageParams{PreviewToken: pv.PreviewToken, Origin: rpc.OrderOriginAgent})
		if rerr != nil || !staged.Staged {
			t.Fatalf("order.stage: %+v", rerr)
		}
		d.waitFor("the staged line held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
		sent := d.realPlaces()
		if f := sent[len(sent)-1]; f.Transmit || f.OrderRef != staged.Order.OrderRef || f.ConID != contract.ConID || f.Quantity != float64(pv.Draft.Quantity) || f.Action != pv.Draft.Action {
			t.Fatalf("frame at the broker = %+v", f)
		}
		if err := d.sim.TransmitHeld(staged.Order.OrderID); err != nil {
			t.Fatal(err)
		}
		// A limit at the touch fills on arrival; one that rests is filled.
		_ = d.sim.Fill(staged.Order.OrderID, 0, 0)
		d.waitFor("the staged order filled in Canary's record", 10*time.Second, func() bool {
			st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
			for _, o := range st.Orders {
				if rerr == nil && o.OrderRef == staged.Order.OrderRef && o.State == rpc.StagedOrderFilled {
					return true
				}
			}
			return false
		})
		return staged.Order
	}

	sell, rerr := review("SELL", 2, 0.05, "")
	if rerr != nil || !sell.SubmitEligible {
		t.Fatalf("staging review of the sale: %+v", rerr)
	}
	sale := transmitted(sell)
	if held() != 0 {
		t.Fatalf("held after the sale = %g", held())
	}

	const limit = 0.05 // far below the market: only the wire and the checks matter until a person fills it
	// Without the brake, a buy that fits every limit still has to be the
	// buy-back it says it is.
	if _, rerr := review("BUY", 1, limit, ""); rerr != nil {
		t.Fatalf("a plain buy inside the limits: %+v", rerr)
	}
	if _, rerr := review("BUY", 1, limit, "canary-unknown"); rerr == nil || !strings.Contains(rerr.Message, "no order staged on this account carries that reference") {
		t.Fatalf("a buy naming no sale of this account: %+v", rerr)
	}
	if _, rerr := review("BUY", 3, limit, sale.OrderRef); rerr == nil || !strings.Contains(rerr.Message, "the order is for 3") {
		t.Fatalf("buying back more than was sold without the brake: %+v", rerr)
	} else {
		t.Logf("must fail, brake off: %s", rerr.Message)
	}

	// The account loses more than the policy's block share of its risk capital.
	latched := func() bool {
		snap := d.srv.policies.riskPolicies.snapshot()
		return d.srv.policies.riskCapital.Report(snap.policy, nil, stateio.BrokerScope{}).BlockLatched
	}
	base := d.sim.Book().Base()
	d.sim.Book().SetCash(base, d.sim.Book().Cash(base)-45000)
	d.sim.PushAccount()
	d.waitFor("a latched drawdown brake", 60*time.Second, func() bool {
		_, _ = dispatchJSON[rpc.AccountResult](t, d.srv, rpc.MethodAccountSummary, struct{}{})
		return latched()
	})

	if _, rerr := review("BUY", 1, limit, ""); rerr == nil || !strings.Contains(rerr.Message, "Drawdown brake on") {
		t.Fatalf("a plain buy under the brake: %+v", rerr)
	}
	if _, rerr := review("BUY", 2, limit, ""); rerr == nil || !strings.Contains(rerr.Message, "max_option_contracts") {
		t.Fatalf("a plain buy above the contract cap: %+v", rerr)
	}
	if _, rerr := review("BUY", 1, 2*limit, ""); rerr == nil || !strings.Contains(rerr.Message, "exceeds the order cap in force") {
		t.Fatalf("a plain buy above the order cap: %+v", rerr)
	}
	var back rpc.OrderPreviewResult
	d.waitFor("a buy-back review once the position shows the sale", 20*time.Second, func() bool {
		back, rerr = review("BUY", 2, limit, sale.OrderRef)
		return rerr == nil && back.SubmitEligible && back.Draft.BuyBack != nil
	})
	if _, rerr := review("BUY", 3, limit, sale.OrderRef); rerr == nil || !strings.Contains(rerr.Message, "the sale filled 2, 2 of it can still be bought back and the order is for 3") {
		t.Fatalf("buying back more than the sale filled: %+v", rerr)
	} else {
		t.Logf("must fail: %s", rerr.Message)
	}
	frames := len(d.realPlaces())
	bought := transmitted(back)
	if n := len(d.realPlaces()); n != frames+1 || bought.BuyBackOf != sale.OrderRef || held() != 2 {
		t.Fatalf("%d frames (was %d), record %+v, held %g", n, frames, bought, held())
	}
	t.Logf("bought back %g of %g sold by %s; held %g", back.Draft.BuyBack.Left, back.Draft.BuyBack.Sold, bought.BuyBackOf, held())
	if !latched() {
		t.Fatal("the brake did not stay latched through the buy-back")
	}
	if _, rerr := review("BUY", 1, limit, sale.OrderRef); rerr == nil || !strings.Contains(rerr.Message, "0 of it can still be bought back") {
		t.Fatalf("a second buy-back of one sale: %+v", rerr)
	}
}
