// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func standingOptionExitPolicy() policyfiles.Protection {
	p := enabledOptionExitPolicy()
	p.Buckets.ThetaHygiene.Enabled = false
	p.Buckets.RiskReduction.Enabled = false
	p.Buckets.TrailingStop.StockETF.Enabled = false
	p.Buckets.TrailingStop.Options.DirectionalIntents = nil
	p.Buckets.TrailingStop.Options.DefaultLongCallsDirectional = true
	p.Buckets.TrailingStop.Options.DefaultIndexPutsProtection = true
	return p
}

func TestOptionExitStandingPurposePreservesExceptions(t *testing.T) {
	for name, change := range map[string]func(*policyfiles.Protection, *rpc.PositionsResult){
		"expired override": func(p *policyfiles.Protection, _ *rpc.PositionsResult) {
			p.Buckets.TrailingStop.Options.DirectionalIntents = []policyfiles.DirectionalIntent{{ConID: 42, ApprovedAt: optionExitTestTime().Add(-time.Hour), ExpiresAt: optionExitTestTime()}}
		},
		"future override": func(p *policyfiles.Protection, _ *rpc.PositionsResult) {
			p.Buckets.TrailingStop.Options.DirectionalIntents = []policyfiles.DirectionalIntent{{ConID: 42, ApprovedAt: optionExitTestTime().Add(time.Hour), ExpiresAt: optionExitTestTime().Add(2 * time.Hour)}}
		},
		"confirmed strategy": func(_ *policyfiles.Protection, pos *rpc.PositionsResult) {
			pos.Strategies = []rpc.PositionStrategy{{Source: rpc.PositionStrategySourceCanary, Legs: []rpc.PositionStrategyLeg{{Contract: rpc.ContractParams{ConID: 42}}}}}
		},
		"inferred strategy": func(_ *policyfiles.Protection, pos *rpc.PositionsResult) {
			pos.Strategies = []rpc.PositionStrategy{{Source: rpc.PositionStrategySourceInferred, Legs: []rpc.PositionStrategyLeg{{Contract: rpc.ContractParams{ConID: 42}}}}}
		},
		"ambiguous strategy": func(_ *policyfiles.Protection, pos *rpc.PositionsResult) {
			pos.StrategyIssues = []rpc.StrategyGroupingIssue{{Underlying: "TEST"}}
		},
		"invalid book": func(_ *policyfiles.Protection, pos *rpc.PositionsResult) {
			pos.Stocks = []rpc.PositionView{{Symbol: "OTHER", Quantity: math.NaN()}}
		},
		"adjusted contract": func(_ *policyfiles.Protection, pos *rpc.PositionsResult) { pos.Options[0].Multiplier = 10 },
		"missing identity":  func(_ *policyfiles.Protection, pos *rpc.PositionsResult) { pos.Options[0].ConID = 0 },
		"short call":        func(_ *policyfiles.Protection, pos *rpc.PositionsResult) { pos.Options[0].Quantity = -1 },
		"fractional call":   func(_ *policyfiles.Protection, pos *rpc.PositionsResult) { pos.Options[0].Quantity = 1.5 },
		"disabled default": func(p *policyfiles.Protection, _ *rpc.PositionsResult) {
			p.Buckets.TrailingStop.Options.DefaultLongCallsDirectional = false
		},
		"disabled default, ordinary put": func(p *policyfiles.Protection, pos *rpc.PositionsResult) {
			p.Buckets.TrailingStop.Options.DefaultLongCallsDirectional = false
			pos.Options[0].Right = "P"
		},
	} {
		t.Run(name, func(t *testing.T) {
			policy, pos := standingOptionExitPolicy(), &rpc.PositionsResult{Options: []rpc.PositionView{optionExitTestRow()}}
			change(&policy, pos)
			legs, ambiguous := optionexit.StrategyScope(pos, optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options), optionExitTestTime())
			if got := optionexit.Purpose(policy.Buckets.TrailingStop.Options, pos.Options[0], pos, legs, ambiguous, risk.DefaultRulebookPolicy(), optionExitTestTime()); got != "unconfirmed" {
				t.Fatalf("exception became %q", got)
			}
		})
	}
}

