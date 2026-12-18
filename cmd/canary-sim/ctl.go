// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/marketcal"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

// The control channel: a Unix socket ctl.sock in the stack directory, one
// JSON request per connection ({"args": [...]}), one JSON reply
// ({"ok": bool, "error": "...", "result": ...}). `canary-sim ctl -dir D ...`
// is its client.
const ctlUsage = `canary-sim ctl -dir DIR COMMAND [ARGS]

Commands (against a running canary-sim in DIR):
  quote SYMBOL LAST [BID ASK]     set a listed stock's quote; its listed options reprice
                                  from the new price at once (move the stock over time by
                                  repeating it)
  feed SYM|CONID MODE             answer a contract's market data as MODE from now on:
                                  live (default), delayed, none (nothing arrives),
                                  one-sided (bid only) or no-greeks (an option's quote
                                  without its delta)
  spread CONID PCT                quote a contract PCT percent of its price wide (an
                                  option keeps following its stock); 0 restores it
  outside-order CONID BUY|SELL QTY LIMIT
                                  list a working limit order placed outside the client (a
                                  hand order in TWS); all-client open-order reads report it
  transmit ORDERID                press Transmit on an order the client sent untransmitted (a
                                  staged order's line in TWS); it then works or fills
  churn N                         re-send openOrder and orderStatus for every working order to
                                  every client N times (a burst of order frames)
  session MARKET open             open a market now (us_equity, us_options, de_xetra, uk_lse, hk_hkex)
  session MARKET closed           close it
  session us_equity night|pre-market|after-hours
                                  regular session shut, stocks in that phase of the trade day
  session MARKET opens-in SECS    closed now, opens SECS seconds from now
  session MARKET opened-ago SECS  open now, opened SECS seconds ago (so a wait after the
                                  open ends seconds from now), closes 6.5 hours after it
  session MARKET closes-in SECS   open now, closes SECS seconds from now
  fault KIND [CODE] [QTY] [MSG]   script the broker's answer to the next order:
                                  reject, reject-child, reject-after-ack, presubmitted,
                                  hold, partial (QTY), silent, drop, error (CODE);
                                  or to the next cancel: cancel-pending (held in
                                  PendingCancel until cancel-confirm), cancel-fill (the
                                  order fills as the cancel arrives), cancel-silent
                                  (cancelled, and nothing said)
  cancel-confirm ORDERID          confirm a cancel held in PendingCancel
  link break                      break the link between TWS and IBKR (1100): the broker
                                  acts on nothing until it is restored
  link maintained|lost            restore it with 1102 or 1101 and act on what waited
  fill ORDERID [QTY] [PRICE]      fill a working order (all, at the touch, by default)
  endday                          end every working DAY order, as the close does
  cash CCY AMOUNT                 set native cash and stream the account
  tick                            move the account by one cent and stream it
  frames [SINCE]                  recorded client frames from index SINCE (JSON), and the next mark
  orders                          the broker's orders (JSON)
  drop                            end every broker connection, as a TWS restart does
  account CODE                    log the broker in to another account (ends every connection)
  position SYM|CONID QTY [AVGCOST] set a holding (QTY 0 removes it; an option by its con id)
  options SYM [STRIKE...]         list a stock's option chain (Fridays near 5-120 days; default
                                  strikes 80-120% of the price in 5% steps, distinct, on a
                                  0.5/1/5 grid; a held contract is not listed twice)
  clock                           the daemon executor's simulated now (JSON: now, ahead_seconds)
  clock advance SECS              move the executor's clock forward SECS seconds; returns once
                                  the executor has finished a pass on the new time, so a period
                                  close, an opening wait or a re-price has already been acted on
  clock to TIME                   move it forward to TIME (RFC 3339); never backward. Sessions,
                                  quotes and the preview gates stay on the wall clock: open a
                                  session on the wall clock, then advance inside it`

type ctlRequest struct {
	Args []string `json:"args"`
}

