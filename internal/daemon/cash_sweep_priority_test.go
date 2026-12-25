// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/rpc"
)

func observedSweepFundingInput(cash map[string]float64) cashplan.Input {
	in := cashSweepTestInput(cash)
	for ccy, row := range in.Ledger {
		row.Settled = new(row.TradeDate)
		in.Ledger[ccy] = row
	}
	return in
}

func TestCashSweepAutomaticPriorityLeavesOtherBucketsAndGatesInPlace(t *testing.T) {
	records := []automaticSubmissionRecord{{Key: "eur", Revision: "r", Bucket: rpc.TradeProposalBucketCashSweep}, {Key: "stop", Revision: "r", Bucket: "trailing_stop"}, {Key: "usd", Revision: "r", Bucket: rpc.TradeProposalBucketCashSweep}}
	proposals := []rpc.TradeProposal{{Key: "eur", Revision: "r", CashSweep: &rpc.TradeProposalCashSweep{PriorityRank: 2}}, {Key: "usd", Revision: "r", CashSweep: &rpc.TradeProposalCashSweep{PriorityRank: 1}}}
	prioritizeCashSweepRecords(records, proposals)
	if records[0].Key != "usd" || records[1].Key != "stop" || records[2].Key != "eur" {
		t.Fatal(records)
	}
	if records[0].State != "" || records[0].due(time.Now(), true) {
		t.Fatal("priority invented authority")
	}
}
