// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The digest decides whether a refreshed snapshot is saved again. A refresh
// that moved only clocks, re-measured figures, the count of verdicts that read
// the same and the words of a hold leaves it standing; a changed row, list,
// mandate state or blocker changes it.
func TestProposalsDigestCoversWhatARestartCarriesForward(t *testing.T) {
	at := time.Date(2026, 9, 7, 14, 0, 0, 0, time.UTC)
	projected := 91.5
	base := func() rpc.TradeProposalSnapshot {
		return rpc.TradeProposalSnapshot{
			Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion, AsOf: at,
			Revision: "list-1", EffectiveRevision: "list-1", AccountID: "SYNTHETIC", AccountMode: "paper", PolicyID: "p", PolicyVersion: 3,
			MarketEvents: &rpc.MarketEventsResult{AsOf: at, SourceHealth: []rpc.SourceHealth{{Source: "halts", Status: "current", AsOf: at, AgeSeconds: 12}}},
			MandateReduction: &rpc.TradeProposalMandateStatus{State: "reducing", VerdictStatus: "reduce", VerdictAt: at, VerdictFingerprint: "v1", ConsecutiveOver: 2,
				Episode: "e1", LossBase: 1200, RiskAnnualBase: 100, ProjectedRiskAnnualBase: &projected, Rows: 1,
				Plan: []rpc.TradeProposalMandatePlanOrder{{Rank: 1, Action: "SELL", Units: 2, Quantity: 2, LossBase: 600, ContributionPct: 40}}},
			Proposals: []rpc.TradeProposal{{Key: "k1", Revision: "row-1", State: "open", Symbol: "SYNA", Quantity: 2, PositionQuantity: 8, Reason: "cut 600 of the loss measure",
				OptionExit: &rpc.TradeProposalOptionExit{HighWaterPerShare: new(3.2), CostBasisPremium: new(1.5), EconomicRole: "directional"},
				Unit:       &rpc.TradeProposalUnit{HighWaterPerShare: new(2.1), CostPerShare: 1.1, Units: 4},
				Action:     "SELL", PositionEffect: "close",
				Mandate: &rpc.TradeProposalMandate{Rank: 1, BatchRows: 1, Phase: "premium", Units: 4, Session: "2026-09-07", Episode: "e1", VerdictStatus: "reduce", VerdictAt: at, VerdictFingerprint: "v1", LossBase: 1200, RiskAnnualBase: 100}}},
		}
	}
	digest := func(s rpc.TradeProposalSnapshot) [32]byte {
		t.Helper()
		d, ok := ProposalsDigest(s)
		if !ok {
			t.Fatal("no digest")
		}
		return d
	}
	standing := digest(base())

	// The next refresh, thirty seconds on: every clock moved and the mandate
	// re-measured the same book.
	later := base()
	later.AsOf = at.Add(30 * time.Second)
	later.MarketEvents.AsOf = later.AsOf
	later.MarketEvents.SourceHealth[0].AsOf, later.MarketEvents.SourceHealth[0].AgeSeconds = later.AsOf, 42
	reprojected := 91.4
	later.MandateReduction.VerdictAt, later.MandateReduction.VerdictFingerprint = later.AsOf, "v2"
	later.MandateReduction.LossBase, later.MandateReduction.RiskAnnualBase, later.MandateReduction.ProjectedRiskAnnualBase = 1199, 99.9, &reprojected
	later.MandateReduction.Plan[0].LossBase, later.MandateReduction.Plan[0].ContributionPct = 599, 39.9
	later.MandateReduction.ConsecutiveOver = 3
	later.MandateReduction.HoldReason = "the verdict is 7m old; the batch trusts one up to 5m0s"
	later.Proposals[0].Reason = "cut 599 of the loss measure"
	m := later.Proposals[0].Mandate
	m.VerdictAt, m.VerdictFingerprint, m.LossBase, m.RiskAnnualBase = later.AsOf, "v2", 1199, 99.9
	m.HoldReason = later.MandateReduction.HoldReason
	if digest(later) != standing {
		t.Fatal("a refresh that moved only clocks and re-measured figures changed the digest: it would be saved again")
	}

	for name, change := range map[string]func(*rpc.TradeProposalSnapshot){
		"a leg's high-water mark":  func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].OptionExit.HighWaterPerShare = new(3.3) },
		"a leg's cost basis":       func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].OptionExit.CostBasisPremium = new(1.6) },
		"an exit's economic role":  func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].OptionExit.EconomicRole = "protection" },
		"a unit's high-water mark": func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Unit.HighWaterPerShare = new(2.2) },
		"a unit's count":           func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Unit.Units = 3 },
		"a cut's whole size":       func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Units = 3 },
		"a cut's place":            func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Rank = 2 },
		"a cut's phase":            func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Phase = "expiry" },
		"a cut's session":          func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Session = "2026-09-08" },
		"a cut's episode":          func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Episode = "e2" },
		"a cut held":               func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Mandate.Held = true },
		"a row's action":           func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Action = "BUY" },
		"a row's position effect":  func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].PositionEffect = "open" },
		"a row's quantity":         func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Quantity = 1 },
		"a row's holding":          func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].PositionQuantity = 6 },
		"the list's revision":      func(s *rpc.TradeProposalSnapshot) { s.Revision, s.EffectiveRevision = "list-2", "list-2" },
		"a row's revision":         func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].Revision = "row-2" },
		"a row's state":            func(s *rpc.TradeProposalSnapshot) { s.Proposals[0].State = "submitted" },
		"a row added": func(s *rpc.TradeProposalSnapshot) {
			s.Proposals = append(s.Proposals, rpc.TradeProposal{Key: "k2", Revision: "row-9"})
		},
		"the mandate's state":      func(s *rpc.TradeProposalSnapshot) { s.MandateReduction.State = "held" },
		"the batch held":           func(s *rpc.TradeProposalSnapshot) { s.MandateReduction.Held = true },
		"the mandate's episode":    func(s *rpc.TradeProposalSnapshot) { s.MandateReduction.Episode = "" },
		"the mandate status gone":  func(s *rpc.TradeProposalSnapshot) { s.MandateReduction = nil },
		"a blocker":                func(s *rpc.TradeProposalSnapshot) { s.Blockers = []rpc.TradingBlocker{{Code: "positions_pending"}} },
		"the account":              func(s *rpc.TradeProposalSnapshot) { s.AccountID = "OTHER" },
		"the policy's version":     func(s *rpc.TradeProposalSnapshot) { s.PolicyVersion = 4 },
		"a source's health status": func(s *rpc.TradeProposalSnapshot) { s.MarketEvents.SourceHealth[0].Status = "stale" },
	} {
		changed := base()
		change(&changed)
		if digest(changed) == standing {
			t.Errorf("%s changed and the digest did not: the change would not be saved", name)
		}
	}
}