type ctlReply struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// serveControl answers control requests until the listener closes.
func serveControl(ln net.Listener, sim *twssim.Server) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			var req ctlRequest
			if err := json.NewDecoder(c).Decode(&req); err != nil {
				_ = json.NewEncoder(c).Encode(ctlReply{Error: err.Error()})
				return
			}
			result, err := control(sim, req.Args, time.Now())
			reply := ctlReply{OK: err == nil, Result: result}
			if err != nil {
				reply.Error = err.Error()
			}
			_ = json.NewEncoder(c).Encode(reply)
		}()
	}
}

func number(args []string, i int) (float64, error) {
	if i >= len(args) {
		return 0, nil
	}
	return strconv.ParseFloat(args[i], 64)
}

// control applies one command to the simulator.
func control(sim *twssim.Server, args []string, now time.Time) (any, error) {
	if len(args) == 0 {
		return nil, errors.New(ctlUsage)
	}
	need := func(n int) error {
		if len(args) < n {
			return fmt.Errorf("%s needs %d arguments\n%s", args[0], n-1, ctlUsage)
		}
		return nil
	}
	switch args[0] {
	case "quote":
		if err := need(3); err != nil {
			return nil, err
		}
		last, err1 := number(args, 2)
		bid, err2 := number(args, 3)
		ask, err3 := number(args, 4)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, err
		}
		return nil, sim.Book().SetQuote(args[1], bid, ask, last)
	case "session":
		if err := need(3); err != nil {
			return nil, err
		}
		return nil, setSession(sim, args[1], args[2:], now)
	case "feed", "spread":
		if err := need(3); err != nil {
			return nil, err
		}
		conID, err := strconv.Atoi(args[1])
		if err != nil {
			var ok bool
			if conID, ok = sim.Book().StockConID(args[1]); !ok {
				return nil, fmt.Errorf("%s is not a listed stock", args[1])
			}
		}
		if args[0] == "feed" {
			return nil, sim.SetFeed(conID, args[2])
		}
		pct, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return nil, err
		}
		return nil, sim.SetSpread(conID, pct)
	case "outside-order":
		if err := need(5); err != nil {
			return nil, err
		}
		conID, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		qty, err1 := number(args, 3)
		limit, err2 := number(args, 4)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		id, err := sim.AddOutsideOrder(conID, strings.ToUpper(args[2]), qty, limit)
		return map[string]int{"order_id": id}, err
	case "transmit":
		if err := need(2); err != nil {
			return nil, err
		}
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		return map[string]int{"order_id": id}, sim.TransmitHeld(id)
	case "churn":
		if err := need(2); err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 1 {
			return nil, fmt.Errorf("churn needs a positive count")
		}
		return map[string]int{"frames": sim.Churn(n)}, nil
	case "fault":
		if err := need(2); err != nil {
			return nil, err
		}
		f := twssim.Fault{Kind: args[1]}
		if len(args) > 2 {
			f.Code, _ = strconv.Atoi(args[2])
		}
		f.Quantity, _ = number(args, 3)
		if len(args) > 4 {
			f.Message = strings.Join(args[4:], " ")
		}
		sim.ArmFault(f)
		return f, nil
	case "cancel-confirm":
		if err := need(2); err != nil {
			return nil, err
		}
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		return nil, sim.ConfirmCancel(id)
	case "link":
		if err := need(2); err != nil {
			return nil, err
		}
		if args[1] == "break" {
			sim.BreakLink()
			return nil, nil
		}
		return nil, sim.RestoreLink(args[1])
	case "fill":
		if err := need(2); err != nil {
			return nil, err
		}
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		qty, err1 := number(args, 2)
		price, err2 := number(args, 3)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		return nil, sim.Fill(id, qty, price)
	case "endday":
		sim.EndDay()
		return nil, nil
	case "cash":
		if err := need(3); err != nil {
			return nil, err
		}
		amount, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return nil, err
		}
		sim.Book().SetCash(strings.ToUpper(args[1]), amount)
		sim.PushAccount()
		return nil, nil
	case "tick":
		base := sim.Book().Base()
		sim.Book().SetCash(base, sim.Book().Cash(base)+0.01)
		sim.PushAccount()
		return nil, nil
	case "frames":
		since := 0
		if len(args) > 1 {
			since, _ = strconv.Atoi(args[1])
		}
		frames := sim.Recorder().Frames()
		since = min(max(since, 0), len(frames))
		return map[string]any{"next": len(frames), "frames": frames[since:]}, nil
	case "orders":
		return sim.Book().Orders(), nil
	case "drop":
		sim.DropSessions()
		return nil, nil
	case "position":
		if err := need(3); err != nil {
			return nil, err
		}
		qty, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return nil, err
		}
		avg, _ := number(args, 3)
		conID, err := strconv.Atoi(args[1])
		if err != nil {
			var ok bool
			if conID, ok = sim.Book().StockConID(args[1]); !ok {
				return nil, fmt.Errorf("%s is not a listed stock", args[1])
			}
		}
		if _, listed := sim.Book().Contract(conID); !listed {
			return nil, fmt.Errorf("contract %d is not listed", conID)
		}
		if qty == 0 {
			sim.Book().ClosePosition(conID)
		} else {
			sim.Book().SetPosition(conID, qty, avg)
		}
		sim.PushAccount()
		return nil, nil
	case "options":
		if err := need(2); err != nil {
			return nil, err
		}
		conID, ok := sim.Book().StockConID(args[1])
		if !ok {
			return nil, fmt.Errorf("%s is not a listed stock", args[1])
		}
		in, _ := sim.Book().Contract(conID)
		var strikes []float64
		for _, a := range args[2:] {
			k, err := strconv.ParseFloat(a, 64)
			if err != nil {
				return nil, err
			}
			strikes = append(strikes, k)
		}
		if len(strikes) == 0 {
			strikes = twssim.DefaultStrikes(in.Price)
		}
		return nil, sim.Book().ListOptions(conID, twssim.OptionExpiries(now), strikes)
	case "clock":
		return simulatedClock(args[1:])
	case "account":
		if err := need(2); err != nil {
			return nil, err
		}
		sim.Book().SetAccount(strings.ToUpper(args[1]))
		sim.DropSessions()
		return nil, nil
	}
	return nil, fmt.Errorf("unknown command %q\n%s", args[0], ctlUsage)
}

