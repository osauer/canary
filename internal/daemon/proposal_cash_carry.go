// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// carriedCashRows are the served snapshot's cash-sweep and currency-leveling
// rows with their statuses, for the rebuild in front of a preparation of
// another row. Computing them asks the broker for bill lines, quotes and the
// currency ledger, which took 4 to 13 s of a preparation that needs none of
// it; the rows a preparation leaves in the book are
// the ones the last full rebuild put there.
//
// It reports false, and the rebuild computes them, when the caller is not a
// preparation, when the row is unknown or is itself a cash row, and when the
// served snapshot is not a clean one of this session and policy whose cash
// rows are younger than snapshotMaxAge, the age at which a served row may
// still be acted on, or when one of them was set aside since.
func (e *proposalEngine) carriedCashRows(preparing string, status rpc.ProtectionPolicyStatus, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalCashSweepStatus, *rpc.TradeProposalCurrencyLevelingStatus, time.Time, bool) {
	none := func() ([]rpc.TradeProposal, *rpc.TradeProposalCashSweepStatus, *rpc.TradeProposalCurrencyLevelingStatus, time.Time, bool) {
		return nil, nil, nil, time.Time{}, false
	}
	if preparing == "" {
		return none()
	}
	e.mu.Lock()
	prev := proposalrow.CloneSnapshot(e.snapshot)
	cashAsOf := e.cashAsOf[prev.AsOf.UnixNano()]
	e.mu.Unlock()
	age := now.Sub(cashAsOf)
	switch {
	case prev.Kind != rpc.TradeProposalSnapshotKind, prev.LoadedFromState, len(prev.Blockers) > 0:
		return none()
	case cashAsOf.IsZero(), age < 0, age > e.snapshotMaxAge():
		return none()
	case !sameBrokerScope(stateio.RecordScope(prev.Broker, prev.AccountID, prev.AccountMode), scope):
		return none()
	case prev.PolicyID != status.PolicyID, !policyfiles.SameEffective(prev.EffectivePolicyFingerprint, status.EffectiveFingerprint):
		return none()
	}
	var rows []rpc.TradeProposal
	found := false
	for _, p := range prev.Proposals {
		cash := cashRow(p)
		if p.Key == preparing {
			if cash {
				return none()
			}
			found = true
		}
		if cash {
			// A row set aside since the last rebuild leaves the book, and a
			// leveling bundle with it: the generators decide how.
			if e.isIgnored(scope, p.Key) {
				return none()
			}
			rows = append(rows, p)
		}
	}
	if !found {
		return none()
	}
	return rows, prev.CashSweep, prev.CurrencyLeveling, cashAsOf, true
}

// noteCashAsOf records when the cash rows of the rebuild made at rebuilt
// were computed. The record is keyed by the rebuild's own time, which is the
// snapshot's AsOf, so the age read back always belongs to the snapshot that
// is served, whichever of two concurrent rebuilds installed last.
func (e *proposalEngine) noteCashAsOf(rebuilt, cashAsOf time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cashAsOf == nil {
		e.cashAsOf = map[int64]time.Time{}
	}
	oldest := rebuilt.Add(-2 * e.snapshotMaxAge()).UnixNano()
	for at := range e.cashAsOf {
		if at < oldest {
			delete(e.cashAsOf, at)
		}
	}
	e.cashAsOf[rebuilt.UnixNano()] = cashAsOf
}

// cashRow reports a cash-sweep or currency-leveling row.
func cashRow(p rpc.TradeProposal) bool {
	return p.Bucket == rpc.TradeProposalBucketCashSweep || p.Bucket == rpc.TradeProposalBucketCurrencyLeveling
}
