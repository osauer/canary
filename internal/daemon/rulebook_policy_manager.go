// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func policyDiagnosticsMessage(diagnostics []rpc.PolicyDiagnostic) string {
	var messages []string
	for _, d := range diagnostics {
		messages = append(messages, d.Key+": "+d.Message)
	}
	return strings.Join(messages, "; ")
}

// rulebookPolicyManager owns the Rulebook policy in force. The owner's file
// overrides any subset of the compiled baseline; absent keys keep it. Like the
// protection policy, an edit takes effect only with a higher policy_version,
// and an unreadable or invalid file never replaces the policy in force: the
// status says what happened and the previous thresholds keep evaluating.
type rulebookPolicyManager struct {
	mu             sync.Mutex
	path           string
	reloadInterval time.Duration
	now            func() time.Time
	active         risk.RulebookPolicy
	status         rpc.RulebookPolicyStatus
	loaded         bool
	// onTransition journals status changes; the daemon wires it to the
	// governance event log.
	onTransition func(prev, next rpc.RulebookPolicyStatus)
}

func (s *Server) installRulebookPolicyManager() {
	if s == nil {
		return
	}
	path := config.DefaultRulebookPolicyFile()
	if s.cfg != nil {
		path = s.cfg.Rulebook.PolicyFilePath()
	}
	m := newRulebookPolicyManager(path, 30*time.Second, s.now)
	m.onTransition = s.journalRulebookPolicyTransition
	m.reload()
	s.policies.rulebookPolicies = m
}

func newRulebookPolicyManager(path string, interval time.Duration, now func() time.Time) *rulebookPolicyManager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &rulebookPolicyManager{path: stateio.ExpandUserPath(strings.TrimSpace(path)), reloadInterval: interval, now: now}
}

// rulebookPolicy returns the Rulebook policy in force. A daemon without the
// manager (tests, tools) runs the compiled baseline.
func (s *Server) rulebookPolicy() risk.RulebookPolicy {
	if s == nil || s.policies.rulebookPolicies == nil {
		return risk.DefaultRulebookPolicy()
	}
	p, _ := s.policies.rulebookPolicies.Active()
	return p
}

// rulebookPolicy returns the Rulebook policy in force for the engine's
// server, or the compiled baseline for an engine built without one.
func (e *proposalEngine) rulebookPolicy() risk.RulebookPolicy {
	if e == nil {
		return risk.DefaultRulebookPolicy()
	}
	return e.server.rulebookPolicy()
}

// activeRulebookPolicy returns the policy in force and its status from one
// read, so a result never pairs thresholds with another policy's status.
func (s *Server) activeRulebookPolicy() (risk.RulebookPolicy, rpc.RulebookPolicyStatus) {
	if s == nil || s.policies.rulebookPolicies == nil {
		p := risk.DefaultRulebookPolicy()
		return p, rulebookPolicyStatusFor(p, rpc.RulebookPolicyStatusDefault, policyfiles.RulebookSourceDefault, "", nil, time.Time{})
	}
	return s.policies.rulebookPolicies.Active()
}

func (m *rulebookPolicyManager) Run(ctx context.Context, logf func(string, ...any)) {
	if m == nil {
		return
	}
	t := time.NewTicker(m.reloadInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, before := m.Active()
			m.reload()
			_, after := m.Active()
			if logf != nil && (before.Status != after.Status || before.Fingerprint.Key != after.Fingerprint.Key) {
				logf("rulebook policy %s -> %s (%s v%d)", before.Status, after.Status, after.PolicyID, after.PolicyVersion)
			}
		}
	}
}

// ownerFileUnreadable reports a policy file that cannot be read while no file
// of the owner's was ever adopted: the limits in force are the compiled
// baseline, not the owner's, and a gate that spends against them refuses.
func (m *rulebookPolicyManager) ownerFileUnreadable() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status.Status == rpc.RulebookPolicyStatusError && m.status.Source == policyfiles.RulebookSourceDefault
}

