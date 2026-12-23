// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// The ladder keeps the nine strikes nearest the pick, once each.
func TestAddLadderKeepsTheNineNearestStrikesOnce(t *testing.T) {
	var calls []ibkr.ResolvedOrderContract
	for _, k := range []float64{120, 130, 140, 145, 150, 150, 155, 160, 165, 170, 175, 180, 190, 200} {
		calls = append(calls, ibkr.ResolvedOrderContract{Contract: ibkr.Contract{Strike: k}})
	}
	got := nearestLadderContracts(calls, 165)
	strikes := map[float64]int{}
	for _, c := range got {
		strikes[c.Contract.Strike]++
	}
	if len(got) != addLadderStrikes || len(strikes) != addLadderStrikes {
		t.Fatalf("ladder = %v, want %d distinct strikes", strikes, addLadderStrikes)
	}
	for _, k := range []float64{140, 145, 150, 155, 160, 165, 170, 175, 180} { // 140 and 190 tie; the lower wins, as in discovery
		if strikes[k] != 1 {
			t.Fatalf("ladder %v misses or repeats %g", strikes, k)
		}
	}
}

// A live call outside its expiry's delta range is evidence for the owner's
// own pick, never a suggestion; stale or delayed evidence is neither.
func TestAddPickOutsideTheRangeNeedsTheSameLiveEvidence(t *testing.T) {
	now := time.Now()
	row := func(delta float64) (rpc.AddCallCandidate, *rpc.SetupOptionQuote) {
		q := &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.4), Delta: new(delta)}
		return rpc.AddCallCandidate{Contract: &rpc.ContractParams{ConID: 10001, Expiry: now.AddDate(0, 0, 46).Format("20060102")}, Quote: q, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}}, q
	}
	out, q := row(.18)
	if !liveAddCallEvidence(testCallSide, out, now) || eligibleAddCall(testCallSide, out, now) {
		t.Fatal("a live 0.18-delta call must stand as a pick and never as the suggestion")
	}
	q.ModelAsOf = now.Add(-16 * time.Second)
	if liveAddCallEvidence(testCallSide, out, now) {
		t.Fatal("a stale model stood as pick evidence")
	}
	q.ModelAsOf, q.ModelDataType = now, rpc.MarketDataDelayed
	if liveAddCallEvidence(testCallSide, out, now) {
		t.Fatal("a delayed model stood as pick evidence")
	}
	wrong, _ := row(-.3)
	if liveAddCallEvidence(testCallSide, wrong, now) {
		t.Fatal("a call with a negative delta stood as pick evidence")
	}
	put := defaultAddSide("P")
	if p, _ := row(.3); liveAddCallEvidence(put, p, now) {
		t.Fatal("a put with a positive delta stood as pick evidence")
	}
	if p, _ := row(-.6); !liveAddCallEvidence(put, p, now) || eligibleAddCall(put, p, now) {
		t.Fatal("a live -0.60 put must stand as a pick and never as the suggestion")
	}
	in, _ := row(.38)
	if !eligibleAddCall(testCallSide, in, now) {
		t.Fatal("a live 0.38-delta call at 46 days lost its suggestion")
	}
}

// The ladder is read alone, for an expiry at least a week out and a strike
// to centre on; anything else fails before the broker.
func TestAddMarketLadderRequestIsValidatedBeforeTheBroker(t *testing.T) {
	under := rpc.ContractParams{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	month := time.Now().AddDate(0, 1, 0).Format("20060102")
	for _, tc := range []struct {
		name    string
		p       rpc.AddMarketParams
		allowed bool
	}{
		{"alone", rpc.AddMarketParams{Underlying: under, Ladder: &rpc.AddLadderRequest{Expiry: month, Around: 165}}, true},
		{"with discovery", rpc.AddMarketParams{Underlying: under, Discover: true, Ladder: &rpc.AddLadderRequest{Expiry: month, Around: 165}}, false},
		{"this week", rpc.AddMarketParams{Underlying: under, Ladder: &rpc.AddLadderRequest{Expiry: time.Now().AddDate(0, 0, 3).Format("20060102"), Around: 165}}, false},
		{"no strike", rpc.AddMarketParams{Underlying: under, Ladder: &rpc.AddLadderRequest{Expiry: month}}, false},
		{"bad expiry", rpc.AddMarketParams{Underlying: under, Ladder: &rpc.AddLadderRequest{Expiry: "2027-01-15", Around: 165}}, false},
	} {
		raw, _ := json.Marshal(tc.p)
		_, err := (&Server{}).handleAddMarket(t.Context(), &rpc.Request{Params: raw})
		if got := errors.Is(err, ibkr.ErrIBKRUnavailable); got != tc.allowed {
			t.Fatalf("%s: reached the broker = %v, want %v: %v", tc.name, got, tc.allowed, err)
		}
	}
}
