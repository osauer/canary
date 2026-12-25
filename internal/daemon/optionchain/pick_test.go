// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A round of three quotes ends roundGrace after the first usable answer:
// a strike the broker never quotes no longer holds the round for the quote
// budget, and the answered call is kept. An answer outside the delta band
// does not start the grace.
func TestAddRoundEndsAGraceAfterTheFirstAnswer(t *testing.T) {
	calls := []ibkrlib.ResolvedOrderContract{{Contract: ibkrlib.Contract{Strike: 100}}, {Contract: ibkrlib.Contract{Strike: 101}}, {Contract: ibkrlib.Contract{Strike: 99}}}
	quote := func(ctx context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		if exact.Contract.Strike != 100 {
			select { // never quoted
			case <-ctx.Done():
			case <-time.After(quoteBudget):
			}
			return rpc.AddCallCandidate{Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}}
		}
		contract := rpc.ContractParams{Strike: 100}
		return rpc.AddCallCandidate{Contract: &contract, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted}, Planning: &rpc.AddCallPlanning{DeltaStatus: "in_range", Price: new(2.5)}}
	}
	began := time.Now()
	row, _ := pickNear(context.Background(), callSide, calls, 100, quote)
	took := time.Since(began)
	if took > roundGrace+time.Second {
		t.Fatalf("the round took %s: an unquoted strike held it past the grace", took)
	}
	if row.Contract == nil || row.Contract.Strike != 100 {
		t.Fatalf("the answered quote was not kept: %+v", row)
	}
	if len(row.UnansweredStrikes) != 2 {
		t.Fatalf("the row does not name the strikes it was chosen without: %v", row.UnansweredStrikes)
	}
}

func TestAddRoundGraceWaitsForAUsableAnswer(t *testing.T) {
	calls := []ibkrlib.ResolvedOrderContract{{Contract: ibkrlib.Contract{Strike: 100}}, {Contract: ibkrlib.Contract{Strike: 101}}}
	quote := func(ctx context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		contract := rpc.ContractParams{Strike: exact.Contract.Strike}
		if exact.Contract.Strike == 100 { // answers at once, outside the band
			return rpc.AddCallCandidate{Contract: &contract, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted}, Planning: &rpc.AddCallPlanning{DeltaStatus: "out_of_range", Price: new(2.5)}}
		}
		select { // answers in band after the grace would have ended
		case <-ctx.Done():
			return rpc.AddCallCandidate{Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}}
		case <-time.After(roundGrace + 300*time.Millisecond):
		}
		return rpc.AddCallCandidate{Contract: &contract, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted}, Planning: &rpc.AddCallPlanning{DeltaStatus: "in_range", Price: new(2.4)}}
	}
	row, _ := pickNear(context.Background(), callSide, calls, 100, quote)
	if row.Contract == nil || row.Contract.Strike != 101 {
		t.Fatalf("an out-of-band answer cut the in-band one short: %+v", row)
	}
	if len(row.UnansweredStrikes) != 0 {
		t.Fatalf("a round that heard every quote names unanswered strikes: %v", row.UnansweredStrikes)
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
	if !LiveEvidence(callSide, out, now) || Suggestible(callSide, out, now) {
		t.Fatal("a live 0.18-delta call must stand as a pick and never as the suggestion")
	}
	q.ModelAsOf = now.Add(-16 * time.Second)
	if LiveEvidence(callSide, out, now) {
		t.Fatal("a stale model stood as pick evidence")
	}
	q.ModelAsOf, q.ModelDataType = now, rpc.MarketDataDelayed
	if LiveEvidence(callSide, out, now) {
		t.Fatal("a delayed model stood as pick evidence")
	}
	wrong, _ := row(-.3)
	if LiveEvidence(callSide, wrong, now) {
		t.Fatal("a call with a negative delta stood as pick evidence")
	}
	put := defaultSide("P")
	if p, _ := row(.3); LiveEvidence(put, p, now) {
		t.Fatal("a put with a positive delta stood as pick evidence")
	}
	if p, _ := row(-.6); !LiveEvidence(put, p, now) || Suggestible(put, p, now) {
		t.Fatal("a live -0.60 put must stand as a pick and never as the suggestion")
	}
	in, _ := row(.38)
	if !Suggestible(callSide, in, now) {
		t.Fatal("a live 0.38-delta call at 46 days lost its suggestion")
	}
}

