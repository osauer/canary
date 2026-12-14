package daemon

import (
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

// carriedCashRows are the served snapshot's cash-sweep and currency-leveling
// rows with their statuses, for the rebuild in front of a preparation of
// another row. Computing them asks the broker for bill lines, quotes and the
// currency ledger, which took 4 to 13 s of a preparation that needs none of
// it (measured 2026-12-14); the rows a preparation leaves in the book are
// the ones the last full rebuild put there.
//
// It reports false, and the rebuild computes them, when the caller is not a
// preparation, when the row is unknown or is itself a cash row, and when the
// served snapshot is not a clean one of this session and policy whose cash
// rows are younger than snapshotMaxAge, the age at which a served row may
// still be acted on.
func (e *proposalEngine) carriedCashRows(preparing string, status rpc.ProtectionPolicyStatus, scope brokerStateScope, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalCashSweepStatus, *rpc.TradeProposalCurrencyLevelingStatus, bool) {
	if preparing == "" {
		return nil, nil, nil, false
	}
	e.mu.Lock()
	prev, cashAsOf := cloneProposalSnapshot(e.snapshot), e.cashAsOf
	e.mu.Unlock()
	age := now.Sub(cashAsOf)
	switch {
	case prev.Kind != rpc.TradeProposalSnapshotKind, prev.LoadedFromState, len(prev.Blockers) > 0:
		return nil, nil, nil, false
	case cashAsOf.IsZero(), prev.AsOf.Before(cashAsOf), age < 0, age > e.snapshotMaxAge():
		return nil, nil, nil, false
	case !sameBrokerScope(recordScope(prev.Broker, prev.AccountID, prev.AccountMode), scope):
		return nil, nil, nil, false
	case prev.PolicyID != status.PolicyID, !sameEffectivePolicy(prev.EffectivePolicyFingerprint, status.EffectiveFingerprint):
		return nil, nil, nil, false
	}
	var rows []rpc.TradeProposal
	found := false
	for _, p := range prev.Proposals {
		cash := cashRow(p)
		if p.Key == preparing {
			if cash {
				return nil, nil, nil, false
			}
			found = true
		}
		if cash {
			rows = append(rows, p)
		}
	}
	if !found {
		return nil, nil, nil, false
	}
	return rows, prev.CashSweep, prev.CurrencyLeveling, true
}

// cashRow reports a cash-sweep or currency-leveling row.
func cashRow(p rpc.TradeProposal) bool {
	return p.Bucket == rpc.TradeProposalBucketCashSweep || p.Bucket == rpc.TradeProposalBucketCurrencyLeveling
}
