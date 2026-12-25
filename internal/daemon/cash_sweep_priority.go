// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"slices"

	"github.com/osauer/canary/v5/internal/rpc"
)

// prioritizeCashSweepRecords reuses only existing sweep slots. Other buckets
// keep their positions and execution eligibility.
func prioritizeCashSweepRecords(records []automaticSubmissionRecord, proposals []rpc.TradeProposal) {
	ranks := map[string]int{}
	for _, p := range proposals {
		if p.CashSweep != nil && p.CashSweep.PriorityRank > 0 {
			ranks[automaticRecordKey(p.Key, p.Revision)] = p.CashSweep.PriorityRank
		}
	}
	var slots []int
	var sweeps []automaticSubmissionRecord
	for i, rec := range records {
		if rec.Bucket == rpc.TradeProposalBucketCashSweep && ranks[automaticRecordKey(rec.Key, rec.Revision)] > 0 {
			slots, sweeps = append(slots, i), append(sweeps, rec)
		}
	}
	slices.SortStableFunc(sweeps, func(a, b automaticSubmissionRecord) int {
		return cmp.Compare(ranks[automaticRecordKey(a.Key, a.Revision)], ranks[automaticRecordKey(b.Key, b.Revision)])
	})
	for i, slot := range slots {
		records[slot] = sweeps[i]
	}
}