// SecDef pools strikes across expiries: 772/773/774 are listed but this
// expiry has only five-dollar strikes. Resolving the nearest listed strikes
// one contract at a time drops the phantoms before any quote slot is used.
func TestNearestResolvedCallsDropPhantomStrikes(t *testing.T) {
	var mu sync.Mutex
	var asked []float64
	resolve := func(k float64) (ibkrlib.ResolvedOrderContract, error) {
		mu.Lock()
		asked = append(asked, k)
		mu.Unlock()
		if int(k)%5 != 0 {
			return ibkrlib.ResolvedOrderContract{}, errors.New("no definition")
		}
		return ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{ConID: 10000 + int(k), Strike: k}}, nil
	}
	listed := []float64{700, 765, 770, 772, 773, 774, 775, 780, 785, 900}
	got := NearestListed(listed, 772.94, 3, resolve)
	strikes := []float64{}
	for _, c := range got {
		strikes = append(strikes, c.Contract.Strike)
	}
	if !slices.Equal(strikes, []float64{775, 770, 780, 765, 785}) {
		t.Fatalf("resolved %v, want the real strikes nearest spot first", strikes)
	}
	if len(asked) != resolveWidth || slices.Contains(asked, 700) || slices.Contains(asked, 900) {
		t.Fatalf("asked %v, want only the %d nearest listed strikes", asked, resolveWidth)
	}
	now := time.Now()
	row := pickRound(context.Background(), callSide, got, 772.94, func(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		delta := map[float64]float64{765: .75, 770: .62, 775: .47, 780: .35}[exact.Contract.Strike]
		contract := contractOf(exact.Contract)
		return rpc.AddCallCandidate{Contract: &contract, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.2), Delta: &delta}}
	})
	if row.Contract == nil || row.Contract.Strike != 770 {
		t.Fatalf("selected %+v, want 770", row.Contract)
	}
}

func TestAddCallSelectionQuotesItsThreeCandidatesAtOnce(t *testing.T) {
	calls := make([]ibkrlib.ResolvedOrderContract, 5)
	for i := range calls {
		calls[i].Contract.Strike = 100 + float64(i)
	}
	barrier := waitAll(t, 3)
	pickRound(context.Background(), callSide, calls, 100, func(context.Context, ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		barrier()
		return rpc.AddCallCandidate{Unavailable: "test"}
	})
}

func sortedStrikes(s []float64) []float64 { return slices.Sorted(slices.Values(s)) }

// A long-dated row keeps the in-band call nearest its cap: the cheapest call
// that still carries the owner's maximum delta.
func TestAddLongHorizonPicksTheDeltaNearestItsCap(t *testing.T) {
	expiry := time.Now().AddDate(0, 0, 120).Format("20060102")
	deltas := map[float64]float64{325: .55, 330: .52, 350: .42, 355: .39, 360: .36}
	calls := []ibkrlib.ResolvedOrderContract{}
	for k := range deltas {
		calls = append(calls, ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{ConID: int(k), Strike: k, Expiry: expiry}})
	}
	now := time.Now()
	quote := func(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		contract := contractOf(exact.Contract)
		return rpc.AddCallCandidate{Contract: &contract, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.42), Delta: new(deltas[exact.Contract.Strike])}}
	}
	if row, iv := pickNear(context.Background(), callSide, calls, 325.5, quote); row.Contract != nil || iv != .42 {
		t.Fatalf("at-the-money calls are above the 0.40 cap, want none and the volatility to aim with: %+v %v", row.Contract, iv)
	}
	aim := aimStrike(325.5, .42, 120, .4)
	if aim < 350 || aim > 360 {
		t.Fatalf("aim %v, want the strike where delta is about 0.40", aim)
	}
	if row, _ := pickNear(context.Background(), callSide, calls, aim, quote); row.Contract == nil || row.Contract.Strike != 355 {
		t.Fatalf("picked %+v, want 355 (0.39, nearest the cap)", row.Contract)
	}
}

// strikePool serves strikes with fixed deltas for one expiry. missing makes
// every quote miss its window until it is cleared; refs records each
// round's starting strike.
type strikePool struct {
	expiry  string
	deltas  map[float64]float64
	mu      sync.Mutex
	missing int
	refs    []float64
}

func newStrikePool(dte int, deltas map[float64]float64) *strikePool {
	return &strikePool{expiry: time.Now().AddDate(0, 0, dte).Format("20060102"), deltas: deltas}
}

