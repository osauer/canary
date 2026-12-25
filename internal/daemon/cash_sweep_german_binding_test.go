// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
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

type fakeGermanBillSource struct {
	*fakeBillSource
	issuer    bondsource.GermanBill
	issuerErr error
}

func (f *fakeGermanBillSource) GermanBill(_ context.Context, _ string, now time.Time) (bondsource.GermanBill, time.Time, error) {
	return f.issuer, now, f.issuerErr
}

func syntheticGermanBoundSource(now time.Time) (*fakeGermanBillSource, ibkrlib.BondContractDetails) {
	date := marketcal.UTCDay(now).AddDate(0, 0, 100)
	line := bondline.LineForTest(8451, synthDEBill, "EUR", date)
	line.Maturity = ""
	line.IssueDate = ""
	line.CUSIPField = "IBCID8451"
	line.SecIDs = nil
	line.SecType = "BILL"
	src := &fakeGermanBillSource{fakeBillSource: &fakeBillSource{byID: map[string][]ibkrlib.BondContractDetails{synthDEBill: {line}}, quotes: map[int]rpc.BondQuote{8451: bondline.QuoteForTest(99.5)}}, issuer: bondsource.GermanBill{ISIN: synthDEBill, IssueDate: marketcal.UTCDay(now).AddDate(0, 0, -200), MaturityDate: date, FetchedAt: now.Add(-time.Minute)}}
	return src, line
}

func TestCashSweepGermanRequestBoundCandidateAndReview(t *testing.T) {
	now := cashSweepTestNow()
	src, line := syntheticGermanBoundSource(now)
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	policy.Cash.Sweep.Currency = map[string]policyfiles.SweepCurrency{}
	policy.Cash.Sweep.Currency["EUR"] = policyfiles.SweepCurrency{Instruments: []string{policyfiles.SweepDEBubill}, ISINs: []string{synthDEBill}, KeepCash: new(5000.0), MinTranche: new(1000.0), MinMaturityDays: 28, MaxMaturityDays: 182, LadderRungs: 4}
	plan, byCCY := planAndResolve(t, policy, cashSweepTestInput(map[string]float64{"EUR": 60000}), src)
	cp := byCCY["EUR"]
	if cp.Side != rpc.CashSweepSideInvest || cp.Bill == nil || cp.Bill.ISIN != synthDEBill || cp.Bill.Maturity != src.issuer.MaturityDate.Format(time.DateOnly) || cp.Bill.ResolutionSource != cashplan.ResolutionRequestBound || cp.Bill.MaturitySource != rpc.CashSweepMaturitySourceGermanIssuer {
		t.Fatalf("unbound candidate: %+v", cp)
	}
	if src.byID[synthDEBill][0].ISIN() != "" || src.byID[synthDEBill][0].Maturity != "" {
		t.Fatal("issuer evidence overwrote broker fields")
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp)
	terms := cashSweepOrderTerms(row)
	if terms.ResolutionSource != cashplan.ResolutionRequestBound || terms.ISIN != synthDEBill {
		t.Fatalf("preview lacks query binding: %+v", terms)
	}
	if err := checkReviewedGermanBill(context.Background(), src, []ibkrlib.BondContractDetails{line}, line, *terms, now); err != nil {
		t.Fatal(err)
	}
	changed := *terms
	changed.Maturity = src.issuer.MaturityDate.AddDate(0, 0, 1).Format(time.DateOnly)
	if err := checkReviewedGermanBill(context.Background(), src, []ibkrlib.BondContractDetails{line}, line, changed, now); err == nil {
		t.Fatal("changed date reused review")
	}
	revision := func(p rpc.TradeProposal) string {
		return proposalrow.ListRevision(rpc.Fingerprint{Key: "synthetic"}, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}, []rpc.TradeProposal{p})
	}
	before := revision(row)
	row.CashSweep = rpc.CloneProposalCashSweep(row.CashSweep)
	row.CashSweep.Bill.ResolutionSource = "broker"
	if revision(row) == before {
		t.Fatal("changed identity provenance reused review")
	}
	// IBCID alone is never held issuer identity, even after candidate resolution.
	if _, _, _, err := cashplan.HeldMaturity(src, []ibkrlib.BondContractDetails{line}, line, now); err == nil {
		t.Fatal("request-bound candidate became held evidence")
	}
}

