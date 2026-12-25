// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"strconv"
	"testing"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const hedgeTrimFoldConID = 9951

// hedgeTrimFoldRow is a synthetic unblocked sale of qty of one hedge-listed
// put, held 10 strong, for the named bucket. The risk-reduction row names no
// issuer, so it is rule 12's trim.
func hedgeTrimFoldRow(bucket string, qty int, orderType string) rpc.TradeProposal {
	hedge := risk.DefaultRulebookPolicy().HedgeSymbols[0]
	return rpc.TradeProposal{
		Key: bucket + ":synthetic-put", Revision: "r1", State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: hedge, SecType: "OPT",
		Action: rpc.OrderActionSell, Quantity: qty, MaxQuantity: 10, PositionQuantity: 10, PositionEffect: rpc.OrderPositionEffectReduce, OrderType: orderType,
		Contract: rpc.ContractParams{ConID: hedgeTrimFoldConID, Symbol: hedge, SecType: "OPT", Right: "P", Expiry: "20270115", Strike: 400, Multiplier: 100},
		Reason:   bucket + " reason",
	}
}

// sameContractRow is a synthetic unblocked row selling qty of one contract.
func sameContractRow(bucket string, conID, qty int, orderType string) rpc.TradeProposal {
	return rpc.TradeProposal{
		Key: bucket + ":" + strconv.Itoa(conID), State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: "SYNX", SecType: "OPT",
		Action: rpc.OrderActionSell, Quantity: qty, MaxQuantity: 10, PositionQuantity: 10, PositionEffect: rpc.OrderPositionEffectReduce, OrderType: orderType,
		Contract: rpc.ContractParams{ConID: conID, Symbol: "SYNX", SecType: "OPT"}, Reason: bucket + " reason",
	}
}

// approvableFor lists the rows for conID that a human could approve or
// Canary could place: generated, unblocked, not shadow.
func approvableFor(rows []rpc.TradeProposal, conID int) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	for _, p := range rows {
		if p.Contract.ConID == conID && p.State == rpc.TradeProposalStateGenerated && len(p.Blockers) == 0 && !p.Shadow {
			out = append(out, p)
		}
	}
	return out
}

func rowsByBucket(t *testing.T, rows []rpc.TradeProposal, buckets ...string) map[string]rpc.TradeProposal {
	t.Helper()
	out := map[string]rpc.TradeProposal{}
	for _, p := range rows {
		out[p.Bucket] = p
	}
	for _, b := range buckets {
		if _, ok := out[b]; !ok {
			t.Fatalf("no %s row in %+v", b, rows)
		}
	}
	return out
}

func hasTradingBlocker(blockers []rpc.TradingBlocker, code string) bool {
	for _, blocker := range blockers {
		if blocker.Code == code {
			return true
		}
	}
	return false
}

// mergeSameContractProposals merges with no drawdown latch.
func mergeSameContractProposals(proposals []rpc.TradeProposal, channel func(rpc.TradeProposal) Channel) {
	MergeSameContract(proposals, channel, false)
}
