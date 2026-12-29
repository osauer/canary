// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"strconv"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The controls an exit plan's end-to-end tests use: a session opened a few
// seconds short of the plan's wait, a stock move its options follow, a
// stock feed that stops being usable, and an option spread too wide to sell.
func TestControlsForExitPlans(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	sim := twssim.Start(t, twssim.Options{Book: twssim.OptionsBook(time.Now())})
	now := time.Now()
	if _, err := control(sim, []string{"session", "us_options", "opened-ago", "1195"}, now); err != nil {
		t.Fatal(err)
	}
	s, err := marketcal.New().SessionAt(marketcal.MarketUSOptions, now)
	if err != nil || !s.IsOpen || s.Open.Sub(now.Add(-1195*time.Second)).Abs() > time.Second {
		t.Fatalf("opened-ago: %+v %v", s, err)
	}
	exps := twssim.OptionExpiries(now)
	call, _ := sim.Book().OptionConIDFor(900001, exps[3], 50, "C")
	before, _ := sim.Book().Contract(call)
	if _, err := control(sim, []string{"quote", "SYNA", "53"}, now); err != nil {
		t.Fatal(err)
	}
	after, _ := sim.Book().Contract(call)
	if after.Price <= before.Price {
		t.Fatalf("the call did not follow its stock: %g then %g", before.Price, after.Price)
	}
	for _, args := range [][]string{{"feed", "SYNA", "delayed"}, {"feed", "SYNA", "none"}, {"feed", "SYNA", "one-sided"}, {"feed", "SYNA", "live"},
		{"spread", strconv.Itoa(call), "60"}, {"spread", strconv.Itoa(call), "0"}} {
		if _, err := control(sim, args, now); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"feed", "SYNA", "sometimes"}, {"feed", "SYNQ", "none"}, {"spread", "1", "10"}, {"session", "us_options", "opened-ago", "x"}} {
		if _, err := control(sim, args, now); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
}

// The trade-day phases a single synthetic window cannot express: the regular
// session reads shut and the phase says stocks trade outside it. Any other
// session command returns to regular-or-closed.
func TestSessionPhaseControls(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	sim := twssim.Start(t, twssim.Options{})
	now := time.Now()
	cal := marketcal.New()
	for spec, want := range map[string]marketcal.Phase{"night": marketcal.PhaseOvernight, "pre-market": marketcal.PhasePreMarket, "after-hours": marketcal.PhasePostMarket} {
		if _, err := control(sim, []string{"session", "us_equity", spec}, now); err != nil {
			t.Fatal(err)
		}
		session, err := cal.SessionAt(marketcal.MarketUSEquity, now)
		if phase, _, _ := cal.USEquityPhaseAt(now); phase != want || err != nil || session.IsOpen {
			t.Fatalf("%s: phase %q, regular session open %v", spec, phase, session.IsOpen)
		}
	}
	if _, err := control(sim, []string{"session", "us_equity", "open"}, now); err != nil {
		t.Fatal(err)
	}
	if phase, _, _ := cal.USEquityPhaseAt(now); phase != marketcal.PhaseRegular {
		t.Fatalf("after open: phase %q", phase)
	}
	if _, err := control(sim, []string{"session", "us_options", "night"}, now); err == nil {
		t.Fatal("a night phase for the options market was accepted")
	}
}

// The executor clock: read, advanced by seconds or to an instant, never
// moved backward. canary-sim's daemon is stood in for by an executor that
// follows the clock.
func TestClockControl(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	t.Cleanup(marketcal.OnSimulatedClockAdvance(marketcal.NoteSimulatedExecutorPass))
	sim := twssim.Start(t, twssim.Options{})
	read := func(args ...string) clockReading {
		t.Helper()
		out, err := control(sim, append([]string{"clock"}, args...), time.Now())
		if err != nil {
			t.Fatalf("clock %v: %v", args, err)
		}
		return out.(clockReading)
	}
	if r := read(); r.AheadSeconds != 0 {
		t.Fatalf("a fresh clock runs ahead: %+v", r)
	}
	if r := read("advance", "300"); r.AheadSeconds < 299 || r.AheadSeconds > 301 {
		t.Fatalf("advance 300: %+v", r)
	}
	target := marketcal.SimulatedNow().Add(90 * time.Second).Truncate(time.Second)
	// Truncating the target drops up to a second of the 390 ahead, and the
	// wall clock moves on before the read: late in a second the clock is
	// just under 389 ahead (388.925 in one run).
	if r := read("to", target.Format(time.RFC3339)); r.Now.Sub(target).Abs() > 100*time.Millisecond || r.AheadSeconds < 388 || r.AheadSeconds > 390 {
		t.Fatalf("to %s: %+v", target, r)
	}
	for _, args := range [][]string{{"clock", "advance", "-5"}, {"clock", "advance", "0"}, {"clock", "to", "2020-01-02T15:04:05Z"}, {"clock", "advance"}, {"clock", "back", "5"}, {"clock", "to", "noon"}} {
		if _, err := control(sim, args, time.Now()); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
}

// A stack can start with every market's session set, so that nothing the
// daemon reads at its start follows the official calendar of the hour.
func TestStartSessionsSetsEveryMarketNamed(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	sim := twssim.Start(t, twssim.Options{Book: twssim.OptionsBook(time.Now())})
	now := time.Now()
	if err := startSessions(sim, now, "us_equity open, us_options closes-in 90,hk_hkex closed"); err != nil {
		t.Fatal(err)
	}
	cal := marketcal.New()
	for market, open := range map[marketcal.Market]bool{marketcal.MarketUSEquity: true, marketcal.MarketUSOptions: true, marketcal.MarketHKHKEX: false} {
		if s, err := cal.SessionAt(market, now); err != nil || s.IsOpen != open || s.Source != "twssim" {
			t.Errorf("%s: open %v from %q, %v; want %v from the simulator", market, s.IsOpen, s.Source, err, open)
		}
	}
	for _, bad := range []string{"us_equity", "us_equity open,", "us_equity open us_options open", "mars open"} {
		if err := startSessions(sim, now, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
