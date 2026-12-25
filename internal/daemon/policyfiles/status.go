// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func OpportunityStatus(p Opportunity, status, source, message string, at time.Time) rpc.OpportunityPolicyStatus {
	fp := OpportunityFingerprint(p)
	st := rpc.OpportunityPolicyStatus{
		Kind:                 OpportunityKind,
		Status:               status,
		PolicyID:             p.PolicyID,
		PolicyVersion:        p.PolicyVersion,
		Profile:              p.Profile,
		Fingerprint:          fp,
		EffectiveFingerprint: EffectiveOpportunityFingerprint(p),
		Diagnostics:          p.Diagnostics(),
		Source:               source,
		LoadedAt:             at,
		LastCheckedAt:        at,
		Message:              message,
	}
	if status == rpc.OpportunityPolicyStatusDrift || status == rpc.OpportunityPolicyStatusError {
		why := message
		if strings.TrimSpace(why) == "" {
			why = "opportunity policy is not safe for exercise preview or submit"
		}
		st.Blockers = []rpc.TradingBlocker{{
			Code:    "opportunity_policy_" + status,
			Message: why,
			Action:  "Fix the opportunity policy file and bump policy_version before preview or submit.",
		}}
	}
	if st.Message == "" {
		st.Message = diagnosticsMessage(p.Diagnostics())
	}
	return st
}

// ProtectionInForceNote says which policy keeps generating proposals
// while the file cannot be read.
func ProtectionInForceNote(fileAdopted bool) string {
	if fileAdopted {
		return "; the last good policy stays in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
	}
	return "; Canary's defaults stay in force for reduce-only proposals, and pre-authorised submission pauses until the file reads again"
}

func ProtectionStatus(p Protection, status, source, message string, at time.Time) rpc.ProtectionPolicyStatus {
	// A drifted or unreadable file pauses only what would act on its own:
	// pre-authorised submission. Reduce-only proposals keep flowing from the
	// policy in force and stay previewable and submittable by hand, so a broken
	// file never blocks an exit or a trim.
	return rpc.ProtectionPolicyStatus{
		Kind:                 protectionKind,
		Status:               status,
		PolicyID:             p.PolicyID,
		PolicyVersion:        p.PolicyVersion,
		Profile:              p.Profile,
		Fingerprint:          ProtectionFingerprint(p),
		EffectiveFingerprint: EffectiveProtectionFingerprint(p),
		Source:               source,
		LoadedAt:             at,
		LastCheckedAt:        at,
		Message:              message,
		AutomationPaused:     status == rpc.ProtectionPolicyStatusDrift || status == rpc.ProtectionPolicyStatusError,
	}
}

func diagnosticsMessage(diagnostics []rpc.PolicyDiagnostic) string {
	var messages []string
	for _, d := range diagnostics {
		messages = append(messages, d.Key+": "+d.Message)
	}
	return strings.Join(messages, "; ")
}

// RetiredRulebookNote is the status note for the retired keys a file
// carries, or "" when it carries none.
func RetiredRulebookNote(keys []string) string {
	return diagnosticsMessage(RetiredRulebookDiagnostics(keys))
}

func RulebookStatus(p risk.RulebookPolicy, status, source, path string, overrides []string, now time.Time) rpc.RulebookPolicyStatus {
	return rpc.RulebookPolicyStatus{
		Status: status, Source: source, Path: path,
		PolicyID: p.ID, PolicyVersion: p.Version,
		Fingerprint:          rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: p.FingerprintKey()},
		EffectiveFingerprint: rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: p.EffectiveFingerprintKey()},
		Overrides:            slices.Clone(overrides), CheckedAt: now,
	}
}
