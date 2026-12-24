// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// policyEffectiveView assembles the view from the policies in force.
func (s *Server) policyEffectiveView(files []rpc.PolicyFileStatus, limits []risk.ConstitutionLimit) *rpc.PolicyEffectiveView {
	if s == nil {
		return nil
	}
	limits = append(slices.Clone(limits), orderCapInForceLimit(s.orderLimitsInForce("")))
	in := policyEffectiveInputs{origin: "daemon", files: files, limits: limits}
	in.rulebook, _ = s.activeRulebookPolicy()
	if s.policies.protectionPolicies != nil {
		p, _ := s.policies.protectionPolicies.Active()
		in.protection = &p
	}
	if s.policies.opportunityPolicies != nil {
		p, _ := s.policies.opportunityPolicies.Active()
		in.opportunity = &p
	}
	if s.cfg != nil {
		in.trading = s.cfg.Trading
	}
	health := s.statusHealthSnapshot()
	settings := s.platformSettingsSnapshot(&platformSettingsObserved{
		DataQuality:     health.DataQuality,
		MarketDataReady: platformHealthMarketDataReady(health),
		ObservedAt:      s.orderNow(),
	})
	in.settings = &settings
	return buildPolicyEffectiveView(in)
}
