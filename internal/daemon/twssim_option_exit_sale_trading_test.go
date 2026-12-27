// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// optionExitDesk is a simulated desk on book, both sessions open, whose policy
// has the option exits on with their standing purposes.
func optionExitDesk(t *testing.T, book *twssim.Book) *simDesk {
	t.Helper()
	setSessions(t, true)
	return startSimDeskPolicies(t, twssim.Options{Book: book}, true, func(dir string) {
		path := filepath.Join(dir, "protection-policy.toml")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		const section = "[buckets.trailing_stop.options]"
		head, options, ok := strings.Cut(string(raw), section)
		if !ok {
			t.Fatal("the protection policy has no option exits")
		}
		for from, to := range map[string]string{
			"\nenabled = false":                      "\nenabled = true",
			"default_long_calls_directional = false": "default_long_calls_directional = true",
			"default_index_puts_protection = false":  "default_index_puts_protection = true",
			"# limit_offset_abs = ":                  "limit_offset_abs = ",
		} {
			options = strings.Replace(options, from, to, 1)
		}
		if err := os.WriteFile(path, []byte(head+section+options), 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

// sellExit takes the ready exit row of the contract in bucket through the
// owner's approval, and requires on the wire the one whole-line DAY sale of
// orderType the row names.
func (d *simDesk) sellExit(conID int, bucket, orderType string, qty float64) {
	d.t.Helper()
	var row rpc.TradeProposal
	d.waitFor("a ready "+bucket+" row", 30*time.Second, func() bool {
		snap, rerr := dispatchJSON[rpc.TradeProposalSnapshot](d.t, d.srv, rpc.MethodTradeProposalsRefresh, rpc.TradeProposalRefreshParams{})
		if rerr != nil {
			d.t.Fatalf("proposals: %+v", rerr)
		}
		for _, p := range snap.Proposals {
			if p.Contract.ConID == conID && p.Bucket == bucket && len(p.Blockers) == 0 {
				row = p
				return true
			}
		}
		return false
	})
	if row.OptionExit == nil || row.OptionExit.Readiness != "ready" {
		d.t.Fatalf("exit row %+v", row.OptionExit)
	}
	prepared := d.levelingPrepare(row)
	if !prepared.Accepted || prepared.PreparedRef == "" {
		d.t.Fatalf("prepare: %+v", prepared.Blockers)
	}
	if n := len(d.realPlaces()); n != 0 {
		d.t.Fatalf("the preparation sent %d orders", n)
	}
	res := d.levelingSubmit(row, prepared.PreparedRef)
	if !res.Accepted || res.Place == nil {
		d.t.Fatalf("submit %q %+v", res.Message, res.Blockers)
	}
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].ConID != conID || sent[0].Action != rpc.OrderActionSell || sent[0].Quantity != qty ||
		sent[0].OrderType != orderType || sent[0].TIF != rpc.OrderTIFDay || sent[0].OutsideRTH {
		d.t.Fatalf("the exit on the wire: %+v", sent)
	}
}

// singleCallBook is the option book with its options sold and one SYNA call
// held at avgCost, beside the SYNA stock.
func singleCallBook(t *testing.T, expiry int, strike, avgCost float64) (*twssim.Book, int) {
	t.Helper()
	book := simOptionsBook(t)
	expiries := twssim.OptionExpiries(simNow(t))
	for _, held := range []struct {
		under, expiry int
		strike        float64
		right         string
	}{{900001, 3, 55, "C"}, {900001, 2, 60, "C"}, {900001, 2, 45, "P"}, {900002, 3, 120, "P"}, {900002, 3, 110, "P"}} {
		id, ok := book.OptionConIDFor(held.under, expiries[held.expiry], held.strike, held.right)
		if !ok {
			t.Fatalf("the option book no longer lists %+v", held)
		}
		book.SetPosition(id, 0, 0)
	}
	call, ok := book.OptionConIDFor(900001, expiries[expiry], strike, "C")
	if !ok {
		t.Fatalf("no SYNA %v call listed", strike)
	}
	book.SetPosition(call, 1, avgCost)
	return book, call
}

// An in-the-money call days from expiry, beside a stock: the expiry close needs
// the underlying's price from the book's measurement, and sells the line.
func TestSimulatedTWSOptionExpiryCloseWithAStockHeld(t *testing.T) {
	book, call := singleCallBook(t, 0, 40, 900)
	optionExitDesk(t, book).sellExit(call, rpc.TradeProposalBucketOptionExpiryClose, rpc.OrderTypeLMT, 1)
}

// A call at a loss past the Rulebook's line is sold on the owner's approval.
func TestSimulatedTWSOptionLossExit(t *testing.T) {
	book, call := singleCallBook(t, 3, 55, 2000)
	optionExitDesk(t, book).sellExit(call, rpc.TradeProposalBucketOptionLossExit, rpc.OrderTypeLMT, 1)
}

// A call well past its arming gain gets its trail on the owner's approval.
func TestSimulatedTWSOptionProfitTrail(t *testing.T) {
	book, call := singleCallBook(t, 3, 50, 150)
	optionExitDesk(t, book).sellExit(call, rpc.TradeProposalBucketTrailingStop, rpc.OrderTypeTRAILLIMIT, 1)
}

// An index put far larger than the stock it could cover, at a loss past the
// Rulebook's line. The whole book measures it as directional, which outranks
// the standing protection purpose, so its loss exit is offered. The preview and
// the send each measure the book again.
func TestSimulatedTWSDirectionalIndexPutExitWithAStockHeld(t *testing.T) {
	book := twssim.IndexProtectedBook(simNow(t))
	const put = 910603
	book.SetPosition(900001, 10, 48)
	book.SetPosition(put, 1, 2500)
	optionExitDesk(t, book).sellExit(put, rpc.TradeProposalBucketOptionLossExit, rpc.OrderTypeLMT, 1)
}
