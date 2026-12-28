// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Previews that share one Rulebook evaluation still work out their warnings
// for their own draft and position: the name over its cap warns when it is
// bought, not when it is reduced, and another name never warns.
func TestASharedRulebookEvaluationWarnsEachPreviewOnItsOwnOrder(t *testing.T) {
	t.Parallel()
	srv, _ := previewOrderOfWorkServer(t)
	reads := 0
	rules := func() *rpc.RulesResult {
		reads++
		return &rpc.RulesResult{Enabled: true, Status: "ok", Rules: []risk.RuleRow{{ID: risk.RuleSingleNameExposure, Number: 1, Status: risk.RuleStatusAct,
			Offenders: []risk.RuleOffender{{Symbol: "SYNTHB", Status: risk.RuleStatusAct}}}}}
	}
	warned := func(symbol string, impact rpc.OrderPositionImpact) bool {
		t.Helper()
		srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(impact.Before, impact.After, impact.Effect)
		order := plainStockBuy()
		order.Contract.Symbol = symbol
		if impact.After < impact.Before {
			order.Action = "sell"
		}
		res, err := srv.previewOrderFor(t.Context(), order, previewBasis{rules: rules})
		if err != nil {
			t.Fatalf("preview of %s: %v", symbol, err)
		}
		return slices.ContainsFunc(res.Warnings, func(w rpc.DataWarning) bool { return w.Code == "rule_"+risk.RuleSingleNameExposure })
	}
	open, reduce := rpc.OrderPositionImpact{After: 10, Effect: rpc.OrderPositionEffectOpen}, rpc.OrderPositionImpact{Before: 20, After: 10, Effect: rpc.OrderPositionEffectReduce}
	if !warned("SYNTHB", open) || warned("SYNTHC", open) || warned("SYNTHB", reduce) {
		t.Fatal("a shared evaluation gave one order another order's warnings")
	}
	if reads != 3 {
		t.Fatalf("the shared evaluation was asked %d times, want once a preview", reads)
	}
}

// A leg whose turn never came says that time ran out and nothing was sent for
// it; one refused under way names the time and keeps its cause; an order that
// may have reached the broker keeps its uncertain status and words.
func TestBasketLegsSayWhenTheTimeRanOut(t *testing.T) {
	row := reduceTestOptionRow(5)
	srv, _ := newReducePreviewTestServer(t, row)
	ended, cancel := context.WithTimeout(t.Context(), basketAnswerReserve/2)
	defer cancel()
	leg, preview := srv.reduceLegPrepare(ended, reduction.Candidate{Row: row, Qty: 2}, 0, "", nil)
	if preview != nil || len(leg.Blockers) != 1 || leg.Blockers[0].Code != "basket_time_up" || !strings.Contains(leg.Blockers[0].Message, "nothing was sent for it") {
		t.Fatalf("a leg with no time left: preview %v, blockers %+v", preview != nil, leg.Blockers)
	}
	res, err := srv.reducePortfolioSubmitTokens(ended, rpc.TradeProposalReducePortfolioParams{PreviewTokens: []string{"one", "two"}}, &rpc.TradeProposalReducePortfolioResult{})
	if err != nil || len(res.Legs) != 2 || res.Legs[0].Blockers[0].Code != "basket_time_up" || res.Legs[1].Blockers[0].Code != "basket_time_up" {
		t.Fatalf("reviewed legs with no time left: %+v %v", res, err)
	}

	running, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	refused := rpc.TradingBlocker{Code: "submit_failed", Message: "open orders cannot be read"}
	unclear := rpc.TradingBlocker{Code: "submit_unclear", Message: "the send was cut off"}
	if got := basketTimeNote(running, refused); got != refused {
		t.Fatalf("a refusal in good time was changed: %+v", got)
	}
	if got := basketTimeNote(ended, refused); got.Code != refused.Code || !strings.Contains(got.Message, "time ran out") || !strings.Contains(got.Message, refused.Message) {
		t.Fatalf("a refusal at the deadline: %+v", got)
	}
	if got := basketTimeNote(ended, unclear); got != unclear {
		t.Fatalf("an order that may have reached the broker was reworded: %+v", got)
	}
}
