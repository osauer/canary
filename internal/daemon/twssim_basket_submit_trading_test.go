// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/cli"
	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const basketFirst = 920000

// basketDesk holds SYNA and lines further stocks.
func basketDesk(t *testing.T, lines int) *simDesk {
	t.Helper()
	return basketDeskWith(t, lines, twssim.Options{})
}

func basketDeskWith(t *testing.T, lines int, opts twssim.Options) *simDesk {
	t.Helper()
	setSessions(t, true)
	book := twssim.Default()
	for i := range lines {
		symbol := fmt.Sprintf("SYQ%c", 'A'+i)
		book.AddInstrument(twssim.Instrument{ConID: basketFirst + i, Symbol: symbol, SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", LongName: "SYNTHETIC " + symbol, Price: 40, Spread: 0.02})
		book.SetPosition(basketFirst+i, 4, 40)
	}
	opts.Book = book
	d := startSimDesk(t, opts, true)
	d.waitFor("the whole book", 30*time.Second, func() bool { pos := d.fullBook(); return pos != nil && len(pos.Stocks) == lines+1 })
	return d
}

// submitBasket sells half of every long, each broker read within timeoutMs (0
// is the daemon's own wait), and returns once the simulator has read the orders
// the daemon says it sent.
func (d *simDesk) submitBasket(timeoutMs int) rpc.TradeProposalReducePortfolioResult {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.TradeProposalReducePortfolioResult](d.t, d.srv, rpc.MethodTradeProposalsReducePortfolioSubmit, rpc.TradeProposalReducePortfolioParams{Percent: 50, Mode: rpc.ReduceModeLongs, RequestRef: "basket", TimeoutMs: timeoutMs, Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("basket submit: %+v", rerr)
	}
	for _, leg := range res.Legs {
		if leg.Placed {
			d.settleOnTheWire(leg.OrderRef)
		}
	}
	return res
}

// BS1. A basket evaluates the Rulebook once for all its legs. Every fill made
// the kept evaluation obsolete, so each leg read the whole book's quotes again
// for its warnings, and 25 legs did not fit the basket's deadline.
func TestSimulatedTWSBasketSubmitEvaluatesTheRulebookOnce(t *testing.T) {
	const lines = 8
	d := basketDesk(t, lines)
	quoted := func(i int) (n int) {
		for _, f := range d.sim.Recorder().Frames() {
			if f.Name == "reqMktData" && (slices.Contains(f.Fields, strconv.Itoa(basketFirst+i)) || slices.Contains(f.Fields, fmt.Sprintf("SYQ%c", 'A'+i))) {
				n++
			}
		}
		return n
	}
	before := make([]int, lines)
	for i := range before {
		before[i] = quoted(i)
	}
	// The basket asks for the longest wait a leg has: this scenario counts
	// evaluations, not how soon a busy machine reads the broker's answers.
	res := d.submitBasket(30_000)
	if placed := len(d.realPlaces()); placed != lines+1 || res.EligibleCount != lines+1 || res.BlockedCount != 0 {
		t.Fatalf("%d of %d legs were placed: %+v", placed, lines+1, res.Legs)
	}
	// Each line is quoted twice for its leg's review and send, once for the
	// basket's positions list and once for the Rulebook. The daemon's other
	// readers add a few on single lines, so the whole book is counted; an
	// evaluation for every leg makes twelve a line.
	total := 0
	for i := range before {
		total += quoted(i) - before[i]
	}
	t.Logf("%d quotes of %d lines", total, lines)
	if total < 2*lines || total > 8*lines {
		t.Errorf("%d lines were quoted %d times for a basket that sells each once", lines, total)
	}
}

// BS1a. A broker that takes two and a half seconds over each contract lookup
// has answered: the lookup waits as long as the leg's other broker reads do.
// It once had two seconds, the wait of an optional read of the price step, and
// a leg was refused though its answer was on the way.
func TestSimulatedTWSBasketWaitsForASlowContractLookup(t *testing.T) {
	d := basketDeskWith(t, 1, twssim.Options{DefinitionDelay: 2500 * time.Millisecond})
	res := d.submitBasket(0)
	for _, leg := range res.Legs {
		if !leg.Placed {
			t.Errorf("%s was not placed: %+v", leg.Symbol, leg.Blockers)
		}
	}
	if placed := len(d.realPlaces()); len(res.Legs) != 2 || placed != 2 {
		t.Fatalf("%d orders on the wire for %d legs, want 2 for 2", placed, len(res.Legs))
	}
}

// deskConn is the daemon as the CLI's connection to it.
type deskConn struct{ d *simDesk }

func (c deskConn) Call(_ context.Context, method string, params, out any) error {
	res, rerr := dispatchJSON[json.RawMessage](c.d.t, c.d.srv, method, params)
	if rerr != nil {
		return rerr
	}
	return json.Unmarshal(res, out)
}

func (c deskConn) Stream(context.Context, string, any, func(json.RawMessage) error) error {
	return errors.New("the basket streams nothing")
}

// BS1b. The broker never answers one leg's contract lookup. That leg alone is
// refused, with its reason, and nothing is sent for it, not even a WhatIf; the
// other eight are placed. The reader of the CLI sees both.
func TestSimulatedTWSBasketNamesTheLegWhoseLookupGetsNoAnswer(t *testing.T) {
	const lines, silent = 8, basketFirst + 5
	d := basketDesk(t, lines)
	d.sim.SilenceDefinition(silent)
	var out, stderr bytes.Buffer
	env := &cli.Env{Stdout: &out, Stderr: &stderr, Conn: deskConn{d}, Origin: rpc.OrderOriginAgent}
	if code := cli.Run(t.Context(), env, "proposals", []string{"reduce", "--portfolio", "--percent", "50", "--mode", rpc.ReduceModeLongs, "--timeout", "15s", "--request-ref", "basket", "--submit"}); code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	// The answer names no leg a scenario could settle on, so ask again with the
	// same reference: the basket is replayed, never sent twice.
	res := d.submitBasket(0)
	if !res.Replayed || res.EligibleCount != lines || res.BlockedCount != 1 {
		t.Errorf("the retry: replayed %v, %d placed and %d blocked", res.Replayed, res.EligibleCount, res.BlockedCount)
	}
	if placed := len(d.realPlaces()); placed != lines {
		t.Errorf("%d orders on the wire, want %d", placed, lines)
	}
	for _, f := range d.allPlaces() {
		if f.Order.ConID == silent {
			t.Errorf("an order went out for the leg without an answer: %+v", *f.Order)
		}
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"Legs 8 placed · 1 blocked of 9",
		"SELL 2 SYQF [blocked]",
		"The broker did not answer the contract lookup in time; nothing was placed. Try again.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the reader is not told %q:\n%s", want, &out)
		}
	}
	if n := strings.Count(text, "[blocked]"); n != 1 {
		t.Errorf("%d legs read as blocked, want 1:\n%s", n, &out)
	}
}

