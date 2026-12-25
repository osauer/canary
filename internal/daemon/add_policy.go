// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
	"time"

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

// addSide is one side of the picker as the policy in force sets it.
type addSide struct {
	right    string // C or P
	horizons []policyfiles.AddHorizon
}

func (s *Server) addSide(right string) addSide {
	p := policyfiles.DefaultAddHorizons()
	if s != nil && s.policies.opportunityPolicies != nil {
		if active, _ := s.policies.opportunityPolicies.Active(); policyfiles.ValidateAddHorizons(active.Add) == nil {
			p = active.Add
		}
	}
	if right == "P" {
		return addSide{right: "P", horizons: p.Puts}
	}
	return addSide{right: "C", horizons: p.Calls}
}

func (a addSide) noun() string {
	if a.right == "P" {
		return "put"
	}
	return "call"
}

// Noun is the capitalised noun the picker's messages start with.
func (a addSide) Noun() string { return strings.ToUpper(a.noun()[:1]) + a.noun()[1:] }

func (a addSide) horizonDays() []int {
	out := make([]int, len(a.horizons))
	for i, h := range a.horizons {
		out[i] = h.Days
	}
	return out
}

// bandForDTE is the band of the horizon whose dte holds the days; below the
// first horizon the first, past or between horizons the nearest earlier one.
func (a addSide) bandForDTE(dte int) addDeltaBand {
	if len(a.horizons) == 0 {
		return addDeltaBand{}
	}
	pick := a.horizons[0]
	for _, h := range a.horizons {
		if dte >= h.DTE[0] {
			pick = h
		}
	}
	return addDeltaBand{pick.Delta[0], pick.Delta[1], pick.Target}
}

// bandFor reads a contract's band from its expiry. A contract without a
// readable expiry keeps the first horizon's band.
func (a addSide) bandFor(c *rpc.ContractParams) addDeltaBand {
	if c == nil {
		return a.bandForDTE(0)
	}
	_, dte := addHorizonExpiry([]rpc.SetupOptionExpiry{{Date: c.Expiry}}, 0, 0, 10000, time.Now())
	return a.bandForDTE(dte)
}

// size is the delta the bands judge: a put's without its sign.
func (a addSide) size(delta float64) float64 {
	if a.right == "P" {
		return math.Abs(delta)
	}
	return delta
}

func (a addSide) holds(c *rpc.ContractParams, delta float64) bool {
	if a.right == "P" && delta > 0 {
		return false
	}
	return a.bandFor(c).holds(a.size(delta))
}