func (p *strikePool) near(ref float64) ([]ibkrlib.ResolvedOrderContract, error) {
	p.mu.Lock()
	p.refs = append(p.refs, ref)
	p.mu.Unlock()
	out := []ibkrlib.ResolvedOrderContract{}
	for k := range p.deltas {
		out = append(out, ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{ConID: int(k * 10), Strike: k, Expiry: p.expiry}})
	}
	return out, nil
}

func (p *strikePool) quote(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
	contract := contractOf(exact.Contract)
	p.mu.Lock()
	miss := p.missing > 0
	if miss {
		p.missing--
	}
	p.mu.Unlock()
	if miss {
		return rpc.AddCallCandidate{Contract: &contract, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}, Unavailable: "Exact call evidence unavailable"}
	}
	now := time.Now()
	return rpc.AddCallCandidate{Contract: &contract, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.42), Delta: new(p.deltas[exact.Contract.Strike])}}
}

var longDeltas = map[float64]float64{320: .6, 325: .55, 330: .52, 345: .44, 350: .42, 355: .39, 360: .36, 365: .33}

// The stock's volatility aims a capped horizon straight at its target: one
// round, starting near the 0.40 strike rather than at spot.
func TestAddCappedHorizonAimsWithTheStockVolatility(t *testing.T) {
	p := newStrikePool(120, longDeltas)
	row, _, err := Pick(context.Background(), callSide, 325.5, .42, 120, p.quote, p.near)
	if err != nil || row.Contract == nil || row.Contract.Strike != 355 || len(p.refs) != 1 || p.refs[0] < 350 {
		t.Fatalf("picked %+v after rounds from %v, want 355 in one round aimed near 0.40", row.Contract, p.refs)
	}
}

// Without a stock volatility the first round starts at spot; when nothing
// there is in range, the options' own volatility aims the second (seen live
// on a 30-day row).
func TestAddSecondRoundAimsWithTheOptionVolatility(t *testing.T) {
	p := newStrikePool(29, map[float64]float64{320: .57, 322.5: .54, 325: .515, 327.5: .49, 330: .465})
	row, _, err := Pick(context.Background(), callSide, 322.6, 0, 29, p.quote, p.near)
	if err != nil || row.Contract == nil || row.Contract.Strike != 327.5 || len(p.refs) != 2 {
		t.Fatalf("picked %+v after rounds from %v, want 327.5 after aiming", row.Contract, p.refs)
	}
}

// Every quote of the first round missed its window (seen live under load
// on a 60-day row): the round is repeated rather than the row left empty.
func TestAddMissedQuotesAreRetriedOnce(t *testing.T) {
	p := newStrikePool(57, longDeltas)
	p.missing = 3
	row, _, err := Pick(context.Background(), callSide, 325.5, .42, 57, p.quote, p.near)
	if err != nil || row.Contract == nil || callSide.BandForDTE(57).holds(*row.Quote.Delta) == false || len(p.refs) != 2 {
		t.Fatalf("picked %+v after rounds from %v, want an in-range call from the retry", row.Contract, p.refs)
	}
}

// A failed second round never discards what the first round found.
func TestAddFailedSecondRoundKeepsTheFirst(t *testing.T) {
	p := newStrikePool(120, map[float64]float64{325: .55, 330: .52, 335: .49})
	calls := 0
	near := func(ref float64) ([]ibkrlib.ResolvedOrderContract, error) {
		if calls++; calls > 1 {
			return nil, errors.New("inventory timeout")
		}
		return p.near(ref)
	}
	row, _, err := Pick(context.Background(), callSide, 325.5, 0, 120, p.quote, near)
	if err != nil || row.Unavailable != "No eligible call" || calls != 2 {
		t.Fatalf("got %+v err=%v after %d rounds, want the first round's result kept", row, err, calls)
	}
}

// A SecDef list can mix 1, 2.5 and 5 USD spacing. A long expiry with only
// five-dollar strikes finds one or two in the first eight; the search widens
// instead of falling back to the slow complete inventory.
func TestNearestResolvedCallsWidenPastMixedSpacing(t *testing.T) {
	listed := []float64{}
	for k := 300.0; k <= 350; k++ {
		listed = append(listed, k)
		if k < 350 {
			listed = append(listed, k+.5)
		}
	}
	var mu sync.Mutex
	asked := 0
	got := NearestListed(listed, 323.4, 3, func(k float64) (ibkrlib.ResolvedOrderContract, error) {
		mu.Lock()
		asked++
		mu.Unlock()
		if int(k*10)%50 != 0 {
			return ibkrlib.ResolvedOrderContract{}, errors.New("no definition")
		}
		return ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{ConID: int(k), Strike: k}}, nil
	})
	strikes := []float64{}
	for _, c := range got {
		strikes = append(strikes, c.Contract.Strike)
	}
	if len(strikes) < 3 || strikes[0] != 325 || strikes[1] != 320 || asked > resolveWidth*resolveBatches {
		t.Fatalf("resolved %v after %d lookups, want 325, 320 and a third without the inventory", strikes, asked)
	}
}

