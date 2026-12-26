// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// exerciseFrame is an exerciseOptions request field by field as IBKR's
// EClient.exerciseOptions sends it at server version 203.
func exerciseFrame(ticker int, in Instrument, action, quantity, override int) []string {
	return []string{"2", itoa(ticker), itoa(in.ConID), in.Symbol, "OPT", in.Expiry, num(in.Strike), in.Right, "100", "SMART", in.Currency, in.LocalSymbol, in.TradingClass,
		itoa(action), itoa(quantity), DefaultAccount, itoa(override), "", "", "0"}
}

// An accepted exercise moves the option line, the shares at the strike and
// the cash at once, with no commission, and pushes the portfolio.
func TestServerExercisesAnOption(t *testing.T) {
	b := OptionsBook(time.Now())
	exp := OptionExpiries(time.Now())[3]
	s := Start(t, Options{Book: b})
	cl := readyClient(t, s)
	cl.send(textMessage(reqAccountUpdates, "2", "1", DefaultAccount))
	cl.until(msgAccountDownloadEnd)
	option := func(strike float64, right string) Instrument {
		id, ok := b.OptionConIDFor(900001, exp, strike, right)
		if !ok {
			t.Fatalf("no %v %s", strike, right)
		}
		in, _ := b.Contract(id)
		return in
	}

	// A put delivers the shares held, at its strike.
	put := option(55, "P")
	b.SetPosition(put.ConID, 1, 600)
	cash := b.Cash("USD")
	cl.send(textMessage(exerciseOptions, exerciseFrame(41, put, 1, 1, 0)...))
	if _, row := cl.until(msgPortfolioValue); !strings.HasPrefix(string(row), "8\x00900001\x00SYNA\x00") {
		t.Fatalf("first portfolio row after the exercise: %q", row)
	}
	if _, held := b.Position(put.ConID); held {
		t.Fatal("the put is still held")
	}
	if _, held := b.Position(900001); held || !near(b.Cash("USD"), cash+5500) {
		t.Fatalf("shares held %t, cash %v after %v", held, b.Cash("USD"), cash)
	}

	// A call takes shares in at its strike; their cost is the strike and the
	// call's own cost.
	call := option(45, "C")
	b.SetPosition(call.ConID, 2, 700)
	cash = b.Cash("USD")
	cl.send(textMessage(exerciseOptions, exerciseFrame(42, call, 1, 1, 0)...))
	cl.sync()
	if p, _ := b.Position(call.ConID); p.Quantity != 1 {
		t.Fatalf("calls left %v", p.Quantity)
	}
	if p, _ := b.Position(900001); p.Quantity != 100 || p.AvgCost != 52 || !near(b.Cash("USD"), cash-4500) {
		t.Fatalf("shares %+v, cash %v after %v", p, b.Cash("USD"), cash)
	}
	if n := len(b.Executions()); n != 0 {
		t.Fatalf("%d execution reports for an exercise, none is modelled", n)
	}

	// A lapse ends the option and moves nothing else.
	otm := option(60, "C")
	b.SetPosition(otm.ConID, 1, 80)
	cash = b.Cash("USD")
	cl.send(textMessage(exerciseOptions, exerciseFrame(43, otm, 2, 1, 0)...))
	cl.sync()
	if _, held := b.Position(otm.ConID); held || b.Cash("USD") != cash {
		t.Fatalf("after a lapse: held %t, cash %v after %v", held, b.Cash("USD"), cash)
	}
}

// Every refusal answers under the request's ticker id and moves nothing.
func TestServerRefusesAnExercise(t *testing.T) {
	b := OptionsBook(time.Now())
	exp := OptionExpiries(time.Now())[3]
	id, _ := b.OptionConIDFor(900001, exp, 45, "C")
	call, _ := b.Contract(id)
	b.SetPosition(id, 1, 700)
	otmID, _ := b.OptionConIDFor(900001, exp, 60, "C")
	otm, _ := b.Contract(otmID)
	b.SetPosition(otmID, 1, 80)
	s := Start(t, Options{Book: b})
	cl := readyClient(t, s)
	edit := func(fs []string, i int, v string) []string {
		fs = slices.Clone(fs)
		fs[i] = v
		return fs
	}
	good := exerciseFrame(7, call, 1, 1, 0)
	for _, tc := range []struct {
		name string
		fs   []string
		code int
		text string
	}{
		{"without the last two fields", good[:18], codeReadError, "18 fields"},
		{"another account", edit(good, 15, "U7654321"), 321, "account"},
		{"an unknown contract", edit(good, 2, "999999"), 200, "No security definition"},
		{"another strike than the contract's", edit(good, 6, "46"), 200, "No security definition"},
		{"an action IBKR does not name", edit(good, 13, "3"), 321, "action"},
		{"more than is held", edit(good, 14, "2"), codeRejected, "server rejection"},
		{"none", edit(good, 14, "0"), codeRejected, "server rejection"},
		{"out of the money", exerciseFrame(7, otm, 1, 1, 0), codeRejected, "not in-the-money"},
		{"a lapse in the money", edit(good, 13, "2"), codeRejected, "Lapse ignored"},
	} {
		cl.send(textMessage(exerciseOptions, tc.fs...))
		if code, text := cl.errorCode(7); code != tc.code || !strings.Contains(text, tc.text) {
			t.Errorf("%s: %d %q", tc.name, code, text)
		}
	}
	// The account cannot carry the shares.
	b.SetCash("USD", 0)
	b.SetPosition(900001, 0, 0)
	if err := b.SetMargin(900001, Margin{Initial: 5, Maintenance: 5}); err != nil {
		t.Fatal(err)
	}
	before := b.Cash("USD")
	cl.send(textMessage(exerciseOptions, good...))
	if code, text := cl.errorCode(7); code != codeRejected || text != insufficientMargin {
		t.Errorf("margin: %d %q", code, text)
	}
	if p, _ := b.Position(id); p.Quantity != 1 {
		t.Errorf("a refused exercise left %v calls", p.Quantity)
	}
	if _, held := b.Position(900001); held || b.Cash("USD") != before {
		t.Errorf("a refused exercise moved shares (%t) or cash (%v)", held, b.Cash("USD"))
	}
	// Overridden, an option out of the money is exercised.
	b.SetCash("USD", 100_000)
	if err := b.SetMargin(900001, Margin{Initial: 0.25, Maintenance: 0.25}); err != nil {
		t.Fatal(err)
	}
	cl.send(textMessage(exerciseOptions, exerciseFrame(8, otm, 1, 1, 1)...))
	cl.sync()
	if _, held := b.Position(otmID); held {
		t.Error("an overridden exercise was refused")
	}
}