func TestCashSweepHeldGermanExactAllowlistBinding(t *testing.T) {
	now := cashSweepTestNow()
	src, line := syntheticGermanBoundSource(now)
	src.heldLines = map[int][]ibkrlib.BondContractDetails{line.ConID: {line}}
	cfg := policyfiles.SweepCurrency{ISINs: []string{synthDEBill}}
	candidate, err := cashplan.HeldGermanBill(context.Background(), src, src, cfg, line.ConID, now)
	if err != nil || candidate.ID != synthDEBill || candidate.ResolutionSource != cashplan.ResolutionRequestBound {
		t.Fatalf("held binding: %+v %v", candidate, err)
	}
	position := rpc.PositionBond{ConID: line.ConID, Currency: "EUR", Class: rpc.BondClassBill, ISIN: candidate.ID, Maturity: candidate.Maturity.Format(time.DateOnly), MaturitySource: candidate.MaturitySource, MaturitySourceAsOf: candidate.PublicFetchedAt, ResolutionSource: candidate.ResolutionSource}
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{{ConID: line.ConID, SecType: "BILL", Currency: "EUR", Quantity: 5000, MarketValue: 4975}}, Bonds: []rpc.PositionBond{position}}
	holdings, blocked := sweepHoldings(&policyfiles.CashSweep{Enabled: true}, pos)
	if len(holdings["EUR"]) != 1 || blocked["EUR"] != "" || holdings["EUR"][0].Bond.ResolutionSource != cashplan.ResolutionRequestBound {
		t.Fatalf("held projection lost: %+v %+v", holdings, blocked)
	}
	in := cashSweepTestInput(map[string]float64{"EUR": 1000})
	in.Holdings, in.Unclassified = holdings, blocked
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	plan := cashplan.PlanFor(policy, in, now)
	cp := cashSweepCurrencyOf(t, plan, "EUR")
	if cp.Side != rpc.CashSweepSideRedeem {
		t.Fatalf("no held EUR redemption: %+v", cp)
	}
	cp = resolveSweep(src, policy.Cash.Sweep, cp, now)
	if len(cp.Blockers) != 0 {
		t.Fatalf("bound EUR redemption blocked: %+v", cp.Blockers)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cp)
	terms := cashSweepOrderTerms(row)
	if terms.ResolutionSource != cashplan.ResolutionRequestBound || terms.ISIN != synthDEBill || terms.Maturity != position.Maturity {
		t.Fatalf("held EUR preview lost exact binding: %+v", terms)
	}
	if err := checkReviewedGermanBill(context.Background(), src, []ibkrlib.BondContractDetails{line}, line, *terms, now); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*fakeGermanBillSource, *policyfiles.SweepCurrency){
		"not allowlisted": func(_ *fakeGermanBillSource, c *policyfiles.SweepCurrency) { c.ISINs = nil },
		"remapped query": func(s *fakeGermanBillSource, _ *policyfiles.SweepCurrency) {
			b := s.byID[synthDEBill][0]
			b.ConID++
			s.byID[synthDEBill] = []ibkrlib.BondContractDetails{b}
		},
		"unknown competing query": func(s *fakeGermanBillSource, c *policyfiles.SweepCurrency) {
			c.ISINs = append(c.ISINs, synthDEBill2)
			s.lineErr = map[string]error{synthDEBill2: errors.New("unavailable")}
		},
		"alias": func(_ *fakeGermanBillSource, c *policyfiles.SweepCurrency) { c.ISINs = append(c.ISINs, synthDEBill) },
		"held identity contradiction": func(s *fakeGermanBillSource, _ *policyfiles.SweepCurrency) {
			b := line
			b.SecIDs = map[string]string{"ISIN": synthDEBill2}
			s.heldLines[line.ConID] = []ibkrlib.BondContractDetails{b}
		},
		"held maturity contradiction": func(s *fakeGermanBillSource, _ *policyfiles.SweepCurrency) {
			b := line
			b.Maturity = "20261105"
			s.heldLines[line.ConID] = []ibkrlib.BondContractDetails{b}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := syntheticGermanBoundSource(now)
			s.heldLines = map[int][]ibkrlib.BondContractDetails{l.ConID: {l}}
			cfg := policyfiles.SweepCurrency{ISINs: []string{synthDEBill}}
			change(s, &cfg)
			if _, err := cashplan.HeldGermanBill(context.Background(), s, s, cfg, l.ConID, now); err == nil {
				t.Fatal("unbound held mapping admitted")
			}
		})
	}
}