// A put side aims below spot, judges the delta by its size and keeps the
// put nearest its target: 0.25 for 90 days by default.
func TestAddPutHorizonAimsBelowSpotAtItsTarget(t *testing.T) {
	puts := defaultSide("P")
	p := newStrikePool(90, map[float64]float64{330: -.52, 320: -.45, 310: -.36, 300: -.27, 295: -.24, 290: -.21, 280: -.15})
	row, _, err := Pick(context.Background(), puts, 325.5, .42, 90, p.quote, p.near)
	if err != nil || row.Contract == nil || row.Contract.Strike != 295 || len(p.refs) != 1 || p.refs[0] > 300 {
		t.Fatalf("picked %+v after rounds from %v, want 295 in one round aimed below spot", row.Contract, p.refs)
	}
	calls := newStrikePool(90, map[float64]float64{295: .24})
	if row := pickRound(context.Background(), puts, nil, 0, calls.quote); row.Contract != nil || row.Unavailable != "No eligible put" {
		t.Fatalf("an empty put expiry = %+v", row)
	}
	if row := pickBest(puts, calls.quote(context.Background(), ibkrlib.ResolvedOrderContract{Contract: ibkrlib.Contract{Strike: 295, Expiry: calls.expiry}})); row.Contract != nil {
		t.Fatal("a positive delta passed as a put")
	}
}

func TestAddClosedPlanningRetainsPricesWithoutGrantingLiveEligibility(t *testing.T) {
	for _, feed := range []string{rpc.MarketDataFrozen, rpc.MarketDataLive} {
		t.Run(feed, func(t *testing.T) {
			// Decode the additive planning contract as a consumer would. The old
			// model silently loses it, discards frozen candidates, and cannot keep
			// a closed-session live-labelled receipt out of live eligibility.
			raw, _ := json.Marshal(map[string]any{
				"contract":         rpc.ContractParams{ConID: 10110, Symbol: "SYNTH", SecType: "OPT", Expiry: "20270219", Strike: 110, Right: "C", Multiplier: 100, Currency: "USD", Exchange: "SMART", TradingClass: "SYNTH"},
				"quote":            rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, Bid: new(1.0), Ask: new(1.02), DataType: feed, ModelDataType: feed, Delta: new(.6), IV: new(.2), AsOf: time.Now(), ModelAsOf: time.Now()},
				"price_increments": []rpc.SetupOptionPriceIncrement{{Increment: .01}},
				"planning":         map[string]any{"price": 1.01, "price_source": "broker_midpoint", "observed_at": time.Now(), "delta_status": "in_range"},
			})
			var row rpc.AddCallCandidate
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			got := pickRound(context.Background(), callSide, []ibkrlib.ResolvedOrderContract{{Contract: ibkrlib.Contract{Strike: 110}}}, 110, func(context.Context, ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate { return row })
			if got.Contract == nil {
				t.Fatal("closed-session planning price was discarded")
			}
			if Suggestible(callSide, got, time.Now()) {
				t.Fatal("planning receipt acquired live eligibility")
			}
		})
	}
}

func TestAddPlanningPricesFromTheBrokerQuoteReceipt(t *testing.T) {
	received := time.Date(2026, 3, 7, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		quote *rpc.SetupOptionQuote
		want  *float64
	}{
		{"two-sided", &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, Bid: new(1.0), Ask: new(1.2), DataType: rpc.MarketDataFrozen, AsOf: received}, new(1.1)},
		{"one-sided", &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, Bid: new(1.0), DataType: rpc.MarketDataFrozen, AsOf: received}, nil},
		{"missing", &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planning := PlanningOf(callSide, tc.quote, nil)
			if tc.want == nil {
				if planning.Price != nil || planning.PriceSource != "" {
					t.Fatalf("priced an incomplete quote: %+v", planning)
				}
			} else if planning.Price == nil || *planning.Price != *tc.want || planning.PriceSource != "broker_midpoint" || !planning.ObservedAt.Equal(received) {
				t.Fatalf("receipt price lost or relabelled: %+v", planning)
			}
			if planning.DeltaStatus != "unavailable" {
				t.Fatal("a quote without a model manufactured delta qualification")
			}
		})
	}
}

