// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// attachFlexCashProjections makes optional historical settlement evidence
// useful without converting missing activity into cash authority. This adapter
// deliberately has no complete-coverage witness: no estimate enters Ledger.
func (e *proposalEngine) attachFlexCashProjections(ctx context.Context, bucket *policyfiles.CashSweep, acct *rpc.AccountResult, scope stateio.BrokerScope, in *cashplan.Input) {
	if e == nil || e.server == nil || in == nil || in.LedgerReason != "" || ctx.Err() != nil {
		return
	}
	needed := false
	for _, row := range in.Ledger {
		needed = needed || row.Settled == nil
	}
	if !needed {
		return
	}
	s := e.server
	connector := s.gatewayConnector()
	if connector == nil {
		return
	}
	session, ok := connector.CaptureSession()
	if !ok || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return
	}
	baseline, baselineErr := s.flexSettledCashBaseline(scope, s.nowUTC())
	known := cashplan.Settlement{Reason: "local purchase and fee evidence is unavailable"}
	var fillCutoff time.Time
	if baselineErr == nil {
		views, events, err := s.loadOrderViews()
		if err == nil {
			if cutoff, err := cashplan.FillCutoff(views, events, scope, s.nowUTC()); err == nil {
				fillCutoff = cutoff
				known = cashplan.SettlementFrom(views, events, scope, baseline.ActivityFrom)
			}
		}
	}
	// Recheck the actual captured broker session after all disk/journal work.
	// A same-account reconnection still invalidates the original current cash.
	if ctx.Err() != nil || s.gatewayConnector() != connector || !connector.SessionCurrent(session) || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		in.LedgerReason = "broker session changed while reading Flex cash evidence"
		in.FlexProjections = nil
		return
	}
	now := s.nowUTC()
	if acct == nil || acct.Authority == nil || acct.Authority.Scope != accountDataScope(scope) || acct.Authority.AsOf.IsZero() || acct.Authority.AsOf.After(now) || now.Sub(acct.Authority.AsOf) >= accountSnapshotFreshFor {
		in.LedgerReason = "current-account cash expired while reading Flex evidence; wait for a fresh broker observation"
		return
	}
	if baselineErr == nil && known.Known {
		cutoff, err := s.cashLedgerFillCutoff(scope)
		if err != nil || !cutoff.Equal(fillCutoff) {
			known = cashplan.Settlement{Reason: "local fills changed while reading Flex evidence"}
		}
	}
	_, currentLedger, ledgerReason := cashplan.LedgerAt(acct, now)
	if ledgerReason != "" {
		in.LedgerReason = ledgerReason
		return
	}
	in.FlexProjections = map[string]*rpc.CashSweepSettlementProjection{}
	for ccy, row := range currentLedger {
		if row.Settled != nil {
			continue
		}
		in.FlexProjections[ccy] = cashplan.FlexProjection(baseline, baselineErr, scope, ccy, row, known, in.Commitments, cashSweepKeepOrZero(bucket, ccy))
	}
}

// cashSweepKeepOrZero is ccy's written keep_cash, 0 while none is written
// (the currency then holds at needs_your_number).
func cashSweepKeepOrZero(bucket *policyfiles.CashSweep, ccy string) float64 {
	keep, _ := bucket.KeepCashFor(ccy)
	return keep
}
