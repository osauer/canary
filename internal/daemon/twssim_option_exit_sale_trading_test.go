// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// optionExitDesk is a simulated desk on book, both sessions open, whose policy
// has the option exits on with their standing purposes, and pre-authorises the
// named buckets.
func optionExitDesk(t *testing.T, book *twssim.Book, preAuthorised ...string) *simDesk {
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
		if len(preAuthorised) > 0 {
			const commented = "# pre_authorised = []"
			if !strings.Contains(head, commented) {
				t.Fatal("the protection policy has no pre_authorised line")
			}
			head = strings.Replace(head, commented, `pre_authorised = ["`+strings.Join(preAuthorised, `", "`)+`"]`, 1)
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
	row := d.exitRow(conID, bucket)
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

// armProtection records the standing authority a device confirmation leaves, so
// the daemon may send what the policy pre-authorises.
func (d *simDesk) armProtection() {
	d.t.Helper()
	ctx := d.t.Context()
	head, err := d.srv.coreStore.AuthorityHead(ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	current, err := d.srv.readDeskAuthority(ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	now := time.Now().UTC()
	scope := d.srv.currentBrokerStateScope()
	hash := sha256.Sum256([]byte("synthetic-controller"))
	terms := rpc.DeskAuthorityTerms{AuthorityEpoch: head.AuthorityEpoch, Version: 1, Kind: "desk_automatic_authority", ID: "synthetic-standing",
		AccountID: scope.Account, AccountMode: scope.Mode, MaximumScope: "protect", ControllerHash: hex.EncodeToString(hash[:]), Generation: current.Generation,
		ConfirmBefore: now.Add(10 * time.Minute), Pricing: "fixed-midpoint", Algorithm: "Adaptive", TIF: "DAY", Protection: "existing-policy",
		Capacity: "existing-policy-reuse-confirmed-funds", Selection: "desk-deterministic-controller"}
	if _, err := d.srv.saveDeskAuthority(ctx, current.Generation, deskAuthorityRecord{Terms: &terms, Scope: "protect", ConfirmedAt: now}, "test-confirmed"); err != nil {
		d.t.Fatal(err)
	}
}

// exitRow is the ready exit row of the contract, once a refresh serves it.
func (d *simDesk) exitRow(conID int, bucket string) rpc.TradeProposal {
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
	return row
}

// automaticRecords are the scheduler's records of the row, any revision.
func (d *simDesk) automaticRecords(key string) (out []automaticSubmissionRecord) {
	for _, rec := range d.srv.engines.tradeProposals.automatic.list() {
		if rec.Key == key {
			out = append(out, rec)
		}
	}
	return out
}

// A pre-authorised loss exit goes by itself: nothing inside its veto window,
// then the one whole-line limit, and no second one in later passes.
func TestSimulatedTWSPreAuthorisedOptionLossExitGoesOnce(t *testing.T) {
	book, call := singleCallBook(t, 3, 55, 2000)
	d := optionExitDesk(t, book, rpc.PreAuthorisedBucketOptionLossExit)
	d.armProtection()
	e := d.srv.engines.tradeProposals
	row := d.exitRow(call, rpc.TradeProposalBucketOptionLossExit)
	e.runAutomaticCycle(t.Context())
	if recs := d.automaticRecords(row.Key); len(recs) == 0 || len(d.realPlaces()) != 0 {
		t.Fatalf("inside the veto window: %d records, %d orders", len(recs), len(d.realPlaces()))
	}
	d.waitFor("the automatic sale", 60*time.Second, func() bool {
		d.exitRow(call, rpc.TradeProposalBucketOptionLossExit)
		e.runAutomaticCycle(t.Context())
		// The notice went out and its window has passed.
		if err := e.automatic.update(t.Context(), func(records map[string]*automaticSubmissionRecord) (events []automaticSubmissionEvent) {
			for _, r := range records {
				if r.Key == row.Key && r.pending() {
					now := time.Now().UTC()
					r.CreatedAt, r.NoticedAt, r.SubmitAt = now.Add(-31*time.Minute), now.Add(-31*time.Minute), now.Add(-time.Second)
					events = append(events, automaticSubmissionEvent{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, SubmitAt: r.SubmitAt})
				}
			}
			return events
		}); err != nil {
			t.Fatal(err)
		}
		e.runAutomaticCycle(t.Context())
		if len(d.realPlaces()) > 0 {
			return true
		}
		for _, rec := range d.automaticRecords(row.Key) {
			if rec.State == rpc.TradeProposalAutomaticFailed {
				t.Fatalf("the automatic sale failed: %+v", rec)
			}
		}
		return false
	})
	for range 2 {
		e.runAutomaticCycle(t.Context())
	}
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].ConID != call || sent[0].Action != rpc.OrderActionSell || sent[0].Quantity != 1 || sent[0].OrderType != rpc.OrderTypeLMT || sent[0].TIF != rpc.OrderTIFDay {
		t.Fatalf("the automatic sale on the wire: %+v", sent)
	}
}

// The same pre-authorisation never sells an index put, although the book
// measures it as directional and offers its loss exit for approval.
func TestSimulatedTWSPreAuthorisedLossExitLeavesTheIndexPut(t *testing.T) {
	book := twssim.IndexProtectedBook(simNow(t))
	const put = 910603
	book.SetPosition(900001, 10, 48)
	book.SetPosition(put, 1, 2500)
	d := optionExitDesk(t, book, rpc.PreAuthorisedBucketOptionLossExit)
	d.armProtection()
	row := d.exitRow(put, rpc.TradeProposalBucketOptionLossExit)
	e := d.srv.engines.tradeProposals
	if policy, ok := e.automaticPolicy(); !ok || !policy.PreAuthorises(rpc.PreAuthorisedBucketOptionLossExit) {
		t.Fatal("the loss exit is not pre-authorised, so nothing is proven")
	}
	for range 3 {
		e.runAutomaticCycle(t.Context())
	}
	if recs := d.automaticRecords(row.Key); len(recs) != 0 || len(d.realPlaces()) != 0 {
		t.Fatalf("an index put got %d automatic records and %d orders", len(recs), len(d.realPlaces()))
	}
}
