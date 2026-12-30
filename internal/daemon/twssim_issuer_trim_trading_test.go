// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A stock past rule 1's act level is trimmed on a person's confirmation only.
// Desk's controller sends the served row under a standing mandate that is
// fully armed: Canary refuses it and no order reaches the broker. A person
// then sends the same row, and the broker gets that one sale.
func TestSimulatedTWSRule1TrimNeedsAPerson(t *testing.T) {
	setSessions(t, true)
	book := twssim.Default()
	book.SetPosition(planSYNA, 3000, 48)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	row := d.exitRow(planSYNA, rpc.TradeProposalBucketRiskReduction)
	if row.Action != rpc.OrderActionSell || row.Issuer == "" {
		t.Fatalf("rule 1's trim: %+v", row)
	}
	scope, err := d.srv.deskExecutionScope()
	if err != nil {
		t.Fatal(err)
	}
	auth := installDeskMandate(t, d.srv, scope, "full", true)
	res, rerr := dispatchJSON[rpc.DeskExecutionSubmitResult](t, d.srv, rpc.MethodDeskExecutionSubmit, rpc.DeskExecutionSubmitParams{Automatic: &auth, Items: []rpc.DeskExecutionItem{
		{RequestID: "desk-trim", EpisodeID: "trim:" + row.Key, Intent: rpc.DeskExecutionIntent{Class: rpc.DeskClassReduce, Proposal: &rpc.DeskExecutionProposal{Key: row.Key, Revision: row.Revision}}}}})
	if rerr != nil || len(res.Receipts) != 1 {
		t.Fatalf("Desk's request: %+v %+v", res, rerr)
	}
	r := res.Receipts[0]
	t.Logf("%s: %s", r.Outcome, r.Message)
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("Desk's automatic path sent %d orders: %+v", n, d.realPlaces())
	}
	if r.Outcome != rpc.DeskOutcomeRefused || r.Blockers[0].Code != rpc.DeskBlockerOwnerReview || !strings.Contains(r.Message, "needs your confirmation") {
		t.Fatalf("the receipt: %+v", r)
	}

	row = d.exitRow(planSYNA, rpc.TradeProposalBucketRiskReduction)
	prepared := d.levelingPrepare(row)
	if !prepared.Accepted || prepared.PreparedRef == "" {
		t.Fatalf("prepare: %+v", prepared.Blockers)
	}
	person := d.levelingSubmit(row, prepared.PreparedRef)
	if !person.Accepted {
		t.Fatalf("submit %q %+v", person.Message, person.Blockers)
	}
	// One connection carries every order, so once the person's is read, one
	// that Desk's request had sent would have been read before it.
	d.settleOnTheWire(person.OrderRef)
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].OrderRef != person.OrderRef || sent[0].ConID != planSYNA || sent[0].Action != rpc.OrderActionSell || sent[0].Quantity != float64(row.Quantity) {
		t.Fatalf("the trim on the wire: %+v", sent)
	}
}