// clockReading is what `ctl clock` answers.
type clockReading struct {
	Now          time.Time `json:"now"`
	AheadSeconds float64   `json:"ahead_seconds"`
}

// simulatedClock reads or advances the simulated executor's clock.
func simulatedClock(spec []string) (any, error) {
	read := func(now time.Time) clockReading {
		return clockReading{Now: now.UTC(), AheadSeconds: time.Until(now).Round(time.Millisecond).Seconds()}
	}
	if len(spec) == 0 {
		return read(marketcal.SimulatedNow()), nil
	}
	if len(spec) < 2 {
		return nil, fmt.Errorf("clock %s needs a value\n%s", spec[0], ctlUsage)
	}
	var by time.Duration
	switch spec[0] {
	case "advance":
		secs, err := strconv.ParseFloat(spec[1], 64)
		if err != nil {
			return nil, fmt.Errorf("seconds %q", spec[1])
		}
		by = time.Duration(secs * float64(time.Second))
	case "to":
		at, err := time.Parse(time.RFC3339Nano, spec[1])
		if err != nil {
			return nil, fmt.Errorf("time %q is not RFC 3339", spec[1])
		}
		by = at.Sub(marketcal.SimulatedNow())
	default:
		return nil, fmt.Errorf("clock %q: advance SECS or to TIME", spec[0])
	}
	now, err := marketcal.AdvanceSimulatedClock(by)
	if err != nil {
		return nil, err
	}
	return read(now), nil
}

var ctlMarkets = map[string]marketcal.Market{
	twssim.MarketUSEquity: marketcal.MarketUSEquity, twssim.MarketUSOptions: marketcal.MarketUSOptions,
	twssim.MarketDEXetra: marketcal.MarketDEXetra, twssim.MarketUKLSE: marketcal.MarketUKLSE,
	twssim.MarketHKHKEX: marketcal.MarketHKHKEX,
}

