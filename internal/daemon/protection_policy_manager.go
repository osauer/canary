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

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

type protectionPolicyManager struct {
	mu              sync.Mutex
	path            string
	hotReload       bool
	reloadInterval  time.Duration
	now             func() time.Time
	active          policyfiles.Protection
	status          rpc.ProtectionPolicyStatus
	lastFingerprint rpc.Fingerprint
	// fileAdopted says the policy in force came from a valid read of the
	// owner's file. Until one lands (absent file, or a file broken since
	// start) the next valid file is adopted whatever its policy_version, so a
	// repaired file is never held back as drift behind the embedded default.
	fileAdopted bool
	// fileMu serialises a reread with policy.cash.apply's write, so a reread
	// that read the file before a save can never publish it after the save
	// and misreport the saved file as drift.
	fileMu sync.Mutex
}

func (s *Server) installProtectionPolicyManager() {
	if s == nil || s.cfg == nil {
		return
	}
	cfg := s.cfg.AutoTrade.WithDefaults()
	pm := newProtectionPolicyManager(cfg.PolicyFile, cfg.HotReloadEnabled(), cfg.ReloadIntervalDuration(), s.now)
	pm.reload()
	s.policies.protectionPolicies = pm
}

func newProtectionPolicyManager(path string, hotReload bool, interval time.Duration, now func() time.Time) *protectionPolicyManager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &protectionPolicyManager{
		path:           stateio.ExpandUserPath(strings.TrimSpace(path)),
		hotReload:      hotReload,
		reloadInterval: interval,
		now:            now,
	}
}

func (m *protectionPolicyManager) Run(ctx context.Context, logf func(string, ...any)) {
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
				logf("protection policy status changed: %s -> %s", before.Status, after.Status)
			}
		}
	}
}

func (m *protectionPolicyManager) Active() (policyfiles.Protection, rpc.ProtectionPolicyStatus) {
	if m == nil {
		p := policyfiles.DefaultProtection()
		return p, protectionPolicyStatus(p, rpc.ProtectionPolicyStatusDefault, "", "", time.Now().UTC())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active, m.status
}

func (m *protectionPolicyManager) Status() rpc.ProtectionPolicyStatus {
	_, st := m.Active()
	return st
}

func (m *protectionPolicyManager) reload() {
	if m == nil {
		return
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	m.reloadHeld()
}

// adoptedFromFile reports whether the policy in force came from the file.
func (m *protectionPolicyManager) adoptedFromFile() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fileAdopted
}

// reloadHeld rereads the file; the caller holds fileMu.
func (m *protectionPolicyManager) reloadHeld() {
	now := time.Now().UTC()
	if m.now != nil {
		now = m.now().UTC()
	}
	read, err := m.loadPolicy()
	if err != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active.PolicyID == "" {
			m.active = policyfiles.DefaultProtection()
			m.lastFingerprint = policyfiles.ProtectionFingerprint(m.active)
		}
		// The policy in force keeps generating reduce-only proposals: a broken
		// file never blocks exits or trims. Only pre-authorised submission
		// pauses until the file reads again.
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusError, read.source, err.Error()+protectionPolicyInForceNote(m.fileAdopted), now)
		st.Path = m.path
		st.Review = m.status.Review
		m.status = st
		return
	}
	policy, source := read.policy, read.source
	fp := policyfiles.ProtectionFingerprint(policy)

	m.mu.Lock()
	defer m.mu.Unlock()
	adopt := func(statusKind string) {
		m.active = policy
		st := protectionPolicyStatus(policy, statusKind, source, policyfiles.RetiredProtectionNote(read.retired), now)
		st.Path = m.path
		st.Review = read.review
		m.status = st
		m.lastFingerprint = fp
		m.fileAdopted = source == "file"
	}
	if m.active.PolicyID == "" || !m.fileAdopted {
		// First load, or nothing adopted from a file yet: a valid file is
		// adopted whatever its version, and an absent file is the default.
		statusKind := rpc.ProtectionPolicyStatusActive
		if source == "embedded-default" {
			statusKind = rpc.ProtectionPolicyStatusDefault
		}
		adopt(statusKind)
		return
	}

	switch {
	case source == "embedded-default":
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusDrift, source, "the policy file was removed; the last policy read from it stays in force for proposals, and pre-authorised submission pauses until the file returns or the daemon restarts", now)
		st.Path = m.path
		m.status = st
	case policy.PolicyVersion > m.active.PolicyVersion:
		adopt(rpc.ProtectionPolicyStatusActive)
	case source == "file" && policy.PolicyVersion == m.active.PolicyVersion && policyfiles.SameEffective(policyfiles.EffectiveProtectionFingerprint(policy), policyfiles.EffectiveProtectionFingerprint(m.active)):
		m.active, m.lastFingerprint = policy, fp
		st := protectionPolicyStatus(m.active, m.status.Status, source, policyfiles.RetiredProtectionNote(read.retired), now)
		if st.Status == "" || st.Status == rpc.ProtectionPolicyStatusDrift || st.Status == rpc.ProtectionPolicyStatusError {
			st.Status = rpc.ProtectionPolicyStatusActive
		}
		st.Path = m.path
		st.Review = read.review
		m.status = st
	case policy.PolicyVersion <= m.active.PolicyVersion && fp.Key != m.lastFingerprint.Key:
		st := protectionPolicyStatus(m.active, rpc.ProtectionPolicyStatusDrift, source, "policy file changed without a higher policy_version; the policy in force keeps generating reduce-only proposals, and pre-authorised submission pauses until policy_version is raised", now)
		st.Path = m.path
		st.Review = m.status.Review
		m.status = st
	}
}

