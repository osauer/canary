// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCashSweepHeldPublicMaturityFlowsThroughLadderAndRedemption(t *testing.T) {
	now := cashSweepTestNow()
	src := usBillSource(now)
	line := bondline.LineForTest(8401, synthCUSIP35, "USD", marketcal.UTCDay(now).AddDate(0, 0, 35))
	line.Maturity = ""
	src.heldLines = map[int][]ibkrlib.BondContractDetails{8401: {line}}
	s := &Server{}
	s.accounts.cashSweepB.dir = bondline.NewDirectory(bondline.FetchForTest(func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error) {
		return []ibkrlib.BondContractDetails{line}, nil
	}), nil, nil)
	s.accounts.cashSweepB.universe = bondsource.USBillsForTest(src.at, src.bills)
	rows := []rpc.PositionView{{Symbol: "SYNTH", SecType: "BILL", ConID: 8401, Currency: "USD", Quantity: 5, MarketValue: 4975}}
	pos := &rpc.PositionsResult{Stocks: rows, Bonds: s.classifyBondPositions(context.Background(), rows, now)}
	if len(pos.Bonds) != 1 || pos.Bonds[0].Maturity != src.bills[1].MaturityDate || pos.Bonds[0].MaturitySource != rpc.CashSweepMaturitySourceTreasuryDirect || !pos.Bonds[0].MaturitySourceAsOf.Equal(src.at) {
		t.Fatalf("public held maturity lost: %+v", pos.Bonds)
	}
	holdings, blocked := sweepHoldings(&policyfiles.CashSweep{Enabled: true}, pos)
	if blocked["USD"] != "" || len(holdings["USD"]) != 1 || holdings["USD"][0].FaceValue != 5000 {
		t.Fatalf("held exposure lost: %+v %+v", holdings, blocked)
	}
	in := cashSweepTestInput(map[string]float64{"USD": 1000})
	in.Holdings, in.Unclassified = holdings, blocked
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	plan := cashplan.PlanFor(policy, in, now)
	cp := cashSweepCurrencyOf(t, plan, "USD")
	if cp.Side != rpc.CashSweepSideRedeem {
		t.Fatalf("no redemption: %+v", cp)
	}
	cp = resolveSweep(src, policy.Cash.Sweep, cp, now)
	if len(cp.Blockers) != 0 {
		t.Fatalf("redemption blocked: %+v", cp.Blockers)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp)
	if row.CashSweep.MaturityDate != pos.Bonds[0].Maturity || row.CashSweep.CUSIP != synthCUSIP35 || row.CashSweep.MaturitySource != rpc.CashSweepMaturitySourceTreasuryDirect {
		t.Fatalf("redemption lost provenance: %+v", row.CashSweep)
	}
	terms := cashSweepOrderTerms(row)
	if terms.Maturity != row.CashSweep.MaturityDate || terms.CUSIP != synthCUSIP35 {
		t.Fatalf("preview lost binding: %+v", terms)
	}
	if err := checkReviewedMaturity(src, []ibkrlib.BondContractDetails{line}, line, *terms, now); err != nil {
		t.Fatal(err)
	}
	revision := func(p rpc.TradeProposal) string {
		return proposalrow.ListRevision(rpc.Fingerprint{Key: "synthetic"}, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}, []rpc.TradeProposal{p})
	}
	before := revision(row)
	changed := row
	changed.CashSweep = rpc.CloneProposalCashSweep(row.CashSweep)
	changed.CashSweep.MaturitySourceAsOf = now.Add(time.Hour)
	if revision(changed) != before {
		t.Fatal("receipt refreshed approval")
	}
	changed.CashSweep.MaturityDate = "2026-11-06"
	if revision(changed) == before {
		t.Fatal("changed held date reused approval")
	}
	changed.CashSweep.MaturityDate = row.CashSweep.MaturityDate
	changed.CashSweep.CUSIP = synthCUSIP60
	if revision(changed) == before {
		t.Fatal("changed held identity reused approval")
	}
}
