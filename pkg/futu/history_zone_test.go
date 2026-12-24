// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package futu_test

import (
	"bytes"
	"fmt"
	"maps"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/osauer/canary/v5/pkg/futu"
	"github.com/osauer/canary/v5/pkg/futu/futusim"
	trdcommon "github.com/osauer/canary/v5/pkg/futu/internal/pb/trd_common"
	trdgethistoryorderfilllist "github.com/osauer/canary/v5/pkg/futu/internal/pb/trd_gethistoryorderfilllist"
	trdgethistoryorderlist "github.com/osauer/canary/v5/pkg/futu/internal/pb/trd_gethistoryorderlist"
)

// An instant is the same instant in any zone: a two-minute window around a
// Hong Kong and a US order finds both, however the caller's times are zoned.
func TestHistoryWindowIsAnInstantInEveryMarket(t *testing.T) {
	srv := futusim.Start(t, futusim.Options{})
	c := clocked(t, srv, simAccount)
	waitReady(t, c)
	clock := srv.Book().Clock
	// Both markets fill a market order in their own session only.
	for _, step := range []struct {
		code string
		at   time.Time
	}{
		{"HK.00700", time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)},
		{"US.AAPL", time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)},
	} {
		clock.Advance(step.at.Sub(clock.Now()))
		order, fills, err := srv.Book().PlaceOrder(simAccount, step.code, futusim.Buy, 100, nil)
		if err != nil || len(fills) != 1 {
			t.Fatalf("%s: fills %+v %v", step.code, fills, err)
		}
		for _, name := range []string{"UTC", "America/New_York", "Asia/Hong_Kong"} {
			loc, err := time.LoadLocation(name)
			if err != nil {
				t.Fatal(err)
			}
			clock.Advance(31 * time.Second) // past the pacing window
			from, to := step.at.Add(-time.Minute).In(loc), step.at.Add(time.Minute).In(loc)
			orders, err := c.HistoryOrders(bg, from, to)
			if err != nil || len(orders) != 1 || orders[0].ID != order.ID {
				t.Fatalf("%s asked in %s: orders %+v %v", step.code, name, orders, err)
			}
			filled, err := c.HistoryFills(bg, from, to)
			if err != nil || len(filled) != 1 || filled[0].OrderID != order.ID {
				t.Fatalf("%s asked in %s: fills %+v %v", step.code, name, filled, err)
			}
			if early, err := c.HistoryOrders(bg, from.Add(-time.Hour), to.Add(-time.Hour)); err != nil || len(early) != 0 {
				t.Fatalf("%s asked in %s: orders an hour early %+v %v", step.code, name, early, err)
			}
		}
	}
}

// Each market is sent the window as its own clock reads it, daylight saving
// included; a zero bound is sent empty.
func TestHistoryWindowOnTheWire(t *testing.T) {
	record := &futusim.Recorder{}
	srv := futusim.Start(t, futusim.Options{Record: record})
	c := clocked(t, srv, simAccount)
	waitReady(t, c)
	from := time.Date(2026, 10, 30, 13, 30, 0, 0, time.UTC) // New York is on daylight time
	to := time.Date(2026, 11, 5, 14, 30, 0, 0, time.UTC)    // and here is not
	if _, err := c.HistoryOrders(bg, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HistoryFills(bg, from, time.Time{}); err != nil {
		t.Fatal(err)
	}
	orders, fills := map[string]string{}, map[string]string{}
	window := func(filter *trdcommon.TrdFilterConditions) string {
		return fmt.Sprintf("%s to %s", filter.GetBeginTime(), filter.GetEndTime())
	}
	for _, step := range record.Steps() {
		if step.Direction != futusim.DirectionIn {
			continue
		}
		frame, err := futu.ReadFrame(bytes.NewReader(step.Raw))
		if err != nil {
			t.Fatal(err)
		}
		switch frame.ProtoID {
		case futu.ProtoTrdGetHistoryOrderList:
			var req trdgethistoryorderlist.Request
			if err := proto.Unmarshal(frame.Body, &req); err != nil {
				t.Fatal(err)
			}
			orders[trdcommon.TrdMarket(req.GetC2S().GetHeader().GetTrdMarket()).String()] = window(req.GetC2S().GetFilterConditions())
		case futu.ProtoTrdGetHistoryFillList:
			var req trdgethistoryorderfilllist.Request
			if err := proto.Unmarshal(frame.Body, &req); err != nil {
				t.Fatal(err)
			}
			fills[trdcommon.TrdMarket(req.GetC2S().GetHeader().GetTrdMarket()).String()] = window(req.GetC2S().GetFilterConditions())
		}
	}
	wantOrders := map[string]string{
		"TrdMarket_HK": "2026-10-30 21:30:00 to 2026-11-05 22:30:00",
		"TrdMarket_US": "2026-10-30 09:30:00 to 2026-11-05 09:30:00",
		"TrdMarket_SG": "2026-10-30 21:30:00 to 2026-11-05 22:30:00",
	}
	wantFills := map[string]string{
		"TrdMarket_HK": "2026-10-30 21:30:00 to ",
		"TrdMarket_US": "2026-10-30 09:30:00 to ",
		"TrdMarket_SG": "2026-10-30 21:30:00 to ",
	}
	if !maps.Equal(orders, wantOrders) {
		t.Fatalf("order windows %v, want %v", orders, wantOrders)
	}
	if !maps.Equal(fills, wantFills) {
		t.Fatalf("fill windows %v, want %v", fills, wantFills)
	}
}
