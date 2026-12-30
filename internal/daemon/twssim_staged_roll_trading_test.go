// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// Two of four held calls are rolled into a later expiry by one staged order that a
// person transmits: it reaches the broker held, as one two-leg combination at
// its net price, works while an option on another name can still be reviewed,
// fills in two parts and moves both positions. The account then falls into
// the drawdown brake, where a plain option buy is refused and a second roll,
// judged on its own, is staged, transmitted and filled. A roll above the
// order cap, one of more than is held, one at no price and one to an earlier
// expiry are refused before any line is written. The premium limits count the
// net price once, while it waits and while it works.
func TestSimulatedTWSRollsAHeldOption(t *testing.T) {
	setSessions(t, true)
	book, exps := simOptionsBook(t), twssim.OptionExpiries(simNow(t))
	near, far := exps[3], exps[4]
	id, ok := book.OptionConIDFor(900001, near, 55, "C")
	if !ok {
		t.Fatal("the option book lists no SYNA 55 call")
	}
	line, _ := book.Position(id)
	book.SetPosition(id, 4, line.AvgCost)
	d := startSimDeskPolicies(t, twssim.Options{Book: book}, true, func(dir string) {
		path := filepath.Join(dir, "risk-policy.toml")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"max_order_floor_base", "max_order_ceiling_base"} {
			line := regexp.MustCompile(`(?m)^` + key + `\s*=.*$`)
			if !line.Match(body) {
				t.Fatalf("the simulator's policy has no %s", key)
			}
			body = line.ReplaceAll(body, []byte(key+" = 1000.0"))
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	call := func(symbol, expiry string, strike float64) rpc.ContractParams {
		return rpc.ContractParams{Symbol: symbol, SecType: "OPT", Expiry: expiry, Strike: strike, Right: "C"}
	}
	held := func(expiry string) float64 {
		conID, ok := d.sim.Book().OptionConIDFor(900001, expiry, 55, "C")
		if !ok {
			t.Fatalf("no SYNA %s 55 C listed", expiry)
		}
		p, _ := d.sim.Book().Position(conID)
		return p.Quantity
	}
	if held(near) != 4 || held(far) != 0 {
		t.Fatalf("the book holds %g near and %g far, want 4 and 0", held(near), held(far))
	}
	review := func(from, to string, qty int, limit float64) (rpc.OrderPreviewResult, *rpc.Error) {
		t.Helper()
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY", Quantity: qty, OrderType: "LMT", LimitPrice: &limit, TIF: "DAY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "BAG"}, Roll: &rpc.OptionRollContracts{Sell: call("SYNA", from, 55), Buy: call("SYNA", to, 55)}})
	}
	plain := func(c rpc.ContractParams) (rpc.OrderPreviewResult, *rpc.Error) {
		t.Helper()
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY", Contract: c, Quantity: 1, OrderType: "LMT", LimitPrice: new(0.05), Strategy: "explicit-limit", TIF: "DAY"})
	}
	refused := func(what, why string, rerr *rpc.Error) {
		t.Helper()
		if rerr == nil || !strings.Contains(rerr.Message, why) {
			t.Fatalf("%s: %+v, want a refusal naming %q", what, rerr, why)
		}
		t.Logf("must fail, %s: %s", what, rerr.Message)
	}
	// The premium committed on SYNA as the premium limits read it for an
	// option buy on another name.
	premium := func(what string, want float64) {
		t.Helper()
		draft := rpc.OrderDraft{Action: "BUY", OrderRef: "judged", Quantity: 1, OrderType: "LMT", LimitPrice: 1, Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "OPT", Currency: "USD", Multiplier: 100}}
		var got map[string]float64
		var err error
		d.waitFor("the premium committed by the roll "+what, 15*time.Second, func() bool {
			// Reading the open orders renews the inventory the limits read.
			_, _ = dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
			got, err = d.srv.mandatePendingPremium(draft, &mandate.Input{}, &rpc.MandateExposureView{AsOf: time.Now()}, "USD")
			return err == nil && math.Abs(got["SYNA"]-want) < 1e-9
		})
		t.Logf("premium committed on SYNA %s: %g", what, got["SYNA"])
	}
	record := func(ref string) rpc.StagedOrder {
		t.Helper()
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		if rerr != nil {
			t.Fatalf("staging.status: %+v", rerr)
		}
		for _, o := range st.Orders {
			if o.OrderRef == ref {
				return o
			}
		}
		t.Fatalf("no staged order %s in %+v", ref, st.Orders)
		return rpc.StagedOrder{}
	}
	stage := func(pv rpc.OrderPreviewResult) rpc.StagedOrder {
		t.Helper()
		frames := len(d.realPlaces())
		res, rerr := d.stage(rpc.OrderStageParams{PreviewToken: pv.PreviewToken, Origin: rpc.OrderOriginAgent})
		if rerr != nil || !res.Staged {
			t.Fatalf("order.stage: %+v", rerr)
		}
		d.waitFor("the roll held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
		sent := d.realPlaces()
		if len(sent) != frames+1 {
			t.Fatalf("%d frames for one roll", len(sent)-frames)
		}
		f, roll := sent[len(sent)-1], pv.Draft.Roll
		want := []twssim.ComboLeg{{ConID: roll.Sell.Contract.ConID, Ratio: 1, Action: "SELL", Exchange: "SMART", ExemptCode: -1, ExemptCodeSent: true}, {ConID: roll.Buy.Contract.ConID, Ratio: 1, Action: "BUY", Exchange: "SMART", ExemptCode: -1, ExemptCodeSent: true}}
		if f.Transmit || f.WhatIf || f.SecType != "BAG" || f.Symbol != "SYNA" || f.ConID != 0 || f.Action != "BUY" || f.OrderType != "LMT" || f.TIF != "DAY" || f.OpenClose != "O" ||
			f.Quantity != float64(pv.Draft.Quantity) || f.LimitPrice != pv.Draft.LimitPrice || f.OrderRef != res.Order.OrderRef || len(f.Legs) != 2 || f.Legs[0] != want[0] || f.Legs[1] != want[1] {
			t.Fatalf("roll frame at the broker = %+v", f)
		}
		return res.Order
	}
	transmit := func(o rpc.StagedOrder) {
		t.Helper()
		if err := d.sim.TransmitHeld(o.OrderID); err != nil {
			t.Fatal(err)
		}
		d.waitFor("the transmitted roll in Canary's record", 10*time.Second, func() bool { return record(o.OrderRef).State != rpc.StagedOrderWaiting })
	}

	const limit = 0.05 // rests below the market until a person's order is filled
	_, rerr := review(near, far, 2, 6)
	refused("a roll that pays 1200 under a cap of 1000", "net price paid) exceeds the order cap in force", rerr)
	_, rerr = review(near, far, 5, limit)
	refused("a roll of more than is held", "the book holds 4", rerr)
	_, rerr = review(near, far, 2, 0)
	refused("a roll at no net price", "above zero", rerr)
	_, rerr = review(far, near, 2, limit)
	refused("a roll to an earlier expiry", "expire later", rerr)
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("%d lines written by refused rolls", n)
	}

	first, rerr := review(near, far, 2, limit)
	if rerr != nil || !first.SubmitEligible || first.Notional != 10 || first.Position.Effect != rpc.OrderPositionEffectRoll {
		t.Fatalf("roll review: %+v, notional %g, effect %q", rerr, first.Notional, first.Position.Effect)
	}
	one := stage(first)
	premium("while it waits", 10)
	_, rerr = plain(call("SYNA", near, 55))
	refused("a second staged order on the underlying", "already waits in TWS", rerr)

	transmit(one)
	premium("while it works", 10)
	if _, rerr := plain(call("SYNB", near, 110)); rerr != nil {
		t.Fatalf("an option on another name while the roll works: %+v", rerr)
	}
	open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if rerr != nil || len(open.Orders) != 1 || open.Orders[0].Combination == nil || open.Orders[0].Combination.Operation != rpc.OrderPositionEffectRoll || len(open.Orders[0].Combination.Legs) != 2 {
		t.Fatalf("orders.open while the roll works = %+v, %+v", open.Orders, rerr)
	}

	// The account loses more than the policy's block share of its risk capital.
	base := d.sim.Book().Base()
	d.sim.Book().SetCash(base, d.sim.Book().Cash(base)-45000)
	d.sim.PushAccount()
	latched := func() bool {
		snap := d.srv.policies.riskPolicies.snapshot()
		return d.srv.policies.riskCapital.Report(snap.policy, nil, stateio.BrokerScope{}).BlockLatched
	}
	d.waitFor("a latched drawdown brake", 60*time.Second, func() bool {
		_, _ = dispatchJSON[rpc.AccountResult](t, d.srv, rpc.MethodAccountSummary, struct{}{})
		return latched()
	})

	if err := d.sim.Fill(one.OrderID, 1, 0); err != nil {
		t.Fatal(err)
	}
	if held(near) != 3 || held(far) != 1 {
		t.Fatalf("after half the roll the book holds %g near and %g far", held(near), held(far))
	}
	// The open-order report as Canary reads it carries no fills: the whole
	// order stays counted until it is done.
	premium("half filled", 10)
	if o := record(one.OrderRef); o.State != rpc.StagedOrderTransmitted {
		t.Fatalf("the half-filled roll's record = %+v", o)
	}
	if err := d.sim.Fill(one.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the filled roll in Canary's record", 10*time.Second, func() bool { return record(one.OrderRef).State == rpc.StagedOrderFilled })
	premium("filled", 0)
	if held(near) != 2 || held(far) != 2 {
		t.Fatalf("after the roll the book holds %g near and %g far, want 2 and 2", held(near), held(far))
	}

	_, rerr = plain(call("SYNB", near, 110))
	refused("a plain option buy under the brake", "Drawdown brake on", rerr)
	_, rerr = review(near, far, 2, 6)
	refused("a roll above the order cap under the brake", "exceeds the order cap in force", rerr)
	var second rpc.OrderPreviewResult
	d.waitFor("a second roll's review once the positions show the first", 20*time.Second, func() bool {
		second, rerr = review(near, far, 2, limit)
		return rerr == nil && second.SubmitEligible
	})
	if !hasWarning(second.Warnings, rpc.RollPassesBrakeCode) {
		t.Fatalf("the review does not name the brake it passed: %+v", second.Warnings)
	}
	two := stage(second)
	transmit(two)
	_ = d.sim.Fill(two.OrderID, 0, 0)
	d.waitFor("the second roll filled in Canary's record", 10*time.Second, func() bool { return record(two.OrderRef).State == rpc.StagedOrderFilled })
	if held(near) != 0 || held(far) != 4 || !latched() {
		t.Fatalf("after the second roll: %g near, %g far, latched %v", held(near), held(far), latched())
	}
	t.Logf("rolled 2 contracts twice, the second time under a latched brake: %s", two.ContractLabel())
}
