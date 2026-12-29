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

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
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
                                  one-sided (bid only), no-greeks (an option's quote
                                  without its delta) or corrected-frozen (called live
                                  with its quote, then frozen 200 ms later)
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
  withhold KEY [off]              leave an account key (LookAheadExcessLiquidity) out of every
                                  account answer, or send it again (ends every connection)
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

// ctlMinArgs is how many arguments a command needs at least; a command not
// listed runs without any.
var ctlMinArgs = map[string]int{
	"quote": 2, "session": 2, "feed": 2, "spread": 2, "outside-order": 4, "transmit": 1, "churn": 1, "fault": 1,
	"cancel-confirm": 1, "link": 1, "fill": 1, "cash": 2, "position": 2, "options": 1, "account": 1, "withhold": 1,
}

// control applies one command to the simulator.
func control(sim *twssim.Server, args []string, now time.Time) (any, error) {
	if len(args) == 0 {
		return nil, errors.New(ctlUsage)
	}
	if n := ctlMinArgs[args[0]]; len(args) <= n {
		return nil, fmt.Errorf("%s needs %d arguments\n%s", args[0], n, ctlUsage)
	}
	switch args[0] {
	case "quote":
		return nil, controlQuote(sim, args)
	case "session":
		return nil, sim.SimulateSession(args[1], now, args[2:]...)
	case "feed":
		conID, err := listedConID(sim, args[1])
		if err != nil {
			return nil, err
		}
		return nil, sim.SetFeed(conID, args[2])
	case "spread":
		conID, err := listedConID(sim, args[1])
		if err != nil {
			return nil, err
		}
		pct, err := strconv.ParseFloat(args[2], 64)
		if err != nil {
			return nil, err
		}
		return nil, sim.SetSpread(conID, pct)
	case "outside-order":
		return controlOutsideOrder(sim, args)
	case "transmit":
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		return map[string]int{"order_id": id}, sim.TransmitHeld(id)
	case "churn":
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 1 {
			return nil, fmt.Errorf("churn needs a positive count")
		}
		return map[string]int{"frames": sim.Churn(n)}, nil
	case "fault":
		return controlFault(sim, args), nil
	case "cancel-confirm":
		id, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, err
		}
		return nil, sim.ConfirmCancel(id)
	case "link":
		if args[1] == "break" {
			sim.BreakLink()
			return nil, nil
		}
		return nil, sim.RestoreLink(args[1])
	case "fill":
		return nil, controlFill(sim, args)
	case "endday":
		sim.EndDay()
		return nil, nil
	case "cash":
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
		return nil, controlPosition(sim, args)
	case "options":
		return nil, controlOptions(sim, args, now)
	case "clock":
		return simulatedClock(args[1:])
	case "account":
		sim.Book().SetAccount(strings.ToUpper(args[1]))
		sim.DropSessions()
		return nil, nil
	case "withhold":
		if len(args) > 3 || (len(args) == 3 && args[2] != "off") {
			return nil, fmt.Errorf("withhold KEY [off]\n%s", ctlUsage)
		}
		if err := sim.Book().WithholdAccountValue(args[1], len(args) == 2); err != nil {
			return nil, err
		}
		sim.DropSessions()
		return nil, nil
	}
	return nil, fmt.Errorf("unknown command %q\n%s", args[0], ctlUsage)
}

// startSessions sets the sessions of the -session flag, separated by commas,
// each as the session command takes it. An empty flag leaves every market on
// the official calendar.
func startSessions(sim *twssim.Server, now time.Time, flag string) error {
	if strings.TrimSpace(flag) == "" {
		return nil
	}
	for entry := range strings.SplitSeq(flag, ",") {
		spec := strings.Fields(entry)
		if len(spec) < 2 || len(spec) > 3 { // three with SECS
			return fmt.Errorf(`-session needs a market and its hours, as in "us_equity open", not %q`, entry)
		}
		if err := sim.SimulateSession(spec[0], now, spec[1:]...); err != nil {
			return fmt.Errorf("-session: %w", err)
		}
	}
	return nil
}

// listedConID reads a contract argument: a contract ID as it is, or the
// symbol of a listed stock.
func listedConID(sim *twssim.Server, arg string) (int, error) {
	if conID, err := strconv.Atoi(arg); err == nil {
		return conID, nil
	}
	conID, ok := sim.Book().StockConID(arg)
	if !ok {
		return 0, fmt.Errorf("%s is not a listed stock", arg)
	}
	return conID, nil
}

// controlQuote applies quote SYMBOL LAST [BID ASK].
func controlQuote(sim *twssim.Server, args []string) error {
	last, err1 := number(args, 2)
	bid, err2 := number(args, 3)
	ask, err3 := number(args, 4)
	if err := errors.Join(err1, err2, err3); err != nil {
		return err
	}
	return sim.Book().SetQuote(args[1], bid, ask, last)
}

// controlOutsideOrder applies outside-order CONID BUY|SELL QTY LIMIT.
func controlOutsideOrder(sim *twssim.Server, args []string) (any, error) {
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
}

// controlFault applies fault KIND [CODE] [QTY] [MSG] and returns the fault as
// it was read; a code or quantity that is no number counts as none.
func controlFault(sim *twssim.Server, args []string) twssim.Fault {
	f := twssim.Fault{Kind: args[1]}
	if len(args) > 2 {
		f.Code, _ = strconv.Atoi(args[2])
	}
	f.Quantity, _ = number(args, 3)
	if len(args) > 4 {
		f.Message = strings.Join(args[4:], " ")
	}
	sim.ArmFault(f)
	return f
}

// controlFill applies fill ORDERID [QTY] [PRICE].
func controlFill(sim *twssim.Server, args []string) error {
	id, err := strconv.Atoi(args[1])
	if err != nil {
		return err
	}
	qty, err1 := number(args, 2)
	price, err2 := number(args, 3)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	return sim.Fill(id, qty, price)
}

// controlPosition applies position SYM|CONID QTY [AVGCOST] and streams the
// account.
func controlPosition(sim *twssim.Server, args []string) error {
	qty, err := strconv.ParseFloat(args[2], 64)
	if err != nil {
		return err
	}
	avg, _ := number(args, 3)
	conID, err := listedConID(sim, args[1])
	if err != nil {
		return err
	}
	if _, listed := sim.Book().Contract(conID); !listed {
		return fmt.Errorf("contract %d is not listed", conID)
	}
	if qty == 0 {
		sim.Book().ClosePosition(conID)
	} else {
		sim.Book().SetPosition(conID, qty, avg)
	}
	sim.PushAccount()
	return nil
}

// controlOptions applies options SYM [STRIKE...].
func controlOptions(sim *twssim.Server, args []string, now time.Time) error {
	conID, ok := sim.Book().StockConID(args[1])
	if !ok {
		return fmt.Errorf("%s is not a listed stock", args[1])
	}
	in, _ := sim.Book().Contract(conID)
	var strikes []float64
	for _, a := range args[2:] {
		k, err := strconv.ParseFloat(a, 64)
		if err != nil {
			return err
		}
		strikes = append(strikes, k)
	}
	if len(strikes) == 0 {
		strikes = twssim.DefaultStrikes(in.Price)
	}
	return sim.Book().ListOptions(conID, twssim.OptionExpiries(now), strikes)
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
