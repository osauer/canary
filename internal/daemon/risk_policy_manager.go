// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// riskPolicyDefaultPath is where the operator's risk constitution lives.
// Deliberately not a config key in v1: the constitution is the authority
// over risk numbers, and making its own location configurable before the
// surface has burned in just adds a second thing to audit.
func riskPolicyDefaultPath() string { return config.PolicyDir() + "/risk-policy.toml" }

// riskPolicyManager mirrors protectionPolicyManager's load/drift semantics
// without a fallback constitution: a missing file is status "absent".
// Required capital choices remain unapproved until written by the operator.
// Optional settings have defaults; startup writes missing order limits into
// the file. Load or validation errors retain the last good policy and disclose
// the error. Order limits and the drawdown brake remain enforced by the order
// path, including refusal of risk additions on stale or missing capital evidence.
type riskPolicyManager struct {
	mu              sync.Mutex
	path            string
	reloadInterval  time.Duration
	now             func() time.Time
	active          *risk.Constitution
	status          string
	source          string
	message         string
	loadedAt        time.Time
	lastCheckedAt   time.Time
	lastFingerprint string
	// review is PolicyReviewUnreviewed while the file is Canary's
	// placeholder template.
	review       string
	onTransition func(prev, next string, c *risk.Constitution)
	// onRevision runs after a reload adopts a constitution with a new
	// fingerprint in place of an active one (not the first load).
	onRevision func(c *risk.Constitution)
	// fileMu serialises a reread with policy.cash.apply's write of the
	// constitution (cash_policy_handlers.go), so a reread that read the file
	// before a save can never publish it after the save and misreport the
	// saved file as drift. reload holds it over the read and the adoption.
	fileMu sync.Mutex
}

func (s *Server) installRiskPolicyManager() {
	if s == nil {
		return
	}
	m := newRiskPolicyManager(riskPolicyDefaultPath(), 30*time.Second, s.now)
	m.onTransition = func(prev, next string, c *risk.Constitution) {
		s.journalRiskPolicyTransition(prev, next, c)
		if next == rpc.RiskPolicyStatusActive {
			if err := s.policies.nudges.migratePolicyIdentity(c); err != nil {
				s.warnf("governance nudge identity migration: %v", err)
			}
		}
	}
	// A revised constitution gives the reconciliation report a new id (the
	// id pins the policy), so a clean report is judged again at once rather
	// than at the next statement ingest or the day's first account reading,
	// when recon status would read a bare evaluation_failed.
	m.onRevision = func(*risk.Constitution) { s.evaluateRiskPolicyV3Reconciliation() }
	// First reload is deferred until Start has bound SQLite authority. This
	// prevents construction-time policy transitions from leaking into the
	// sealed legacy JSONL journal before the daemon owns its state lock.
	s.policies.riskPolicies = m
}

func newRiskPolicyManager(path string, interval time.Duration, now func() time.Time) *riskPolicyManager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	return &riskPolicyManager{
		path:           stateio.ExpandUserPath(strings.TrimSpace(path)),
		reloadInterval: interval,
		now:            now,
		status:         rpc.RiskPolicyStatusAbsent,
	}
}

func (m *riskPolicyManager) Run(ctx context.Context, logf func(string, ...any)) {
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
			before := m.snapshot()
			m.reload()
			after := m.snapshot()
			if logf != nil && before.status != after.status {
				logf("risk policy status changed: %s -> %s", before.status, after.status)
			}
		}
	}
}

type riskPolicySnapshot struct {
	fingerprint    string
	reloadInterval time.Duration
	policy         *risk.Constitution
	status         string
	source         string
	path           string
	message        string
	review         string
	loadedAt       time.Time
	lastCheckedAt  time.Time
}

