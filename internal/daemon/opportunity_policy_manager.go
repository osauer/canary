// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

type opportunityPolicyManager struct {
	mu              sync.Mutex
	path            string
	hotReload       bool
	reloadInterval  time.Duration
	now             func() time.Time
	active          policyfiles.Opportunity
	status          rpc.OpportunityPolicyStatus
	lastFingerprint rpc.Fingerprint
	// fileAdopted says the policy in force came from a valid read of the
	// file; until then the next valid file is adopted whatever its version,
	// so a file repaired after a broken start is not held back as drift.
	fileAdopted bool
}

func (s *Server) installOpportunityPolicyManager() {
	if s == nil || s.cfg == nil {
		return
	}
	cfg := s.cfg.Opportunities.WithDefaults()
	pm := newOpportunityPolicyManager(cfg.PolicyFile, cfg.HotReloadEnabled(), cfg.ReloadIntervalDuration(), s.now)
	pm.reload()
	s.policies.opportunityPolicies = pm
}

func newOpportunityPolicyManager(path string, hotReload bool, interval time.Duration, now func() time.Time) *opportunityPolicyManager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &opportunityPolicyManager{
		path:           stateio.ExpandUserPath(strings.TrimSpace(path)),
		hotReload:      hotReload,
		reloadInterval: interval,
		now:            now,
	}
}

func (m *opportunityPolicyManager) Run(ctx context.Context, logf func(string, ...any)) {
	if m == nil || !m.hotReload {
		return
	}
	t := time.NewTicker(m.reloadInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			before := m.Status()
			m.reload()
			after := m.Status()
			if logf != nil && before.Status != after.Status {
				logf("opportunity policy status changed: %s -> %s", before.Status, after.Status)
			}
		}
	}
}

func (m *opportunityPolicyManager) Active() (policyfiles.Opportunity, rpc.OpportunityPolicyStatus) {
	if m == nil {
		p := policyfiles.DefaultOpportunity()
		return p, policyfiles.OpportunityStatus(p, rpc.OpportunityPolicyStatusDefault, "", "", time.Now().UTC())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active, m.status
}

func (m *opportunityPolicyManager) Status() rpc.OpportunityPolicyStatus {
	_, st := m.Active()
	return st
}

func (m *opportunityPolicyManager) reload() {
	if m == nil {
		return
	}
	now := time.Now().UTC()
	if m.now != nil {
		now = m.now().UTC()
	}
	read, err := policyfiles.LoadOpportunity(m.path)
	policy, source, review := read.Policy, read.Source, read.Review
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active.PolicyID == "" {
			m.active = policyfiles.DefaultOpportunity()
			m.lastFingerprint = policyfiles.OpportunityFingerprint(m.active)
		}
		st := policyfiles.OpportunityStatus(m.active, rpc.OpportunityPolicyStatusError, source, err.Error(), now)
		st.Path = m.path
		st.Review = m.status.Review
		m.status = st
		return
	}
	fp := policyfiles.OpportunityFingerprint(policy)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active.PolicyID == "" || !m.fileAdopted {
		m.active = policy
		statusKind := rpc.OpportunityPolicyStatusActive
		if source == "embedded-default" {
			statusKind = rpc.OpportunityPolicyStatusDefault
		}
		st := policyfiles.OpportunityStatus(policy, statusKind, source, "", now)
		st.Path = m.path
		st.Review = review
		m.status = st
		m.lastFingerprint = fp
		m.fileAdopted = source == "file"
		return
	}

	switch {
	case source != "file":
		st := policyfiles.OpportunityStatus(m.active, rpc.OpportunityPolicyStatusDrift, "file", "policy file removed; last loaded settings stay in force", now)
		st.Path, st.Review = m.path, m.status.Review
		m.status = st
	case policy.PolicyVersion > m.active.PolicyVersion:
		m.active = policy
		st := policyfiles.OpportunityStatus(policy, rpc.OpportunityPolicyStatusActive, source, "", now)
		st.Path = m.path
		st.Review = review
		m.status = st
		m.lastFingerprint = fp
	case policy.PolicyVersion == m.active.PolicyVersion && policyfiles.SameEffective(policyfiles.EffectiveOpportunityFingerprint(policy), policyfiles.EffectiveOpportunityFingerprint(m.active)):
		m.active, m.lastFingerprint = policy, fp
		st := policyfiles.OpportunityStatus(m.active, m.status.Status, source, "", now)
		if st.Status == "" || st.Status == rpc.OpportunityPolicyStatusDrift || st.Status == rpc.OpportunityPolicyStatusError {
			st.Status = rpc.OpportunityPolicyStatusActive
		}
		st.Path = m.path
		st.Review = review
		m.status = st
	case policy.PolicyVersion <= m.active.PolicyVersion && fp.Key != m.lastFingerprint.Key:
		st := policyfiles.OpportunityStatus(m.active, rpc.OpportunityPolicyStatusDrift, source, "policy file changed without a higher policy_version", now)
		st.Path = m.path
		m.status = st
	}
}