// protectionPolicyInForceNote says which policy keeps generating proposals
// while the file cannot be read.
func protectionPolicyInForceNote(fileAdopted bool) string {
	if fileAdopted {
		return "; the last good policy stays in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
	}
	return "; Canary's defaults stay in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
}

// protectionPolicyRead is one read of the owner's file: the policy, where it
// came from, and the retired keys it still carries.
type protectionPolicyRead struct {
	policy  policyfiles.Protection
	source  string
	retired []string
	review  string
}

func (m *protectionPolicyManager) loadPolicy() (protectionPolicyRead, error) {
	if m == nil || strings.TrimSpace(m.path) == "" {
		p := policyfiles.DefaultProtection()
		return protectionPolicyRead{policy: p, source: "embedded-default"}, policyfiles.ValidateProtection(p)
	}
	data, err := os.ReadFile(m.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p := policyfiles.DefaultProtection()
			return protectionPolicyRead{policy: p, source: "embedded-default"}, policyfiles.ValidateProtection(p)
		}
		return protectionPolicyRead{source: "file"}, fmt.Errorf("read protection policy %s: %w", m.path, err)
	}
	p, retired, err := policyfiles.ParseProtection(data)
	if err != nil {
		return protectionPolicyRead{source: "file"}, fmt.Errorf("protection policy %s: %w", m.path, err)
	}
	return protectionPolicyRead{policy: p, source: "file", retired: retired, review: policyfiles.FileReview(data)}, nil
}

func protectionPolicyStatus(p policyfiles.Protection, status, source, message string, at time.Time) rpc.ProtectionPolicyStatus {
	// A drifted or unreadable file pauses only what would act on its own:
	// pre-authorised submission. Reduce-only proposals keep flowing from the
	// policy in force and stay previewable and submittable by hand, so a broken
	// file never blocks an exit or a trim.
	return rpc.ProtectionPolicyStatus{
		Kind:                 policyfiles.ProtectionKind,
		Status:               status,
		PolicyID:             p.PolicyID,
		PolicyVersion:        p.PolicyVersion,
		Profile:              p.Profile,
		Fingerprint:          policyfiles.ProtectionFingerprint(p),
		EffectiveFingerprint: policyfiles.EffectiveProtectionFingerprint(p),
		Source:               source,
		LoadedAt:             at,
		LastCheckedAt:        at,
		Message:              message,
		AutomationPaused:     status == rpc.ProtectionPolicyStatusDrift || status == rpc.ProtectionPolicyStatusError,
	}
}
