// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestSetupMarkoutHorizonsFollowTheExchangeCalendar(t *testing.T) {
	t.Parallel()
	cal := marketcal.New()
	cases := []struct {
		name, fill, t30, nextClose string
	}{
		{"inside session", "2026-10-01 10:00", "2026-10-01 10:30", "2026-10-02 16:00"},
		{"carries remainder across the next open", "2026-10-01 15:45", "2026-10-02 09:45", "2026-10-02 16:00"},
		{"carries across a weekend", "2026-10-02 15:50", "2026-10-05 09:50", "2026-10-05 16:00"},
		{"pre-market fill counts from the open", "2026-10-01 08:00", "2026-10-01 10:00", "2026-10-01 16:00"},
		{"after-hours fill counts from the next open", "2026-10-01 17:30", "2026-10-02 10:00", "2026-10-02 16:00"},
		{"skips the holiday and uses the early close", "2026-11-25 15:50", "2026-11-27 09:50", "2026-11-27 13:00"},
		{"early close carries into the next week", "2026-11-27 12:45", "2026-11-30 09:45", "2026-11-30 16:00"},
		{"ends exactly at the close", "2026-10-01 15:30", "2026-10-01 16:00", "2026-10-02 16:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fill := markoutET(t, tc.fill)
			t30, ok := regularMinutesAfter(cal, marketcal.MarketUSEquity, fill, MarkoutMinutes)
			if !ok || !t30.Equal(markoutET(t, tc.t30)) {
				t.Fatalf("t30 = %s ok=%t, want %s", t30, ok, tc.t30)
			}
			closeAt, ok := nextClose(cal, marketcal.MarketUSEquity, fill)
			if !ok || !closeAt.Equal(markoutET(t, tc.nextClose)) {
				t.Fatalf("next close = %s ok=%t, want %s", closeAt, ok, tc.nextClose)
			}
		})
	}
	if _, ok := regularMinutesAfter(cal, marketcal.MarketUSEquity, markoutET(t, "2028-12-29 15:50"), MarkoutMinutes); ok {
		t.Fatal("a target beyond embedded calendar coverage was invented")
	}
}

func TestSetupMarkoutOptionsUseTheSingleNameSession(t *testing.T) {
	t.Parallel()
	fill := markoutFill(markoutET(t, "2026-10-01 15:50"), "ref-opt", "exec-opt")
	fill.SecType, fill.ConID, fill.Expiry, fill.Strike, fill.Right, fill.Multiplier = "OPT", 9101, "20261120", 25, "C", 100
	targets := MarkoutTargets(fill, marketcal.New(), fill.At)
	if targets[0].Status != rpc.SetupMarkoutPending || !targets[0].TargetAt.Equal(markoutET(t, "2026-10-02 09:50")) {
		t.Fatalf("option t30 = %+v", targets[0])
	}
	if !targets[1].TargetAt.Equal(markoutET(t, "2026-10-02 16:00")) || targets[1].Contract.Right != "C" || targets[1].Contract.Multiplier != 100 {
		t.Fatalf("option next close used another session or lost identity: %+v", targets[1])
	}
	fill.Multiplier = 0
	for _, target := range MarkoutTargets(fill, marketcal.New(), fill.At) {
		if target.Status != rpc.SetupMarkoutMissing || target.Reason != "option_identity_incomplete" {
			t.Fatalf("incomplete option identity was scheduled: %+v", target)
		}
	}
}

func TestSetupMarkoutAcceptsOnlyCanaryPreviewPathFills(t *testing.T) {
	t.Parallel()
	base := markoutFill(markoutET(t, "2026-10-01 10:00"), "ref-1", "exec-1")
	if !MarkoutEligible(base) {
		t.Fatal("preview-path stock execution was not eligible")
	}
	for name, mutate := range map[string]func(*orderbook.OrderJournalEvent){
		"manual order":     func(ev *orderbook.OrderJournalEvent) { ev.PreviewTokenID = "" },
		"bypass preview":   func(ev *orderbook.OrderJournalEvent) { ev.BypassPreview = true },
		"order status":     func(ev *orderbook.OrderJournalEvent) { ev.ExecID = "" },
		"no order ref":     func(ev *orderbook.OrderJournalEvent) { ev.OrderRef = "" },
		"bond":             func(ev *orderbook.OrderJournalEvent) { ev.SecType = "BOND" },
		"broker ack event": func(ev *orderbook.OrderJournalEvent) { ev.Type = orderbook.OrderJournalEventBrokerAcknowledged },
	} {
		ev := base
		mutate(&ev)
		if MarkoutEligible(ev) {
			t.Fatalf("%s was eligible", name)
		}
	}
	for name, tc := range map[string]struct {
		mutate func(*orderbook.OrderJournalEvent)
		reason string
	}{
		"quantity": {func(ev *orderbook.OrderJournalEvent) { ev.ExecShares = 0 }, "fill_quantity_unknown"},
		"price":    {func(ev *orderbook.OrderJournalEvent) { ev.LastFillPrice = 0 }, "fill_price_unknown"},
		"side":     {func(ev *orderbook.OrderJournalEvent) { ev.ExecSide, ev.Action = "", "" }, "fill_side_unknown"},
		"identity": {func(ev *orderbook.OrderJournalEvent) { ev.ConID = 0 }, "contract_identity_unknown"},
	} {
		ev := base
		tc.mutate(&ev)
		for _, target := range MarkoutTargets(ev, marketcal.New(), ev.At) {
			if target.Status != rpc.SetupMarkoutMissing || target.Reason != tc.reason || target.Bid != nil {
				t.Fatalf("%s: %+v", name, target)
			}
		}
	}
}

func TestSetupMarkoutFillTimePrefersZonedBrokerTime(t *testing.T) {
	t.Parallel()
	receipt := markoutET(t, "2026-10-01 10:00").Add(2 * time.Second)
	ev := markoutFill(receipt, "ref-1", "exec-1")
	for raw, want := range map[string]string{
		"20261001 10:00:00 US/Eastern":       "broker_exec_time",
		"20261001 10:00:00 America/New_York": "broker_exec_time",
		"20261001-14:00:00":                  "broker_exec_time",
		"20261001  10:00:00":                 "journal_receipt",
		"20261001 11:00:00 America/New_York": "journal_receipt",
		"untrusted broker time":              "journal_receipt",
	} {
		ev.ExecTime = raw
		at, source := fillTime(ev)
		if source != want {
			t.Fatalf("%q source = %s, want %s", raw, source, want)
		}
		if want == "broker_exec_time" && !at.Equal(markoutET(t, "2026-10-01 10:00")) {
			t.Fatalf("%q parsed to %s", raw, at)
		}
		if want == "journal_receipt" && !at.Equal(receipt) {
			t.Fatalf("%q fell back to %s", raw, at)
		}
	}
}