// A short position somewhere else in the book turned every long call into an
// open question. A call hedges only what it can cover: a short stock of its own
// underlying, or, for an index call, a short stock anywhere. Those are hedges;
// everything else is directional, with no declaration involved.
func TestOptionExitStandingCallHedgesOnlyAShortItCanCover(t *testing.T) {
	for name, tc := range map[string]struct {
		symbol string
		stocks []rpc.PositionView
		others []rpc.PositionView
		want   string
	}{
		"short stock elsewhere":      {"TEST", []rpc.PositionView{{Symbol: "OTHER", Quantity: -1}}, nil, "directional"},
		"short option elsewhere":     {"TEST", nil, []rpc.PositionView{{Symbol: "OTHER", SecType: "OPT", ConID: 77, Right: "P", Quantity: -1, Multiplier: 100}}, "directional"},
		"short stock same name":      {"TEST", []rpc.PositionView{{Symbol: "TEST", Quantity: -100}}, nil, "protection"},
		"index call over short book": {"SPY", []rpc.PositionView{{Symbol: "OTHER", Quantity: -1}}, nil, "protection"},
		"index call over long book":  {"SPY", []rpc.PositionView{{Symbol: "OTHER", Quantity: 1}}, nil, "directional"},
		"long book":                  {"TEST", []rpc.PositionView{{Symbol: "OTHER", Quantity: 1}}, nil, "directional"},
	} {
		t.Run(name, func(t *testing.T) {
			policy := standingOptionExitPolicy()
			row := optionExitTestRow()
			row.Symbol = tc.symbol
			pos := &rpc.PositionsResult{Stocks: tc.stocks, Options: append([]rpc.PositionView{row}, tc.others...)}
			legs, ambiguous := optionexit.StrategyScope(pos, optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options), optionExitTestTime())
			if got := optionexit.Purpose(policy.Buckets.TrailingStop.Options, pos.Options[0], pos, legs, ambiguous, risk.DefaultRulebookPolicy(), optionExitTestTime()); got != tc.want {
				t.Fatalf("purpose %q, want %q", got, tc.want)
			}
		})
	}
}

