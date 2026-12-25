// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The mandate's kept input carries the Rulebook's hedge list, so every later
// evaluation of that book with an order's legs (mandatebook.OrderLeg, which marks
// nothing) leaves a previewed hedge put out of the up-gap, as the held one is.
func TestMandateInputCarriesTheHedgeListForOrderedPuts(t *testing.T) {
	srv := coreTestServer(t, testCoreConstitution(), mandateTestPositions(100), 0.25)
	if res := srv.evaluateMandate(t.Context(), false); res.Verdict == nil {
		t.Fatal("no mandate verdict")
	}
	in, _, why := srv.mandateCurrentInput()
	if in == nil {
		t.Fatal(why)
	}
	hedges := srv.rulebookPolicy().HedgeSymbols
	if len(hedges) == 0 || !slices.Equal(in.ProtectionUnderlyings, hedges) {
		t.Fatalf("protection underlyings = %v, want the Rulebook's hedge list %v", in.ProtectionUnderlyings, hedges)
	}
}

// The consumer's side: an order for a put becomes a leg through
// mandatebook.OrderLeg and is evaluated on the kept book, as the order gates do.
// With its underlying on the list the name has no up-gap; off the list the
// put is an upside loser. The fixture's hedge list names no synthetic symbol,
// so the list is set on the kept input here; the test above ties it to the
// Rulebook.
func TestOrderedPutOnAListedUnderlyingHasNoUpGap(t *testing.T) {
	srv := coreTestServer(t, testCoreConstitution(), mandateTestPositions(100), 0.25)
	if res := srv.evaluateMandate(t.Context(), false); res.Verdict == nil {
		t.Fatal("no mandate verdict")
	}
	kept, _, why := srv.mandateCurrentInput()
	if kept == nil {
		t.Fatal(why)
	}
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 5, LimitPrice: 4,
		Contract: rpc.ContractParams{Symbol: "synb", SecType: "OPT", Currency: "EUR", Expiry: "20270115", Strike: 75, Right: "P", Multiplier: 100}}
	upGap := func(listed []string) *float64 {
		t.Helper()
		in := *kept
		in.ProtectionUnderlyings = listed
		leg, ok := mandatebook.OrderLeg(draft, &in)
		if !ok {
			t.Fatal("fixture put unpriced")
		}
		v := mandate.Evaluate(mandatebook.WithLegs(in, []mandate.Leg{leg}))
		for _, u := range v.Underlyings {
			if u.Underlying == "SYNB" {
				return u.GapUpLossBase
			}
		}
		t.Fatalf("no SYNB in %+v", v.Underlyings)
		return nil
	}
	if got := upGap([]string{"SYNB"}); got != nil {
		t.Fatalf("up-gap %g for an ordered put on a listed underlying, want none", *got)
	}
	if got := upGap(nil); got == nil {
		t.Fatal("no up-gap for an ordered put off the list: the fixture proves nothing")
	}
}
