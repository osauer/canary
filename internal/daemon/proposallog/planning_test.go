// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestPortfolioPlanRequiresExactBookAndOriginalSessionEvidence(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	for _, change := range []string{"none", "refresh time", "quantity", "cash", "missing authority", "session", "expired", "future", "loaded", "partial", "missing fingerprint", "policy"} {
		t.Run(change, func(t *testing.T) {
			auth := &rpc.AccountDataAuthority{Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent, PortfolioComplete: true, Scope: rpc.AccountDataScope{AccountID: "SYNTHETIC", AccountMode: "paper"}, BrokerReadSession: rpc.BrokerReadSession{DaemonStartedAt: now.Add(-time.Hour), ConnectorGeneration: 2, SocketEpoch: 3}}
			a := &rpc.AccountResult{AccountID: "SYNTHETIC", BaseCurrency: "USD", NetLiquidation: 100000, TotalCash: 20000, AsOf: now, Authority: auth}
			p := &rpc.PositionsResult{AsOf: now, Authority: auth, Stocks: []rpc.PositionView{{ConID: 101, Symbol: "SYNA", SecType: "STK", Currency: "USD", Quantity: 10, Mark: 100}}}
			copyAuth := *auth
			s := rpc.TradeProposalSnapshot{AccountID: "SYNTHETIC", AccountMode: "paper", PlanningAuthority: &copyAuth, PlanningEvidence: PlanBookFingerprint(a, p), PlanningPolicyFingerprint: "policy", AsOf: now}
			switch change {
			case "refresh time":
				a.AsOf, p.AsOf = now.Add(time.Second), now.Add(time.Second)
			case "quantity":
				p.Stocks[0].Quantity++
			case "cash":
				a.TotalCash++
			case "missing authority":
				s.PlanningAuthority = nil
			case "session":
				s.PlanningAuthority.BrokerReadSession.SocketEpoch++
			case "expired":
				s.AsOf = now.Add(-time.Minute)
			case "future":
				s.AsOf = now.Add(time.Second)
			case "loaded":
				s.LoadedFromState = true
			case "partial":
				s.PlanningAuthority.PortfolioComplete = false
			case "missing fingerprint":
				s.PlanningEvidence = ""
			case "policy":
				s.PlanningPolicyFingerprint = "earlier policy or regime"
			}
			got := PlanEvidenceCurrent(s, a, p, now, 30*time.Second, "policy")
			if got != (change == "none" || change == "refresh time") {
				t.Fatalf("%s current = %v", change, got)
			}
		})
	}
}

func TestPortfolioPlanReadClocksDoNotInvalidateUnchangedFinancialEvidence(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	a := &rpc.AccountResult{NetLiquidation: 100000, StreamObservation: &rpc.AccountStreamObservation{ReadAt: now, LastCallbackAt: now.Add(-time.Second)}, DailyPnLObservation: &rpc.DailyPnLObservation{Status: rpc.DailyPnLObservationNotDue, AsOf: now}}
	p := &rpc.PositionsResult{Stocks: []rpc.PositionView{{ConID: 101, Quantity: 10, Mark: 100, PriceAt: now.Add(-time.Second)}}}
	before := PlanBookFingerprint(a, p)
	a.StreamObservation.ReadAt = now.Add(time.Second)
	a.DailyPnLObservation.AsOf = now.Add(time.Second)
	if PlanBookFingerprint(a, p) != before {
		t.Fatal("query clocks changed the financial book fingerprint")
	}
	if !a.StreamObservation.ReadAt.Equal(now.Add(time.Second)) {
		t.Fatal("hashing mutated producer evidence")
	}
	a.StreamObservation.LastCallbackAt = now
	if PlanBookFingerprint(a, p) == before {
		t.Fatal("original producer receipt changes were ignored")
	}
}