// An ordinary long put was "unconfirmed": no standing rule named it, so it
// carried an owner question and quote blockers it could never clear. A put
// hedges only what it can cover: a long stock of its own underlying, or, for a
// hedge-listed put with the protection default off, a long stock anywhere.
// Everything else is directional, with no declaration involved.
func TestOptionExitStandingPutHedgesOnlyALongStockItCovers(t *testing.T) {
	for name, tc := range map[string]struct {
		symbol         string
		indexProtected bool
		stocks         []rpc.PositionView
		want           string
	}{
		"no stock":                      {"TEST", true, nil, "directional"},
		"long stock elsewhere":          {"TEST", true, []rpc.PositionView{{Symbol: "OTHER", Quantity: 100}}, "directional"},
		"short stock same name":         {"TEST", true, []rpc.PositionView{{Symbol: "TEST", Quantity: -100}}, "directional"},
		"long stock same name":          {"TEST", true, []rpc.PositionView{{Symbol: "TEST", Quantity: 100}}, "protection"},
		"index put, protection default": {"SPY", true, nil, "protection"},
		"index put over long book":      {"SPY", false, []rpc.PositionView{{Symbol: "OTHER", Quantity: 100}}, "protection"},
		"index put over short book":     {"SPY", false, []rpc.PositionView{{Symbol: "OTHER", Quantity: -100}}, "directional"},
		"index put, nothing to cover":   {"SPY", false, nil, "directional"},
		"long stock same name, invalid": {"TEST", true, []rpc.PositionView{{Symbol: "TEST", Quantity: math.NaN()}}, "unconfirmed"},
	} {
		t.Run(name, func(t *testing.T) {
			policy := standingOptionExitPolicy()
			policy.Buckets.TrailingStop.Options.DefaultIndexPutsProtection = tc.indexProtected
			row := optionExitTestRow()
			row.Symbol, row.Right = tc.symbol, "P"
			pos := &rpc.PositionsResult{Stocks: tc.stocks, Options: []rpc.PositionView{row}}
			legs, ambiguous := optionexit.StrategyScope(pos, optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options), optionExitTestTime())
			if got := optionexit.Purpose(policy.Buckets.TrailingStop.Options, pos.Options[0], pos, legs, ambiguous, risk.DefaultRulebookPolicy(), optionExitTestTime()); got != tc.want {
				t.Fatalf("purpose %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOptionExitStandingCallFetchesExactQuoteWithoutManualDeclaration(t *testing.T) {
	f, pos, now := newOptionEvidenceFixture()
	row := optionExitTestRow()
	pos.Options[0] = row
	f.scope.Positions[1].Contract = *previewIBKRContract(orderbook.HeldContract(row, "OPT"))
	f.models[row.ConID].Contract = f.scope.Positions[1].Contract
	f.models[row.ConID].Delta = new(0.5)
	engine := &proposalEngine{server: &Server{}, optionExitSource: f, now: func() time.Time { return now }}
	proposals, _ := engine.generate(context.Background(), standingOptionExitPolicy(), rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 1 {
		t.Fatalf("got %d proposals", len(proposals))
	}
	p := proposals[0]
	if p.OptionExit == nil || p.OptionExit.Intent != "directional" || p.OptionExit.Kind != risk.OptionExitActionLoss || p.OptionExit.ReferencePrice == nil || *p.OptionExit.ReferencePrice != 0.35 || hasTradingBlocker(p.Blockers, "directional_intent_required") {
		t.Fatalf("standing call did not reach exact-quote loss assessment: %+v", p)
	}
	if p.Quantity != 2 || p.Action != rpc.OrderActionSell || p.PositionEffect != rpc.OrderPositionEffectClose {
		t.Fatal("default changed close-only sizing")
	}
	// The same authority cannot make missing/delayed/wide data executable.
	f.readErr = context.DeadlineExceeded
	proposals, _ = engine.generate(context.Background(), standingOptionExitPolicy(), rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 1 || proposals[0].State != rpc.TradeProposalStateBlocked || proposals[0].OptionExit.Kind != "review" {
		t.Fatal("default bypassed exact quote failure")
	}
}

// An index put the measured book does not need as a hedge is a directional
// position. The measurement settles its purpose; the standing default remains
// the fallback while nothing can be measured.
func TestOptionExitStandingIndexPutAdoptsMeasuredDirectionalRole(t *testing.T) {
	f, pos, now := newOptionEvidenceFixture()
	engine := &proposalEngine{server: &Server{}, optionExitSource: f, now: func() time.Time { return now }}
	proposals, _ := engine.generate(context.Background(), standingOptionExitPolicy(), rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 1 || proposals[0].OptionExit.Intent != "directional" || proposals[0].OptionExit.EconomicRole != risk.IndexPutRoleDirectional {
		t.Fatalf("measured directional role was not adopted: %+v", proposals)
	}
	for _, code := range []string{"option_purpose_conflict", "directional_intent_required", "directional_role_not_confirmed", "standalone_option_required"} {
		if hasTradingBlocker(proposals[0].Blockers, code) {
			t.Fatalf("measured role still raised %s: %+v", code, proposals[0].Blockers)
		}
	}
	if !slices.ContainsFunc(proposals[0].Details, func(d string) bool { return strings.Contains(d, "classifies it as directional, which applies") }) {
		t.Fatalf("the adopted measurement is not explained on the record: %+v", proposals[0].Details)
	}
	// A missing current classification is no permission to exit a standing hedge.
	f.readErr = context.DeadlineExceeded
	proposals, _ = engine.generate(context.Background(), standingOptionExitPolicy(), rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 0 {
		t.Fatal("standing protection became routine directional review without contradictory evidence")
	}
	f.readErr = nil
	pol := risk.DefaultRulebookPolicy()
	band := 2 * math.Max(pol.RegimeCalm.HedgeBandMaxPct, math.Max(pol.RegimeEarlyWarning.HedgeBandMaxPct, pol.RegimeConfirmed.HedgeBandMaxPct))
	pos.Stocks[0].Quantity = 15000 / (band / 100) / 100
	f.scope.Positions[0].Position = pos.Stocks[0].Quantity
	proposals, _ = engine.generate(context.Background(), standingOptionExitPolicy(), rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 0 {
		t.Fatal("confirmed portfolio protection became routine directional exit work")
	}
}

func TestOptionExitStandingPolicyFingerprintAndExactOverride(t *testing.T) {
	old := enabledOptionExitPolicy()
	data, err := json.Marshal(old.Buckets.TrailingStop.Options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "default_long_calls") || strings.Contains(string(data), "default_index_puts") {
		t.Fatal("disabled defaults changed legacy fingerprint projection")
	}
	p := old
	p.Buckets.TrailingStop.Options.DefaultLongCallsDirectional = true
	if policyfiles.ProtectionFingerprint(p) == policyfiles.ProtectionFingerprint(old) {
		t.Fatal("standing call policy not fingerprinted")
	}
	p = old
	p.Buckets.TrailingStop.Options.DefaultIndexPutsProtection = true
	if policyfiles.ProtectionFingerprint(p) == policyfiles.ProtectionFingerprint(old) {
		t.Fatal("standing hedge policy not fingerprinted")
	}
	var cfg policyfiles.TrailOption
	if _, err := toml.Decode("default_long_calls_directional = true\ndefault_index_puts_protection = true", &cfg); err != nil || !cfg.DefaultLongCallsDirectional || !cfg.DefaultIndexPutsProtection {
		t.Fatal("policy does not decode defaults")
	}
	pos := &rpc.PositionsResult{Options: []rpc.PositionView{optionExitTestRow()}}
	pos.Options[0].Symbol, pos.Options[0].Right = "SPY", "P"
	if got := optionexit.Purpose(p.Buckets.TrailingStop.Options, pos.Options[0], pos, nil, nil, risk.DefaultRulebookPolicy(), optionExitTestTime()); got != "directional" {
		t.Fatal("standing hedge default replaced explicit current override")
	}
}

// At preview an exit of a hedge-listed put needs what its row needed: the
// owner's current declaration, or the standing index-put default with the
// measured role deciding. It no longer needs a declaration the row never did.
func TestOptionExitPreviewPurposeFollowsTheRowsRule(t *testing.T) {
	now := optionExitTestTime()
	pol := risk.DefaultRulebookPolicy()
	row := optionExitTestRow()
	row.Symbol, row.Right = pol.HedgeSymbols[0], "P"
	pos := &rpc.PositionsResult{Options: []rpc.PositionView{row}}
	stands := func(cfg policyfiles.TrailOption, conID int) bool {
		return optionExitPurposeStandsAtPreview(cfg, conID, pos, nil, nil, pol, now)
	}
	standing := standingOptionExitPolicy().Buckets.TrailingStop.Options
	if !standing.DefaultIndexPutsProtection || len(standing.DirectionalIntents) != 0 {
		t.Fatalf("fixture: want the standing index-put default and no declaration: %+v", standing)
	}
	if !stands(standing, row.ConID) {
		t.Fatal("a put under the standing default was refused for want of a declaration")
	}
	declared := standing
	declared.DirectionalIntents = []policyfiles.DirectionalIntent{{ConID: row.ConID, Reason: "synthetic", ApprovedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}}
	if !stands(declared, row.ConID) {
		t.Fatal("a current declaration was refused")
	}
	// An expired declaration still stops the exit, as it stops the row.
	declared.DirectionalIntents[0].ExpiresAt = now.Add(-time.Minute)
	if stands(declared, row.ConID) {
		t.Fatal("an expired declaration admitted the exit")
	}
	// Neither a declaration nor the default: nothing settles the purpose.
	bare := standing
	bare.DefaultIndexPutsProtection, bare.DefaultLongCallsDirectional = false, false
	if stands(bare, row.ConID) {
		t.Fatal("a put with no declaration and no standing default was admitted")
	}
	if stands(standing, row.ConID+1) {
		t.Fatal("a contract that is not held was admitted")
	}
	// A leg of a strategy is not an ordinary contract.
	if optionExitPurposeStandsAtPreview(standing, row.ConID, pos, map[int]bool{row.ConID: true}, nil, pol, now) {
		t.Fatal("a strategy leg was admitted under the standing default")
	}
}