// BS2. A freeze stops the basket at the leg it reaches, though the legs share
// a Rulebook evaluation made before it: one set while the third leg is being
// reviewed refuses that leg and every later one, and only the first two are
// on the wire.
func TestSimulatedTWSFreezeStopsABasketAtTheLegItReaches(t *testing.T) {
	d := basketDesk(t, 4)
	reviewed := 0
	var onReview func()
	onReview = func() {
		if reviewed++; reviewed == 3 {
			d.planFreeze(true)
			return
		}
		d.sim.BeforeNextWhatIfAnswer(onReview)
	}
	d.sim.BeforeNextWhatIfAnswer(onReview)
	res := d.submitBasket(0)
	if len(res.Legs) != 5 || !res.Legs[0].Placed || !res.Legs[1].Placed {
		t.Fatalf("the legs before the freeze: %+v", res.Legs)
	}
	for i, leg := range res.Legs[2:] {
		if leg.Placed || len(leg.Blockers) == 0 || !strings.Contains(strings.ToLower(leg.Blockers[0].Message), "trading controls changed") && !strings.Contains(leg.Blockers[0].Message, "frozen") {
			t.Errorf("leg %d under the freeze: placed %v, blockers %+v", i+3, leg.Placed, leg.Blockers)
		}
		t.Logf("leg %d: %+v", i+3, leg.Blockers)
	}
	if sent := len(d.realPlaces()); sent != 2 {
		t.Fatalf("%d orders on the wire, want the 2 before the freeze", sent)
	}
}

// BS3. The same freeze set between two legs, after the second was placed.
func TestSimulatedTWSFreezeBetweenTwoLegsStopsTheNext(t *testing.T) {
	d := basketDesk(t, 2)
	cands := d.heldCandidates()
	rules := d.srv.basketRules(t.Context(), 0)
	for _, c := range cands[:2] {
		leg := d.srv.reduceLegSubmit(t.Context(), c, 0, rpc.OrderOriginAgent, "", rules)
		if !leg.Placed {
			t.Fatalf("%s before the freeze: %+v", c.Row.Symbol, leg.Blockers)
		}
		d.settleOnTheWire(leg.OrderRef)
	}
	d.planFreeze(true)
	leg := d.srv.reduceLegSubmit(t.Context(), cands[2], 0, rpc.OrderOriginAgent, "", rules)
	if leg.Placed || len(leg.Blockers) == 0 || len(d.realPlaces()) != 2 {
		t.Fatalf("the leg after the freeze: placed %v, blockers %+v, %d orders sent", leg.Placed, leg.Blockers, len(d.realPlaces()))
	}
	t.Logf("%+v", leg.Blockers)
}

// heldCandidates are whole-line sales of the held stocks and long options, as
// a basket prepares them.
func (d *simDesk) heldCandidates() []reduction.Candidate {
	d.t.Helper()
	pos, err := d.srv.reducePositions(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	var out []reduction.Candidate
	for _, row := range append(slices.Clone(pos.Stocks), pos.Options...) {
		if row.Quantity > 0 {
			out = append(out, reduction.Candidate{Row: row, Qty: int(row.Quantity)})
		}
	}
	return out
}