// setSession sets a market's synthetic hours in both the simulated exchange
// and the simulated daemon's calendar, at wall-clock time.
func setSession(sim *twssim.Server, market string, spec []string, now time.Time) error {
	cal, ok := ctlMarkets[market]
	if !ok {
		return fmt.Errorf("unknown market %q", market)
	}
	const day = 6*time.Hour + 30*time.Minute
	// Any session command resets the trade-day phase; the three phase
	// commands below set it again.
	if cal == marketcal.MarketUSEquity {
		marketcal.SimulateSessionPhase("")
	}
	if phase, ok := map[string]string{"night": "overnight", "pre-market": "pre_market", "after-hours": "post_market"}[spec[0]]; ok {
		if cal != marketcal.MarketUSEquity {
			return fmt.Errorf("session %s: only us_equity has a %s phase", market, spec[0])
		}
		// The regular session is shut in the calendar and at the exchange;
		// the phase says stocks trade outside it.
		marketcal.SimulateSession(cal, marketcal.Window{})
		marketcal.SimulateSessionPhase(phase)
		sim.SetSession(market, false)
		return nil
	}
	switch spec[0] {
	case "open":
		marketcal.SimulateSession(cal, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(day)})
		sim.SetSession(market, true)
	case "closed":
		marketcal.SimulateSession(cal, marketcal.Window{})
		sim.SetSession(market, false)
	case "opens-in", "closes-in", "opened-ago":
		if len(spec) < 2 {
			return fmt.Errorf("%s needs seconds", spec[0])
		}
		secs, err := strconv.Atoi(spec[1])
		if err != nil || secs < 0 {
			return fmt.Errorf("seconds %q", spec[1])
		}
		at := now.Add(time.Duration(secs) * time.Second)
		if spec[0] == "opened-ago" {
			opened := now.Add(-time.Duration(secs) * time.Second)
			marketcal.SimulateSession(cal, marketcal.Window{Open: opened, Close: opened.Add(day)})
			sim.SetSession(market, true)
			return nil
		}
		if spec[0] == "opens-in" {
			marketcal.SimulateSession(cal, marketcal.Window{Open: at, Close: at.Add(day)})
			sim.SetSession(market, false)
			time.AfterFunc(time.Until(at), func() { sim.SetSession(market, true) })
			return nil
		}
		marketcal.SimulateSession(cal, marketcal.Window{Open: now.Add(-time.Hour), Close: at})
		sim.SetSession(market, true)
		time.AfterFunc(time.Until(at), func() { sim.SetSession(market, false) })
	default:
		return fmt.Errorf("session %q: open, closed, night, pre-market, after-hours, opens-in SECS, opened-ago SECS or closes-in SECS", spec[0])
	}
	return nil
}

// runCtl is `canary-sim ctl`: it sends one command to a running canary-sim
// and prints the reply's result as JSON.
func runCtl(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("canary-sim ctl", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, ctlUsage) }
	dir := flags.String("dir", "", "the running canary-sim's directory")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || flags.NArg() == 0 {
		fmt.Fprintln(stderr, ctlUsage)
		return 2
	}
	c, err := net.Dial("unix", filepath.Join(*dir, "ctl.sock"))
	if err != nil {
		fmt.Fprintln(stderr, "canary-sim ctl:", err)
		return 1
	}
	defer c.Close()
	if err := json.NewEncoder(c).Encode(ctlRequest{Args: flags.Args()}); err != nil {
		fmt.Fprintln(stderr, "canary-sim ctl:", err)
		return 1
	}
	var reply ctlReply
	if err := json.NewDecoder(bufio.NewReader(c)).Decode(&reply); err != nil {
		fmt.Fprintln(stderr, "canary-sim ctl:", err)
		return 1
	}
	if !reply.OK {
		fmt.Fprintln(stderr, "canary-sim ctl:", reply.Error)
		return 1
	}
	if reply.Result != nil {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(reply.Result)
	}
	return 0
}