func TestAddPlanningSkipsKnownOutOfRangeAndKeepsMissingDeltaUnqualified(t *testing.T) {
	calls := []ibkrlib.ResolvedOrderContract{{Contract: ibkrlib.Contract{Strike: 100}}, {Contract: ibkrlib.Contract{Strike: 105}}, {Contract: ibkrlib.Contract{Strike: 110}}}
	var quoted []float64
	var mu sync.Mutex
	got := pickRound(context.Background(), callSide, calls, 105, func(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		strike := exact.Contract.Strike
		mu.Lock()
		quoted = append(quoted, strike)
		mu.Unlock()
		q := &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, Bid: new(1.0), Ask: new(1.2), DataType: rpc.MarketDataFrozen, AsOf: time.Now()}
		if strike == 105 {
			q.Delta = new(.49)
		}
		return rpc.AddCallCandidate{Contract: &rpc.ContractParams{ConID: 10000 + int(strike), Strike: strike}, Quote: q, Planning: PlanningOf(callSide, q, nil)}
	})
	if got.Contract == nil || got.Contract.Strike != 100 || !reflect.DeepEqual(sortedStrikes(quoted), []float64{100, 105, 110}) || got.Planning == nil || got.Planning.DeltaStatus != "unavailable" || Suggestible(callSide, got, time.Now()) {
		t.Fatalf("planning invented qualification or retained known out-of-range delta: %+v quoted=%v", got, quoted)
	}
	// The same frozen observation outside the explicit planning path remains
	// unusable for live selection and the call-plan's unchanged evidence gate.
	got.Planning = nil
	if Suggestible(callSide, got, time.Now()) {
		t.Fatal("frozen planning quote became executable")
	}
}

func TestAddPlanningPrefersKnownInRangeDeltaOverNearerUnknown(t *testing.T) {
	calls := []ibkrlib.ResolvedOrderContract{{Contract: ibkrlib.Contract{Strike: 100}}, {Contract: ibkrlib.Contract{Strike: 105}}, {Contract: ibkrlib.Contract{Strike: 110}}}
	var quoted []float64
	var mu sync.Mutex
	got := pickRound(context.Background(), callSide, calls, 105, func(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		strike := exact.Contract.Strike
		mu.Lock()
		quoted = append(quoted, strike)
		mu.Unlock()
		q := &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, Bid: new(1.0), Ask: new(1.2), DataType: rpc.MarketDataFrozen, AsOf: time.Now()}
		if strike == 100 {
			q.Delta = new(.6)
		}
		return rpc.AddCallCandidate{Contract: &rpc.ContractParams{ConID: 10000 + int(strike), Strike: strike}, Quote: q, Planning: PlanningOf(callSide, q, nil)}
	})
	if got.Contract == nil || got.Contract.Strike != 100 || got.Planning.DeltaStatus != "in_range" || !reflect.DeepEqual(sortedStrikes(quoted), []float64{100, 105, 110}) {
		t.Fatalf("nearer unqualified contract hid an in-range call: %+v quoted=%v", got, quoted)
	}
}

