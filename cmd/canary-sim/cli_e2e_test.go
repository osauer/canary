// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A stock add from plan to fill. Planning and reviewing send the broker no
// order; placing sends the reviewed one, once, and only with its warnings
// acknowledged.
func TestCLIStockAddFromPlanToFill(t *testing.T) {
	s := startE2E(t)
	add := func(action string) cliResult {
		return s.run(t, "add", action, "SYNA", "--currency", "USD", "--limit", "50.10", "--quantity", "10", "--json")
	}
	var plan struct {
		Quantity int               `json:"quantity"`
		Before   float64           `json:"before"`
		After    float64           `json:"after"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	add("plan").result(t, &plan)
	if plan.Quantity != 10 || plan.After != plan.Before+10 {
		t.Fatalf("plan: %+v, want 10 shares on top of the holding", plan)
	}
	if len(plan.Warnings) == 0 {
		t.Fatal("the book holds no index protection, so the plan must warn")
	}
	var preview struct {
		PreviewToken   string `json:"preview_token"`
		SubmitEligible bool   `json:"submit_eligible"`
		Draft          struct {
			OrderRef string `json:"order_ref"`
		} `json:"draft"`
	}
	add("preview").result(t, &preview)
	if !preview.SubmitEligible || preview.PreviewToken == "" || preview.Draft.OrderRef == "" {
		t.Fatalf("preview: %+v, want an order that can be placed", preview)
	}
	s.requirePlaced(t, 0, "plan and preview")

	place := []string{"order", "place", "--preview-token", preview.PreviewToken, "--json"}
	if f := s.run(t, place...).failure(t, 1); f.Code != "trading_disabled" || f.Reason == "" {
		t.Fatalf("placing without the warnings acknowledged: %+v", f)
	}
	s.requirePlaced(t, 0, "a place without the acknowledgement")

	place = append(place, "--accept-add-warnings")
	var receipt struct {
		Accepted bool   `json:"accepted"`
		OrderRef string `json:"order_ref"`
		OrderID  int    `json:"reserved_order_id"`
	}
	s.run(t, place...).result(t, &receipt)
	if !receipt.Accepted || receipt.OrderRef != preview.Draft.OrderRef {
		t.Fatalf("place: %+v, want the reviewed order %s accepted", receipt, preview.Draft.OrderRef)
	}
	want := brokerOrder{Account: "U1234567", Symbol: "SYNA", Action: "BUY", OrderType: "LMT", TIF: "DAY", OrderRef: receipt.OrderRef,
		OrderID: receipt.OrderID, Quantity: 10, LimitPrice: 50.10, Transmit: true}
	if got := s.placed(t); len(got) != 1 || got[0] != want {
		t.Fatalf("the broker received %+v, want one %+v", got, want)
	}
	e2eWait(t, "the fill in order status", func() bool {
		var status struct {
			Order struct {
				Status string  `json:"lifecycle_status"`
				Filled float64 `json:"filled"`
			} `json:"order"`
		}
		s.run(t, "order", "status", receipt.OrderRef, "--json").result(t, &status)
		return status.Order.Status == "filled" && status.Order.Filled == 10
	})

	// The review was good for one order.
	if f := s.run(t, place...).failure(t, 1); f.Code != "trading_disabled" || f.Reason == "" {
		t.Fatalf("placing the same review twice: %+v", f)
	}
	s.requirePlaced(t, 1, "a second place of one review")
}

// The work list sets what Canary saved beside what happened on the account:
// before any order it lists saves and no order, and once an order is sent the
// order stands beside them.
func TestStatusDetailsListsSavesBesideOrders(t *testing.T) {
	s := startE2E(t)
	type amount struct {
		Count int64 `json:"count"`
	}
	type status struct {
		Work *struct {
			DatabaseBytes int64 `json:"database_bytes"`
			Day           *struct {
				Seconds    int64  `json:"seconds"`
				OrdersSent amount `json:"orders_sent"`
				Commits    amount `json:"commits"`
			} `json:"day"`
			Types []struct {
				Source string `json:"source"`
				Name   string `json:"name"`
				Day    amount `json:"day"`
			} `json:"types"`
		} `json:"work"`
	}
	read := func(args ...string) status {
		var out status
		s.run(t, append([]string{"status"}, args...)...).result(t, &out)
		return out
	}
	if plain := read("--json"); plain.Work != nil {
		t.Fatalf("status without --details carries the work list: %+v", plain.Work)
	}
	var before status
	e2eWait(t, "the first reading", func() bool {
		before = read("--details", "--json")
		return before.Work != nil && before.Work.Day != nil
	})
	if before.Work.DatabaseBytes <= 0 || before.Work.Day.OrdersSent.Count != 0 {
		t.Fatalf("before any order: %+v", before.Work)
	}

	var working json.RawMessage
	s.run(t, "order", "place", "--preview-token", s.reviewBuy(t, "45"), "--json").result(t, &working)
	e2eWait(t, "the sent order in the work list", func() bool {
		after := read("--details", "--json")
		if after.Work == nil || after.Work.Day == nil || after.Work.Day.OrdersSent.Count != 1 {
			return false
		}
		if after.Work.Day.Commits.Count <= before.Work.Day.Commits.Count {
			t.Fatalf("an order was journalled but the saves did not grow: %d then %d", before.Work.Day.Commits.Count, after.Work.Day.Commits.Count)
		}
		for _, typ := range after.Work.Types {
			if typ.Source == "event" && typ.Name == "send-completed" && typ.Day.Count == 1 {
				return true
			}
		}
		t.Fatalf("the order's journal row is not among the listed types: %+v", after.Work.Types)
		return false
	})
}

// savesOf is how often Canary has saved one stored type in the last day, as
// the work list counts it; false until the list has a first reading.
func (s *e2eStack) savesOf(t *testing.T, name string) (int64, bool) {
	t.Helper()
	var out struct {
		Work *struct {
			Types []struct {
				Name string `json:"name"`
				Day  struct {
					Count int64 `json:"count"`
				} `json:"day"`
			} `json:"types"`
		} `json:"work"`
	}
	s.run(t, "status", "--details", "--json").result(t, &out)
	if out.Work == nil {
		return 0, false
	}
	for _, typ := range out.Work.Types {
		if typ.Name == name {
			return typ.Day.Count, true
		}
	}
	return 0, true
}

// savesWhileStanding waits for the first save of a stored type, lets the book
// stand still for a while and returns how often the type was saved in it.
//
// The test joins the parallel ones here, once its clock runs. Go resumes a
// parallel test only after every serial test has ended, and then only a few
// at a time; the book stands still through both, so the wait overlaps them
// and does not add its whole length to the package. The stack is therefore
// one from startE2EStack.
func (s *e2eStack) savesWhileStanding(t *testing.T, name string, still time.Duration) int64 {
	t.Helper()
	var before int64
	e2eWait(t, "the first save of "+name, func() bool {
		n, ok := s.savesOf(t, name)
		before = n
		return ok && n > 0
	})
	since := time.Now()
	t.Parallel()
	time.Sleep(time.Until(since.Add(still)))
	after, _ := s.savesOf(t, name)
	return after - before
}

// With the book standing still, the proposals are refreshed twice a minute
// and not saved each time: a refresh that changes no row waits for the paced
// save. An order placed afterwards is still reviewed and sent, on a current
// snapshot.
func TestStandingProposalsAreNotSavedAgain(t *testing.T) {
	s := startE2EStack(t, e2eBinaries(t))
	if n := s.savesWhileStanding(t, "trade_proposals_current", 65*time.Second); n != 0 {
		t.Fatalf("with nothing moving the proposals were saved %d more times in 65 seconds", n)
	}
	var working json.RawMessage
	s.run(t, "order", "place", "--preview-token", s.reviewBuy(t, "45"), "--json").result(t, &working)
	s.requirePlaced(t, 1, "an order placed after the quiet stretch")
}

// A refused order says why in a form a program can read: the reason names the
// cause and the blockers are the checks that refused, and where trading itself
// is not possible the code stays trading_disabled. Nothing reaches the broker.
func TestCLIRefusalNamesItsReasonAndChecks(t *testing.T) {
	s := startE2E(t)

	t.Run("order limit", func(t *testing.T) {
		f := s.run(t, "order", "preview", "buy", "SYNA", "1000", "--limit", "50.10", "--json").failure(t, 1)
		if f.Reason != "order_risk_limit" || !f.blockedBy("order_risk_limit") {
			t.Fatalf("a buy past the order cap: %+v", f)
		}
		s.requirePlaced(t, 0, "a refused review")
	})

	t.Run("broker link down", func(t *testing.T) {
		token := s.reviewBuy(t, "45")
		s.ctl(t, "link", "break")
		s.waitTrading(t, true)
		f := s.run(t, "order", "place", "--preview-token", token, "--json").failure(t, 1)
		if f.Code != "trading_disabled" || f.Reason != "gateway_unavailable" || !f.blockedBy("gateway_unavailable") {
			t.Fatalf("placing with the broker's link down: %+v", f)
		}
		s.requirePlaced(t, 0, "a place with the link down")
		s.ctl(t, "link", "maintained")
		s.waitTrading(t, false)
	})

	t.Run("broker session changed during the review", func(t *testing.T) {
		// The review waits for a quote that never comes, and the broker ends
		// every connection meanwhile. The book holds no SYNB (contract 900002),
		// so only the review asks for its quote.
		s.ctl(t, "feed", "SYNB", "none")
		preview := []string{"order", "preview", "buy", "SYNB", "10", "--limit", "110", "--timeout", "3s", "--json"}
		done := s.start(t.Context(), preview, s.bin, preview...)
		e2eWait(t, "the review's quote request", func() bool {
			return slices.ContainsFunc(s.frames(t), func(f brokerFrame) bool {
				return f.Name == "reqMktData" && slices.Contains(f.Fields, "900002")
			})
		})
		s.ctl(t, "drop")
		res := <-done
		if res.err != nil {
			t.Fatal(res.err)
		}
		f := res.failure(t, 1)
		s.waitTrading(t, false)
		s.requirePlaced(t, 0, "a review whose session ended")
		if f.Code != "trading_disabled" || len(f.Blockers) == 0 || f.Reason != f.Blockers[0].Code {
			t.Fatalf("a review whose session ended: %+v", f)
		}
		if f.Reason != "broker_session_changed" {
			t.Fatalf("a review whose session ended: %+v, want broker_session_changed", f)
		}
	})

	t.Run("wrong flag", func(t *testing.T) {
		if f := s.run(t, "account", "--no-such-flag", "--json").failure(t, 2); f.Code != "usage" {
			t.Fatalf("a flag that does not exist: %+v", f)
		}
	})
}

// A freeze set at a terminal stops a reviewed order, and only a person at a
// terminal lifts it. A working order can still be cancelled.
func TestCLIFreezeStopsAReviewedOrder(t *testing.T) {
	s := startE2E(t)
	var working struct {
		OrderRef string `json:"order_ref"`
	}
	s.run(t, "order", "place", "--preview-token", s.reviewBuy(t, "45"), "--json").result(t, &working)
	token := s.reviewBuy(t, "44")
	s.requirePlaced(t, 1, "one order placed and one reviewed")

	s.atTerminal(t, "settings", "set", "trading.freeze=true")
	refused := func(when string) {
		t.Helper()
		f := s.run(t, "order", "place", "--preview-token", token, "--json").failure(t, 1)
		if f.Code != "trading_disabled" || f.Reason != "trading_frozen" || !f.blockedBy("trading_frozen") {
			t.Fatalf("placing %s: %+v", when, f)
		}
		s.requirePlaced(t, 1, "a place "+when)
	}
	refused("under a freeze")
	s.run(t, "settings", "set", "trading.freeze=false", "--json").failure(t, 1)
	refused("after a caller without a terminal tried to lift the freeze")

	e2eWait(t, "the working order in order status", func() bool {
		var status struct {
			Order struct {
				CancelEligible bool `json:"cancel_eligible"`
			} `json:"order"`
		}
		s.run(t, "order", "status", working.OrderRef, "--json").result(t, &status)
		return status.Order.CancelEligible
	})
	var cancelled struct {
		Accepted bool `json:"accepted"`
	}
	s.run(t, "order", "cancel", working.OrderRef, "--json").result(t, &cancelled)
	if !cancelled.Accepted {
		t.Fatal("a freeze kept a working order from being cancelled")
	}
	e2eWait(t, "the cancel at the broker", func() bool {
		for _, o := range s.brokerOrders(t) {
			if o.OrderRef == working.OrderRef {
				return o.Status == "Cancelled"
			}
		}
		return false
	})

	s.atTerminal(t, "settings", "set", "trading.freeze=false")
	s.run(t, "order", "place", "--preview-token", s.reviewBuy(t, "44"), "--json").result(t, &working)
	s.requirePlaced(t, 2, "a new review placed once the freeze is lifted")
}

// A change to an order entered by hand in TWS is refused, and the order left
// as it is, while the control has no proof on a paper account. The refusal is
// the command's JSON result; without --json the exit status says it.
//
// The order limits on a raise come after that proof, and the simulator offers
// no way to give one (see TestSimulatedTWSHandOrderRaiseIsHeldToTheOrderCap in
// internal/daemon for the limits themselves).
func TestCLIChangeOfAnOrderFromTWSNeedsItsProof(t *testing.T) {
	s := startE2E(t)
	s.atTerminal(t, "settings", "set", "trading.tws_order_control.enabled=true")
	// The refusal below has one code for a control switched off and one without
	// its proof: this is the second.
	var settings struct {
		Trading struct {
			Control struct {
				Enabled struct {
					Value bool `json:"value"`
				} `json:"enabled"`
			} `json:"tws_order_control"`
		} `json:"trading"`
	}
	s.run(t, "settings", "--json").result(t, &settings)
	if !settings.Trading.Control.Enabled.Value {
		t.Fatal("the control for orders from TWS was not switched on")
	}
	s.ctl(t, "outside-order", "900001", "BUY", "10", "45")
	var permID int
	e2eWait(t, "the hand order in orders open", func() bool {
		var open struct {
			Untracked []struct {
				PermID int `json:"perm_id"`
			} `json:"untracked"`
		}
		s.run(t, "orders", "open", "--json").result(t, &open)
		if len(open.Untracked) == 1 {
			permID = open.Untracked[0].PermID
		}
		return permID > 0
	})
	change := []string{"order", "tws-modify", strconv.Itoa(permID), "--quantity", "10", "--limit", "5000"}
	var res struct {
		Accepted bool   `json:"accepted"`
		Outcome  string `json:"outcome"`
		Message  string `json:"message"`
		Blockers []struct {
			Code string `json:"code"`
		} `json:"blockers"`
	}
	s.run(t, append(change, "--json")...).result(t, &res)
	if res.Accepted || res.Outcome != "refused" || res.Message == "" || len(res.Blockers) != 1 || res.Blockers[0].Code != "tws_order_control_off" {
		t.Fatalf("a change without the paper proof: %+v", res)
	}
	if got := s.run(t, change...); got.exit != 1 {
		t.Fatalf("a refused change exits %d without --json, want 1", got.exit)
	}
	s.requirePlaced(t, 0, "two refused changes")
	if got := s.brokerOrders(t); len(got) != 1 || got[0].LimitPrice != 45 || got[0].Quantity != 10 || got[0].Status != "Submitted" {
		t.Fatalf("the hand order after two refused changes: %+v", got)
	}
}

// An amount the broker sent as zero is 0, for a script and for an assistant,
// and never null: the book has realised nothing.
func TestAccountZeroIsZero(t *testing.T) {
	s := startE2E(t)
	check := func(t *testing.T, raw []byte) {
		t.Helper()
		var account map[string]json.RawMessage
		if err := json.Unmarshal(raw, &account); err != nil {
			t.Fatal(err)
		}
		if got := string(account["realized_pnl"]); got != "0" {
			t.Errorf("realized_pnl is %q, want 0", got)
		}
		for _, key := range []string{"net_liquidation", "maintenance_margin", "look_ahead_excess_liquidity"} {
			if v, err := strconv.ParseFloat(string(account[key]), 64); err != nil || v <= 0 {
				t.Errorf("%s is %q, want the amount the broker sent", key, account[key])
			}
		}
	}
	t.Run("cli", func(t *testing.T) {
		var raw json.RawMessage
		s.run(t, "account", "--json").result(t, &raw)
		check(t, raw)
	})
	t.Run("mcp", func(t *testing.T) {
		text, refused := s.mcp(t, "2025-06-18").call("canary_account", nil)
		if refused {
			t.Fatal(text)
		}
		check(t, []byte(text))
	})
}

// An amount the broker did not send is null, for a script and for an
// assistant, and never 0: nobody measured it. The amounts it did send stay,
// and a real zero stays 0.
func TestAccountAmountNotSentIsNull(t *testing.T) {
	s := startE2E(t)
	var stdout, stderr bytes.Buffer
	if code := runCtl([]string{"-dir", s.dir, "withhold", "NoSuchAccountKey"}, &stdout, &stderr); code == 0 {
		t.Fatalf("withholding a key the broker never sends was accepted: %s", stdout.String())
	}
	s.ctl(t, "withhold", "LookAheadExcessLiquidity")
	check := func(raw []byte) error {
		var account map[string]json.RawMessage
		if err := json.Unmarshal(raw, &account); err != nil {
			return err
		}
		if got := string(account["look_ahead_excess_liquidity"]); got != "null" {
			return fmt.Errorf("look_ahead_excess_liquidity is %q, want null", got)
		}
		if got := string(account["realized_pnl"]); got != "0" {
			return fmt.Errorf("realized_pnl is %q, want 0", got)
		}
		for _, key := range []string{"net_liquidation", "maintenance_margin", "look_ahead_maint_margin"} {
			if v, err := strconv.ParseFloat(string(account[key]), 64); err != nil || v <= 0 {
				return fmt.Errorf("%s is %q, want the amount the broker sent", key, account[key])
			}
		}
		return nil
	}
	// The daemon reads the account anew on the connection that follows the
	// one the control ended.
	var raw json.RawMessage
	var err error
	for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(250 * time.Millisecond) {
		if res := s.run(t, "account", "--json"); res.exit == 0 {
			res.result(t, &raw)
			if err = check(raw); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the account without the amount: %v\n%s", err, raw)
		}
	}
	text, refused := s.mcp(t, "2025-06-18").call("canary_account", nil)
	if refused {
		t.Fatal(text)
	}
	if err := check([]byte(text)); err != nil {
		t.Fatalf("mcp: %v\n%s", err, text)
	}
}

// The failures a command meets before any daemon answers are one JSON object
// too, with a code and the exit status a script already knows.
func TestCLIFailuresWithoutADaemon(t *testing.T) {
	bin := e2eBinaries(t)
	t.Parallel()
	dir := t.TempDir()
	// The socket sits below a file, so no daemon can listen there and none can
	// be started. Were one started all the same, its configuration reaches
	// nothing but a closed port of this machine.
	file := filepath.Join(dir, "file")
	config := filepath.Join(dir, "config.toml")
	for path, body := range map[string]string{
		file:   "",
		config: "[gateway]\nhost = \"127.0.0.1\"\nport = 1\nclient_id = 15\naccount = \"U1234567\"\ntls = false\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"PATH=/usr/bin:/bin"}
	for _, entry := range newStack(dir).env {
		if key, _, _ := strings.Cut(entry, "="); key == "CANARY_SOCKET" {
			entry = key + "=" + filepath.Join(file, "ibkr.sock")
		}
		env = append(env, entry)
	}
	c := e2eCanary{bin: filepath.Join(bin, "canary"), env: env}

	for name, tc := range map[string]struct {
		args []string
		exit int
		code string
	}{
		"unknown command":    {[]string{"no-such-command", "--json"}, 2, "usage"},
		"unreachable daemon": {[]string{"account", "--json"}, 1, "daemon_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			if f := c.run(t, tc.args...).failure(t, tc.exit); f.Code != tc.code {
				t.Fatalf("%+v, want code %s", f, tc.code)
			}
			// Without --json the same failure is text and the same status.
			if got := c.run(t, tc.args[0]); got.exit != tc.exit || len(got.stderr) == 0 || json.Valid(got.stderr) {
				t.Fatalf("without --json: exit %d, standard error %q", got.exit, got.stderr)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "ibkr-daemon.log")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a daemon was started: %v", err)
	}
}
