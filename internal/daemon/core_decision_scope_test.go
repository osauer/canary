// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCoreLastDecisionRejectsOtherAccountEvent(t *testing.T) {
	at := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	contract := rpc.ContractParams{ConID: 900001, Symbol: "SYNF", SecType: "STK", Currency: "EUR", Exchange: "SMART"}
	key := proposalrow.Key(rpc.TradeProposalBucketCoreRebalance, contract, rpc.OrderActionBuy)
	scope := coreScope(stateio.BrokerScope{Account: "DU1111111", Mode: "paper"}, contract.ConID)
	store := proposallog.NewProposals(openMarketTestCoreStore(t), time.Now)
	if err := store.AppendEvent(proposallog.Event{At: at.Add(time.Hour), Type: "submitted", Key: key, AccountID: "DU2222222", AccountMode: "paper", OrderRef: "synthetic-other-account"}); err != nil {
		t.Fatal(err)
	}
	if got := store.EventsSince(at); len(got) != 1 {
		t.Fatalf("the other account's event is not in the store: %+v", got)
	}
	s := &Server{engines: engineRuntime{tradeProposals: &proposalEngine{store: store}}}
	if e := s.freezeCore(t.Context(), &coreFrozenTarget{Version: 1, Scope: scope, Decision: "2026-09-30", Row: &coreDecisionRow{DecidedAt: at, RowKey: key, Served: true}}); e != nil {
		t.Fatal(e)
	}
	got := s.coreLastDecision(t.Context(), scope)
	t.Logf("requested account DU1111111; only event belongs to DU2222222; outcome=%+v", got.Outcome)
	if got.Outcome.Submitted {
		t.Fatal("other account's submission assigned to current core decision")
	}
}