func TestAddCallSelectionUsesActualExpiryInventory(t *testing.T) {
	// SecDef lists 772/773/774 somewhere in the chain. For this expiry,
	// only five-dollar strikes exist. The former three nearest probes all
	// failed; 770 is valid and in range after 775's delta proves too low.
	now := time.Now()
	// A 14-day expiry keeps the 0.50–0.70 range these deltas are drawn for.
	expiry := now.AddDate(0, 0, 14).Format("20060102")
	call := func(k float64) ibkrlib.ResolvedOrderContract {
		return ibkrlib.ResolvedOrderContract{UnderConID: 17, MinTick: .01, ValidExchanges: "SMART", MarketRuleIDs: "27", Contract: ibkrlib.Contract{ConID: 10000 + int(k), Symbol: "SYNTH", SecType: "OPT", Expiry: expiry, Strike: k, Right: "C", Multiplier: 100, Currency: "USD", Exchange: "SMART", TradingClass: "SYNTH", LocalSymbol: "SYNTH call"}}
	}
	var quoted []float64
	var mu sync.Mutex
	quote := func(_ context.Context, exact ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
		k := exact.Contract.Strike
		mu.Lock()
		quoted = append(quoted, k)
		mu.Unlock()
		if k != 765 && k != 770 && k != 775 && k != 780 {
			return rpc.AddCallCandidate{Unavailable: "No exact contract"}
		}
		if exact.UnderConID != 17 || exact.MarketRuleIDs != "27" || exact.MinTick != .01 {
			t.Fatal("inventory routing evidence lost before quote", exact)
		}
		delta := map[float64]float64{765: .75, 770: .62, 775: .47, 780: .35}[k]
		contract := contractOf(exact.Contract)
		return rpc.AddCallCandidate{Contract: &contract, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}, Quote: &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.2), Delta: &delta}}
	}
	union := []ibkrlib.ResolvedOrderContract{call(765), call(770), call(772), call(773), call(774), call(775), call(780)}
	before := pickRound(context.Background(), callSide, union, 772.94, quote)
	if before.Contract != nil || !reflect.DeepEqual(sortedStrikes(quoted), []float64{772, 773, 774}) {
		t.Fatalf("fixture did not reproduce the old union probe failure: %+v %v", before, quoted)
	}
	quoted = nil
	actual := []ibkrlib.ResolvedOrderContract{call(765), call(770), call(775), call(780)}
	after := pickRound(context.Background(), callSide, actual, 772.94, quote)
	if after.Contract == nil || after.Contract.Strike != 770 || !reflect.DeepEqual(sortedStrikes(quoted), []float64{770, 775, 780}) {
		t.Fatalf("valid expiry call not selected: %+v %v", after, quoted)
	}
}

func TestAddCallSelectionKeepsQuoteBoundAndEligibility(t *testing.T) {
	for _, mode := range []string{"low-delta", "high-delta", "stale-model", "delayed-model", "missing-iv", "missing-grid"} {
		t.Run(mode, func(t *testing.T) {
			calls := make([]ibkrlib.ResolvedOrderContract, 6)
			for i := range calls {
				calls[i].Contract.Strike = 100 + float64(i)
			}
			var count atomic.Int32
			got := pickRound(context.Background(), callSide, calls, 100, func(context.Context, ibkrlib.ResolvedOrderContract) rpc.AddCallCandidate {
				count.Add(1)
				now := time.Now()
				q := &rpc.SetupOptionQuote{Status: rpc.SetupQuoteQuoted, DataType: rpc.MarketDataLive, ModelDataType: rpc.MarketDataLive, AsOf: now, ModelAsOf: now, IV: new(.2), Delta: new(.6)}
				row := rpc.AddCallCandidate{Contract: &rpc.ContractParams{ConID: 10001}, Quote: q, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}}
				switch mode {
				case "low-delta":
					q.Delta = new(.49)
				case "high-delta":
					q.Delta = new(.71)
				case "stale-model":
					q.ModelAsOf = now.Add(-16 * time.Second)
				case "delayed-model":
					q.ModelDataType = rpc.MarketDataDelayed
				case "missing-iv":
					q.IV = nil
				case "missing-grid":
					row.PriceIncrements = nil
				}
				return row
			})
			if count.Load() != 3 || got.Contract != nil || got.Unavailable == "" {
				t.Fatalf("quote bound or eligibility lost: %d %+v", count.Load(), got)
			}
		})
	}
}

func TestAddCallNeedsIndependentLiveModelEvidence(t *testing.T) {
	now := time.Now()
	q := &rpc.SetupOptionQuote{Status: "quoted", DataType: rpc.MarketDataLive, AsOf: now, IV: new(.3), Delta: new(.6), ModelAsOf: now, ModelDataType: rpc.MarketDataLive}
	row := rpc.AddCallCandidate{Contract: &rpc.ContractParams{ConID: 10001}, Quote: q, PriceIncrements: []rpc.SetupOptionPriceIncrement{{LowEdge: 0, Increment: .01}}}
	if !Suggestible(callSide, row, now) {
		t.Fatal("fresh exact model rejected")
	}
	q.ModelAsOf = now.Add(-16 * time.Second)
	if Suggestible(callSide, row, now) {
		t.Fatal("price freshened model")
	}
	q.ModelAsOf = now
	q.ModelDataType = rpc.MarketDataDelayed
	if Suggestible(callSide, row, now) {
		t.Fatal("delayed model upgraded")
	}
}

// Quote only the nearest actual contracts for this expiry. The broker's
// separate SecDef expiry/strike sets must never consume these three slots.
func pickRound(ctx context.Context, side Side, calls []ibkrlib.ResolvedOrderContract, spot float64, quote QuoteFunc) rpc.AddCallCandidate {
	row, _ := pickNear(ctx, side, calls, spot, quote)
	return row
}
