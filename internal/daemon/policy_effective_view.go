// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// policyEffectiveView assembles the view from the policies in force.
func (s *Server) policyEffectiveView(files []rpc.PolicyFileStatus, limits []risk.ConstitutionLimit) *rpc.PolicyEffectiveView {
	if s == nil {
		return nil
	}
	limits = append(slices.Clone(limits), policyfiles.OrderCapInForceLimit(s.orderLimitsInForce("")))
	in := policyfiles.EffectiveInputs{Origin: "daemon", Files: files, Limits: limits}
	in.Rulebook, _ = s.activeRulebookPolicy()
	if s.policies.protectionPolicies != nil {
		p, _ := s.policies.protectionPolicies.Active()
		in.Protection = &p
	}
	if s.policies.opportunityPolicies != nil {
		p, _ := s.policies.opportunityPolicies.Active()
		in.Opportunity = &p
	}
	if s.cfg != nil {
		in.Trading = s.cfg.Trading
	}
	health := s.statusHealthSnapshot()
	settings := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	in.Settings = &settings
	return policyfiles.EffectiveView(in)
}