// Active returns the policy in force and its status. Both are copies.
func (m *rulebookPolicyManager) Active() (risk.RulebookPolicy, rpc.RulebookPolicyStatus) {
	if m == nil {
		p := risk.DefaultRulebookPolicy()
		return p, rulebookPolicyStatusFor(p, rpc.RulebookPolicyStatusDefault, policyfiles.RulebookSourceDefault, "", nil, time.Time{})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.active
	p.Modes = maps.Clone(m.active.Modes)
	p.HedgeSymbols = slices.Clone(m.active.HedgeSymbols)
	st := m.status
	st.Overrides = slices.Clone(m.status.Overrides)
	st.Missing = slices.Clone(m.status.Missing)
	st.Diagnostics = slices.Clone(m.status.Diagnostics)
	return p, st
}

func (m *rulebookPolicyManager) reload() {
	if m == nil {
		return
	}
	now := time.Now().UTC()
	if m.now != nil {
		now = m.now().UTC()
	}
	read, err := policyfiles.LoadRulebook(m.path)

	m.mu.Lock()
	prev := m.status
	switch {
	case err != nil:
		if !m.loaded {
			m.active, m.loaded = risk.DefaultRulebookPolicy(), true
			prev = rpc.RulebookPolicyStatus{}
		}
		m.status = rulebookPolicyStatusFor(m.active, rpc.RulebookPolicyStatusError, m.status.Source, m.path, m.status.Overrides, now)
		if m.status.Source == "" {
			m.status.Source = policyfiles.RulebookSourceDefault
		}
		m.status.Message = err.Error() + "; the previous policy stays in force"
		if m.status.Source == policyfiles.RulebookSourceDefault {
			m.status.Message = err.Error() + "; only the compiled baseline is in force, so option buys are refused until the file reads"
		}
	case !m.loaded:
		m.adopt(read, now)
		prev = rpc.RulebookPolicyStatus{}
	case read.Source == policyfiles.RulebookSourceDefault && m.status.Source == policyfiles.RulebookSourceFile:
		// A removed file does not silently loosen or tighten the limits in
		// force: the owner restarts the daemon to return to the baseline.
		m.status = rulebookPolicyStatusFor(m.active, rpc.RulebookPolicyStatusDrift, policyfiles.RulebookSourceFile, m.path, m.status.Overrides, now)
		m.status.Message = "the policy file was removed; restart the daemon to return to the compiled baseline"
	case read.Source == policyfiles.RulebookSourceFile && m.status.Source == policyfiles.RulebookSourceDefault,
		read.Policy.Version > m.active.Version:
		// The first file replaces the baseline whatever its version; later
		// edits need a higher policy_version.
		m.adopt(read, now)
	case read.Policy.Version == m.active.Version && read.Policy.EffectiveFingerprintKey() == m.active.EffectiveFingerprintKey():
		m.active = read.Policy
		st := rulebookPolicyStatusFor(m.active, rpc.RulebookPolicyStatusActive, read.Source, m.path, read.Overrides, now)
		if read.Source == policyfiles.RulebookSourceDefault {
			st.Status = rpc.RulebookPolicyStatusDefault
		}
		st.LoadedAt = m.status.LoadedAt
		st.Message = retiredRulebookKeysNote(read.Retired)
		st.Diagnostics = policyfiles.RetiredRulebookDiagnostics(read.Retired)
		st.Missing, st.Review = slices.Clone(read.Missing), read.Review
		m.status = st
	default:
		m.status = rulebookPolicyStatusFor(m.active, rpc.RulebookPolicyStatusDrift, m.status.Source, m.path, m.status.Overrides, now)
		m.status.Message = fmt.Sprintf("the policy file changed without a higher policy_version (in force: v%d); raise policy_version to apply it", m.active.Version)
	}
	next := m.status
	notify := m.onTransition
	m.mu.Unlock()

	if notify != nil && (prev.Status != next.Status || prev.Fingerprint.Key != next.Fingerprint.Key) {
		notify(prev, next)
	}
}

// adopt puts a validated policy in force. The caller holds m.mu.
func (m *rulebookPolicyManager) adopt(read policyfiles.RulebookRead, now time.Time) {
	m.active, m.loaded = read.Policy, true
	status := rpc.RulebookPolicyStatusActive
	if read.Source == policyfiles.RulebookSourceDefault {
		status = rpc.RulebookPolicyStatusDefault
	}
	m.status = rulebookPolicyStatusFor(read.Policy, status, read.Source, m.path, read.Overrides, now)
	m.status.LoadedAt = now
	m.status.Message = retiredRulebookKeysNote(read.Retired)
	m.status.Diagnostics = policyfiles.RetiredRulebookDiagnostics(read.Retired)
	m.status.Missing, m.status.Review = slices.Clone(read.Missing), read.Review
}

// retiredRulebookKeysNote is the status note for the retired keys a file
// carries, or "" when it carries none.
func retiredRulebookKeysNote(keys []string) string {
	return policyDiagnosticsMessage(policyfiles.RetiredRulebookDiagnostics(keys))
}

func rulebookPolicyStatusFor(p risk.RulebookPolicy, status, source, path string, overrides []string, now time.Time) rpc.RulebookPolicyStatus {
	return rpc.RulebookPolicyStatus{
		Status: status, Source: source, Path: path,
		PolicyID: p.ID, PolicyVersion: p.Version,
		Fingerprint:          rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: p.FingerprintKey()},
		EffectiveFingerprint: rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: p.EffectiveFingerprintKey()},
		Overrides:            slices.Clone(overrides), CheckedAt: now,
	}
}

// journalRulebookPolicyTransition records which thresholds took effect, so a
// verdict can be traced to the policy that produced it after the file moves on.
func (s *Server) journalRulebookPolicyTransition(prev, next rpc.RulebookPolicyStatus) {
	if s == nil || s.policies.riskCapital == nil {
		return
	}
	entry := map[string]any{
		"version": 1, "at": time.Now().UTC(), "kind": "rulebook_policy_status",
		"from": prev.Status, "to": next.Status, "source": next.Source,
		"policy_id": next.PolicyID, "policy_version": next.PolicyVersion,
		"fingerprint_version": next.Fingerprint.Version, "policy_fingerprint": next.Fingerprint.Key,
		"overrides": next.Overrides,
	}
	if next.Message != "" {
		entry["message"] = next.Message
	}
	_ = s.policies.riskCapital.RecordDeskGovernanceEvent(entry)
}
