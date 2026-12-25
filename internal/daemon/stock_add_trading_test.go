// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestStockAddTradingRechecksBeforeSendingAndNeverResizes(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "cash spent after preview"}[change], func(t *testing.T) {
			s, in := stockAddTestServer(t)
			sent := 0
			s.testSeams.orderReserveBrokerID = func(context.Context) (int, error) { return 1001, nil }
			s.testSeams.orderPlaceBroker = func(_ context.Context, _ *ibkrlib.Contract, o *ibkrlib.RawOrder) error {
				sent++
				if o.TotalQty != 3 {
					t.Errorf("changed quantity %v", o.TotalQty)
				}
				return nil
			}
			s.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: s.orderNow()}, s.currentBrokerStateScope(), nil
			}
			p := stockAddTestParams()
			p.Quantity, p.Max = 3, false
			raw, _ := json.Marshal(p)
			preview, err := s.handleAddPreview(t.Context(), &rpc.Request{Params: raw})
			if err != nil {
				t.Fatal(err)
			}
			if change {
				in.FreeCash = 100
			}
			result, err := s.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken})
			if change {
				if err == nil || sent != 0 {
					t.Fatalf("changed budget sent: %+v %v calls %d", result, err, sent)
				}
			} else if err != nil || !result.Accepted || sent != 1 {
				t.Fatalf("valid exact addition failed: %+v %v calls %d", result, err, sent)
			}
			if !change {
				events, err := s.orders.orderJournal.LoadEvents(0)
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, ev := range events {
					if ev.Type == orderbook.OrderJournalEventSendAttempted && ev.Add != nil && ev.Add.Plan.Quantity == 3 {
						found = true
					}
				}
				if !found {
					t.Fatal("send lost signed Add sizing evidence")
				}
			}
		})
	}
}
func TestStockAddWireGuardRejectsChangedAuthority(t *testing.T) {
	for _, kind := range []string{"policy", "orders", "cash"} {
		t.Run(kind, func(t *testing.T) {
			s, _ := stockAddTestServer(t)
			s.testSeams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
				t.Fatal("unexpected send")
				return nil
			}
			auth, binding, err := s.authorizeBrokerWriteTransaction("", false)
			if err != nil {
				t.Fatal(err)
			}
			ev, err := s.stockAddEvidence(t.Context(), stockAddTestParams())
			if err != nil {
				t.Fatal(err)
			}
			binding.stockAddReview = &ev.review
			switch kind {
			case "policy":
				binding.stockAddReview.PolicyFingerprint = "different"
			case "orders":
				binding.stockAddOrdersGeneration = 99
			case "cash":
				// The cash the Add sized from was far more than now.
				binding.stockAddAccount = ev.account
				binding.stockAddAccount.Cash = map[string]float64{}
				for k, v := range ev.account.Cash {
					binding.stockAddAccount.Cash[k] = v + 1e6
				}
				binding.stockAddAccount.NetLiquidation += 1e6
			}
			guard, release := s.brokerWireGuard(binding, auth.Status, false)
			defer release()
			if err := guard(); err == nil || !strings.Contains(err.Error(), "Add policy, cash or working orders changed") {
				t.Fatalf("%s change passed final guard: %v", kind, err)
			}
		})
	}
}

func TestStockAddWarningsRequireExplicitAcceptanceAndJournalIt(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(map[bool]string{false: "not accepted", true: "accepted"}[accepted], func(t *testing.T) {
			s, in := stockAddTestServer(t)
			in.Manual = true
			in.Rulebook.SingleNameWatchPct, in.Rulebook.SingleNameActPct = .1, .2
			s.policies.rulebookPolicies.active = in.Rulebook
			sent := 0
			s.testSeams.orderReserveBrokerID = func(context.Context) (int, error) { return 1001, nil }
			s.testSeams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error { sent++; return nil }
			s.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: s.orderNow()}, s.currentBrokerStateScope(), nil
			}
			p := stockAddTestParams()
			p.Quantity, p.Max = 3, false
			raw, _ := json.Marshal(p)
			preview, err := s.handleAddPreview(t.Context(), &rpc.Request{Params: raw})
			if err != nil {
				t.Fatal(err)
			}
			result, err := s.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken, AcceptAddWarnings: accepted})
			if !accepted {
				if err == nil || sent != 0 || !strings.Contains(err.Error(), "acknowledge") {
					t.Fatalf("unaccepted warning reached dispatch: %+v %v sent=%d", result, err, sent)
				}
				return
			}
			if err != nil || !result.Accepted || sent != 1 {
				t.Fatalf("accepted warning refused: %+v %v sent=%d", result, err, sent)
			}
			events, err := s.orders.orderJournal.LoadEvents(0)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				if event.AddWarningsAccepted {
					found = true
				}
			}
			if !found {
				t.Fatal("explicit warning acceptance missing from audit")
			}
		})
	}
}
