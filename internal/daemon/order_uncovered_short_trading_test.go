// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/rpc"
)

// A hand-placed sale of the long leg of a spread, small enough that no cap
// binds, used to go out and leave the short leg uncovered (the earlier rule
// only kept the cap on). It is refused at the preview; the same order
// previewed by the daemon for one of its own paths is not this rule's; and
// a sale previewed while it took no cover is refused at the send when a
// short leg has appeared since.
func TestAHandPlacedSaleOfASpreadsLongLegIsRefused(t *testing.T) {
	t.Parallel()
	limit := 2.5
	params := rpc.OrderPreviewParams{Action: "sell", Quantity: 2, LimitPrice: &limit,
		Contract: rpc.ContractParams{ConID: deltaTestLongPuts, Symbol: "SYNB", SecType: "OPT", Currency: "EUR", Expiry: "20261218", Right: "P", Strike: 75, Multiplier: 100}}
	spread := func(short float64) func(context.Context) (*rpc.PositionsResult, error) {
		return func(context.Context) (*rpc.PositionsResult, error) {
			pos := deltaTestPositions()
			pos.Stocks = pos.Stocks[1:]
			leg := func(conID int, qty float64) rpc.PositionView {
				return rpc.PositionView{Symbol: "SYNB", SecType: rpc.SecTypeOption, ConID: conID, Currency: "EUR", Quantity: qty, Multiplier: 100, Expiry: "20261218", Strike: 75, Right: "P"}
			}
			pos.Options = []rpc.PositionView{leg(deltaTestLongPuts, 2)}
			if short != 0 {
				pos.Options = append(pos.Options, leg(deltaTestShortPuts, short))
			}
			return pos, nil
		}
	}
	rig := func(t *testing.T, short float64) (*Server, func() int) {
		srv, sent := deltaTradingTestServer(t, config.Trading{Mode: config.TradingModePaper}, fixedPreviewPosition(2, 0, rpc.OrderPositionEffectClose))
		srv.testSeams.orderPreviewQuote = fixedPreviewQuote(2.4, 2.6)
		srv.testSeams.orderDeltaPositionsForTest = spread(short)
		return srv, func() int { return len(*sent) }
	}
	hand := params
	hand.HandPlaced = true

	t.Run("refused at the preview", func(t *testing.T) {
		srv, sent := rig(t, -2)
		_, err := srv.previewOrder(t.Context(), hand)
		if err == nil || !strings.Contains(err.Error(), "would leave 2 short puts on SYNB uncovered") {
			t.Fatalf("hand-placed sale of the long leg: %v, want the refusal naming the uncovered puts", err)
		}
		if refusal, ok := errors.AsType[*previewRefusal](err); !ok || len(refusal.blockers) != 1 || refusal.blockers[0].Code != previewUncoveredShortCode {
			t.Fatalf("refusal = %+v, want one %s blocker", refusal, previewUncoveredShortCode)
		}
		if sent() != 0 {
			t.Fatalf("broker sends = %d, want none", sent())
		}
	})
	t.Run("the daemon's own preview of the same order is not this rule's", func(t *testing.T) {
		srv, _ := rig(t, -2)
		if _, err := srv.previewOrder(t.Context(), params); err != nil {
			t.Fatalf("a preview the daemon makes for its own path: %v", err)
		}
	})
	t.Run("refused at the send when a short leg appeared after the preview", func(t *testing.T) {
		srv, sent := rig(t, 0)
		res, err := srv.previewOrder(t.Context(), hand)
		if err != nil {
			t.Fatalf("preview with nothing sold against the puts: %v", err)
		}
		srv.testSeams.orderDeltaPositionsForTest = spread(-2)
		_, err = srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: res.PreviewToken})
		if err == nil || !strings.Contains(err.Error(), "would leave 2 short puts on SYNB uncovered") || sent() != 0 {
			t.Fatalf("send = %v with %d broker sends, want the refusal and nothing sent", err, sent())
		}
	})
	// Only an order that can take cover away waits on the positions list.
	t.Run("unreadable positions hold the sale and never a purchase", func(t *testing.T) {
		srv, _ := rig(t, -2)
		srv.testSeams.orderDeltaPositionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return nil, errors.New("gateway unavailable") }
		if _, err := srv.previewOrder(t.Context(), hand); err == nil || !strings.Contains(err.Error(), "preview again") {
			t.Fatalf("sale with positions unreadable: %v, want it to wait for a new preview", err)
		}
		buy := hand
		buy.Action = "buy"
		srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(2, 4, rpc.OrderPositionEffectIncrease)
		if _, err := srv.previewOrder(t.Context(), buy); err != nil && strings.Contains(err.Error(), "cover") {
			t.Fatalf("a purchase was held for the cover rule: %v", err)
		}
	})
	t.Run("with nothing sold against it the long put sells", func(t *testing.T) {
		srv, sent := rig(t, 0)
		res, err := srv.previewOrder(t.Context(), hand)
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		if place, err := srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: res.PreviewToken}); err != nil || !place.Accepted || sent() != 1 {
			t.Fatalf("send = %+v %v with %d broker sends, want one order accepted", place, err, sent())
		}
	})
}
