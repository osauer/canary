// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Every field of the draft a person confirmed counts when a leg is checked
// again, one added later included; only the order reference is made anew.
func TestARecheckComparesEveryFieldOfTheDraft(t *testing.T) {
	reviewed := orderPreviewTokenPayload{Position: rpc.OrderPositionImpact{Before: 100, After: 50, Effect: rpc.OrderPositionEffectReduce}, BrokerSession: "one", TradingControlGeneration: 4}
	if change := recheckChange(reviewed, reviewed); change != "" {
		t.Fatalf("the same review: %q", change)
	}
	draft := reflect.TypeFor[rpc.OrderDraft]()
	for i := range draft.NumField() {
		field := draft.Field(i)
		fresh := reviewed
		v := reflect.ValueOf(&fresh.Draft).Elem().Field(i)
		switch v.Kind() {
		case reflect.String:
			v.SetString("other")
		case reflect.Int:
			v.SetInt(7)
		case reflect.Float64:
			v.SetFloat(7)
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Pointer:
			v.Set(reflect.New(v.Type().Elem()))
		case reflect.Struct:
			v.FieldByName("ConID").SetInt(7)
		default:
			t.Fatalf("the test cannot change a %s: %s", v.Kind(), field.Name)
		}
		change := recheckChange(reviewed, fresh)
		if want := field.Name != "OrderRef"; (change != "") != want || want && !strings.Contains(change, field.Name) {
			t.Errorf("a changed %s: %q", field.Name, change)
		}
	}
	for name, alter := range map[string]func(*orderPreviewTokenPayload){
		"the line's own quantity": func(p *orderPreviewTokenPayload) { p.Position.Before, p.Position.After = 90, 40 },
		"the position effect":     func(p *orderPreviewTokenPayload) { p.Position.Effect = rpc.OrderPositionEffectClose },
		"the account":             func(p *orderPreviewTokenPayload) { p.Account = "U_OTHER" },
		"the broker session":      func(p *orderPreviewTokenPayload) { p.BrokerSession = "two" },
		"the trading controls":    func(p *orderPreviewTokenPayload) { p.TradingControlGeneration++ },
	} {
		fresh := reviewed
		alter(&fresh)
		if recheckChange(reviewed, fresh) == "" {
			t.Errorf("a change of %s passed", name)
		}
	}
	fresh := reviewed
	fresh.TokenID, fresh.PortfolioGeneration, fresh.Notional = "fresh", 9, 12
	if change := recheckChange(reviewed, fresh); change != "" {
		t.Errorf("the fresh check's own evidence counted as a change: %q", change)
	}
}

// A reviewed limit is held to today's market and never priced again: it stands
// while the bid is at or above it, and needs a live two-sided quote.
func TestAReviewedLimitIsHeldToTodaysMarket(t *testing.T) {
	contract := rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "USD", MinTick: 0.01}
	reviewed := rpc.OrderDraft{Action: rpc.OrderActionSell, Contract: contract, Quantity: 10, OrderType: rpc.OrderTypeLMT, LimitPrice: 99, Strategy: rpc.OrderStrategyAllowanceLimit, Allowance: &rpc.OrderAllowanceLimit{Pct: 1, Reference: 100}}
	quote := func(bid, ask float64) rpc.OrderQuoteSnapshot {
		q, err := fixedPreviewQuote(bid, ask)(t.Context(), contract, 0)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	for _, bid := range []float64{99, 100, 120} {
		if allowance, err := reviewedLimitStands(reviewed, contract, quote(bid, bid+0.1)); err != nil || *allowance != *reviewed.Allowance {
			t.Errorf("bid %v: %+v %v, want the reviewed limit to stand", bid, allowance, err)
		}
	}
	if _, err := reviewedLimitStands(reviewed, contract, quote(98.9, 99.1)); err == nil || !strings.Contains(err.Error(), "below the reviewed worst price") {
		t.Errorf("a bid below the reviewed limit: %v", err)
	}
	delayed := quote(100, 100.1)
	delayed.DataType = rpc.MarketDataDelayed
	if _, err := reviewedLimitStands(reviewed, contract, delayed); err == nil {
		t.Error("a delayed quote let a reviewed limit stand")
	}
	reviewed.Allowance = nil
	if _, err := reviewedLimitStands(reviewed, contract, quote(100, 100.1)); err == nil {
		t.Error("a draft without its allowance was checked again")
	}
}