// snapshot returns the active constitution (nil when absent) plus manager
// provenance. Callers must treat the pointer as read-only.
func (m *riskPolicyManager) snapshot() riskPolicySnapshot {
	if m == nil {
		return riskPolicySnapshot{status: rpc.RiskPolicyStatusAbsent, message: "risk policy manager not installed"}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return riskPolicySnapshot{
		policy: m.active, status: m.status, source: m.source, path: m.path,
		fingerprint: m.lastFingerprint, reloadInterval: m.reloadInterval,
		message: m.message, review: m.review, loadedAt: m.loadedAt, lastCheckedAt: m.lastCheckedAt,
	}
}

func (m *riskPolicyManager) reload() {
	if m == nil {
		return
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	m.reloadHeld()
}

// reloadHeld is reload for a caller that already holds fileMu: the write
// path reloads the file it just wrote without releasing the lock.
func (m *riskPolicyManager) reloadHeld() {
	now := m.now().UTC()
	policy, review, err := m.loadPolicy()

	m.mu.Lock()
	prevStatus := m.status
	revised := false
	m.lastCheckedAt = now
	switch {
	case err != nil && errors.Is(err, os.ErrNotExist):
		// No file: absent is a first-class state, and a previously active
		// policy deliberately stays active — deleting the file is not a
		// sanctioned way to retire policy (that is a revision); the view
		// discloses the mismatch.
		m.status = rpc.RiskPolicyStatusAbsent
		m.source = "none"
		if m.active != nil {
			m.message = "risk policy file removed; last loaded policy stays active — restore the file or publish a revision"
		} else {
			m.message = "no risk policy file; every capital control is unapproved until one exists"
		}
	case err != nil:
		m.status = rpc.RiskPolicyStatusError
		m.message = err.Error()
		if m.active != nil {
			m.message += " (last good policy stays active)"
		}
	default:
		m.review = review
		fp := policy.FingerprintKey()
		switch {
		case m.active == nil, policy.PolicyVersion > m.active.PolicyVersion,
			policy.PolicyVersion == m.active.PolicyVersion && policy.EffectiveFingerprintKey() == m.active.EffectiveFingerprintKey():
			if m.active == nil || fp != m.lastFingerprint {
				m.loadedAt = now
				revised = m.active != nil
			}
			m.active = policy
			m.status = rpc.RiskPolicyStatusActive
			m.source = "file"
			m.message = ""
			m.lastFingerprint = fp
		default:
			m.status = rpc.RiskPolicyStatusDrift
			m.message = "risk policy file changed without a higher policy_version; bump policy_version to adopt the change"
		}
	}
	next, active := m.status, m.active
	m.mu.Unlock()

	if m.onTransition != nil && prevStatus != next {
		m.onTransition(prevStatus, next, active)
	}
	if m.onRevision != nil && revised {
		m.onRevision(active)
	}
}

func (m *riskPolicyManager) loadPolicy() (*risk.Constitution, string, error) {
	if strings.TrimSpace(m.path) == "" {
		return nil, "", os.ErrNotExist
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		return nil, "", err
	}
	var c risk.Constitution
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, "", fmt.Errorf("parse risk policy %s: %w", m.path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, "", fmt.Errorf("unknown risk policy key(s): %s", strings.Join(keys, ", "))
	}
	if err := c.Validate(); err != nil {
		return nil, "", err
	}
	if err := validateRegisterBuild(&c); err != nil {
		return nil, "", err
	}
	return &c, policyFileReview(data), nil
}

// validateRegisterBuild refuses a constitution that writes a register entry
// live on a compiled rule this build serves no rows for: a live entry either
// produces rows or the file does not load, and the last good policy stays
// (strategy-register.md, section 2).
func validateRegisterBuild(c *risk.Constitution) error {
	if c == nil || c.Mandate == nil {
		return nil
	}
	if refused := register.Refusals(c.Mandate.Register(), register.Catalogue()); len(refused) > 0 {
		return fmt.Errorf("risk policy refused: %s", strings.Join(refused, "; "))
	}
	return nil
}
