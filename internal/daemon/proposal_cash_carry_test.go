// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A preparation of a trading row keeps the last rebuild's cash rows; every
// other caller, a cash row's own preparation, and a served book that is not
// a fresh clean one of this session and policy all compute them.
func TestCarriedCashRowsOnlyForAnotherRowsPreparation(t *testing.T) {
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	status := rpc.ProtectionPolicyStatus{PolicyID: "protection", EffectiveFingerprint: rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: "sha256:policy"}}
	served := func() rpc.TradeProposalSnapshot {
		return rpc.TradeProposalSnapshot{
			Kind: rpc.TradeProposalSnapshotKind, AsOf: now.Add(-20 * time.Second), AccountID: scope.Account, AccountMode: scope.Mode,
			PolicyID: status.PolicyID, EffectivePolicyFingerprint: status.EffectiveFingerprint,
			Proposals: []rpc.TradeProposal{
				{Key: "stop", Bucket: rpc.TradeProposalBucketTrailingStop},
				{Key: "bill", Bucket: rpc.TradeProposalBucketCashSweep},
				{Key: "fx", Bucket: rpc.TradeProposalBucketCurrencyLeveling},
			},
			CashSweep:        &rpc.TradeProposalCashSweepStatus{Rows: 1},
			CurrencyLeveling: &rpc.TradeProposalCurrencyLevelingStatus{Rows: 1},
		}
	}
	engine := func(edit func(*proposalEngine)) *proposalEngine {
		e := &proposalEngine{cadence: 30 * time.Second, now: func() time.Time { return now }, snapshot: served()}
		e.noteCashAsOf(e.snapshot.AsOf, now.Add(-45*time.Second))
		if edit != nil {
			edit(e)
		}
		return e
	}

	rows, sweep, leveling, cashAsOf, ok := engine(nil).carriedCashRows("stop", status, scope, now)
	if !ok || !cashAsOf.Equal(now.Add(-45*time.Second)) || len(rows) != 2 || rows[0].Key != "bill" || rows[1].Key != "fx" || sweep == nil || sweep.Rows != 1 || leveling == nil || leveling.Rows != 1 {
		t.Fatalf("a stop's preparation carried %+v %+v %+v ok=%v, want the bill and conversion rows with their statuses", rows, sweep, leveling, ok)
	}

	otherPolicy := status
	otherPolicy.EffectiveFingerprint = rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: "sha256:edited"}
	for name, tc := range map[string]struct {
		key    string
		status rpc.ProtectionPolicyStatus
		scope  stateio.BrokerScope
		edit   func(*proposalEngine)
	}{
		"not a preparation":        {key: ""},
		"the bill's own":           {key: "bill"},
		"the conversion's own":     {key: "fx"},
		"a row the book lacks":     {key: "gone"},
		"another account":          {key: "stop", scope: stateio.BrokerScope{Account: "DU7654321", Mode: "paper"}},
		"another mode":             {key: "stop", scope: stateio.BrokerScope{Account: scope.Account, Mode: "live"}},
		"an edited policy":         {key: "stop", status: otherPolicy},
		"cash rows past their age": {key: "stop", edit: func(e *proposalEngine) { e.noteCashAsOf(e.snapshot.AsOf, now.Add(-61*time.Second)) }},
		"cash rows never computed": {key: "stop", edit: func(e *proposalEngine) { e.cashAsOf = nil }},
		"another rebuild's record": {key: "stop", edit: func(e *proposalEngine) {
			e.cashAsOf = nil
			e.noteCashAsOf(now.Add(-5*time.Second), now.Add(-5*time.Second))
		}},
		"a bill set aside since":    {key: "stop", edit: func(e *proposalEngine) { e.ignored = map[string]struct{}{proposallog.IgnoreKey(scope, "bill"): {}} }},
		"a book loaded from disk":   {key: "stop", edit: func(e *proposalEngine) { e.snapshot.LoadedFromState = true }},
		"a book kept after failure": {key: "stop", edit: func(e *proposalEngine) { e.snapshot.Blockers = []rpc.TradingBlocker{{Code: "account_unavailable"}} }},
		"no book":                   {key: "stop", edit: func(e *proposalEngine) { e.snapshot = rpc.TradeProposalSnapshot{} }},
	} {
		st, sc := tc.status, tc.scope
		if st.PolicyID == "" {
			st = status
		}
		if sc.Account == "" {
			sc = scope
		}
		if rows, _, _, _, ok := engine(tc.edit).carriedCashRows(tc.key, st, sc, now); ok || rows != nil {
			t.Errorf("%s: carried %+v, want the rebuild to compute the cash rows", name, rows)
		}
	}
}
