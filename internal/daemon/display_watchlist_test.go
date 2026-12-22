// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	ibkr "github.com/osauer/canary/v4/pkg/ibkr"
)

// Watched names stream beside the holdings: each once, after every held name
// and benchmark so a full book keeps its lines, and never a second line for a
// name the book already streams.
func TestDisplayUniverseStreamsWatchedNamesAfterTheBook(t *testing.T) {
	now := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	watch := func(symbol string, conID int) rpc.WatchlistContract {
		return rpc.WatchlistContract{Symbol: symbol, ConID: conID, SecType: "STK", Currency: "USD", Exchange: "SMART"}
	}
	snapshot := ibkr.DisplaySnapshot{Positions: []*ibkr.RawPosition{
		{Account: "U_SYNTHETIC", Position: 1, Contract: ibkr.Contract{ConID: 11, Symbol: "SYNHELD", LocalSymbol: "SYNHELD", SecType: "STK", Currency: "USD"}},
		{Account: "U_SYNTHETIC", Position: 1, Contract: ibkr.Contract{ConID: 12, Symbol: "SYNOPT", SecType: "OPT", Currency: "USD", Expiry: "20270115", Strike: 10, Right: "C"}},
	}}
	snapshot.Health.Account = "U_SYNTHETIC"
	s := &Server{}
	book, _ := s.displayUniverse(snapshot, now, nil)
	items, truncated := s.displayUniverse(snapshot, now, []rpc.WatchlistContract{watch("SYNW", 0), watch("SYNHELD", 0), watch("SYNOPT", 0), watch("SYNX", 13)})
	if truncated || len(items) != len(book)+2 {
		t.Fatalf("%d instruments (truncated %t), want the book's %d and two watched", len(items), truncated, len(book))
	}
	for i, want := range []struct {
		symbol string
		conID  int
	}{{"SYNW", 0}, {"SYNX", 13}} {
		got := items[len(book)+i]
		if got.kind != "watched" || got.key != want.symbol || got.contract.ConID != want.conID || got.contract.Exchange != "SMART" || got.contract.Currency != "USD" {
			t.Fatalf("watched instrument %d = %+v, want %s", i, got, want.symbol)
		}
	}

	for i := range displayLimit {
		snapshot.Positions = append(snapshot.Positions, &ibkr.RawPosition{Account: "U_SYNTHETIC", Position: 1, Contract: ibkr.Contract{ConID: 1000 + i, Symbol: fmt.Sprintf("SYN%03d", i), SecType: "STK", Currency: "USD"}})
	}
	items, truncated = s.displayUniverse(snapshot, now, []rpc.WatchlistContract{watch("SYNW", 0)})
	if !truncated || len(items) != displayLimit {
		t.Fatalf("%d instruments (truncated %t) at the limit", len(items), truncated)
	}
	for _, item := range items {
		if item.kind == "watched" {
			t.Fatal("a watched name took a line from a full book")
		}
	}
}

// A saved edit wakes every running stream at once, without a price tick; the
// list's own reads and other mutations do not.
func TestWatchlistEditWakesDisplayStreams(t *testing.T) {
	s := &Server{}
	run := &displayRun{watchlist: make(chan struct{}, 1)}
	s.display.displayRuns = map[*displayRun]struct{}{run: {}}
	woken := func() bool {
		select {
		case <-run.watchlist:
			return true
		default:
			return false
		}
	}
	for _, method := range []string{rpc.MethodWatchlistReplace, rpc.MethodWatchlistAdd, rpc.MethodWatchlistRemove} {
		s.noteMethodRevision(method)
		s.noteMethodRevision(method) // a second edit before the stream reads the first never blocks
		if !woken() {
			t.Fatalf("%s left the display stream asleep", method)
		}
	}
	for _, method := range []string{rpc.MethodWatchlistList, rpc.MethodSettingsUpdate} {
		s.noteMethodRevision(method)
		if woken() {
			t.Fatalf("%s woke the display stream", method)
		}
	}
}
