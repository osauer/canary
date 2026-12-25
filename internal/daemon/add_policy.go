// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// addSpreadRule is the sold-strike rule in force and its source: the
// policy's [add].spread when written and valid, else Canary's default.
func (s *Server) addSpreadRule() rpc.StrategySpreadRule {
	p, source := policyfiles.DefaultAddSpread(), rpc.StrategySpreadRuleDefault
	if s != nil && s.policies.opportunityPolicies != nil {
		if active, _ := s.policies.opportunityPolicies.Active(); active.Add.Spread != nil && policyfiles.ValidateAddSpread(*active.Add.Spread) == nil {
			p, source = *active.Add.Spread, rpc.StrategySpreadRulePolicy
		}
	}
	return rpc.StrategySpreadRule{ShortDeltaRatio: p.ShortDeltaRatio, MinSaving: p.MinSaving, CapExpectedMoves: p.CapExpectedMoves, Source: source}
}

func (s *Server) addSide(right string) optionchain.Side {
	p := policyfiles.DefaultAddHorizons()
	if s != nil && s.policies.opportunityPolicies != nil {
		if active, _ := s.policies.opportunityPolicies.Active(); policyfiles.ValidateAddHorizons(active.Add) == nil {
			p = active.Add
		}
	}
	if right == "P" {
		return optionchain.Side{Right: "P", Horizons: p.Puts, Now: time.Now}
	}
	return optionchain.Side{Right: "C", Horizons: p.Calls, Now: time.Now}
}
