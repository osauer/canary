// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setupmarkouts

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
)

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load location %q: %v", name, err)
	}
	return loc
}

func markoutET(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", value, mustLocation(t, "America/New_York"))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func markoutFill(at time.Time, orderRef, execID string) orderbook.OrderJournalEvent {
	return orderbook.OrderJournalEvent{
		Version: 1, At: at, Type: orderbook.OrderJournalEventStatusUpdated, Status: "Execution",
		OrderRef: orderRef, PreviewTokenID: "tok-" + orderRef, ReservedOrderID: 41, ClientID: 15, PermID: 7001,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: "paper",
		Symbol: "SYNX", SecType: "STK", ConID: 9001, Exchange: "SMART", Currency: "USD",
		Action: "BUY", Quantity: 100, Filled: 100, ExecID: execID, ExecShares: 100, ExecSide: "BOT", LastFillPrice: 10,
		ExecTime: at.UTC().Format("20060102-15:04:05"),
	}
}
