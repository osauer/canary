// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// OverrideRecord is one override, active or expired, as journaled.
type OverrideRecord struct {
	ID                string    `json:"id"`
	Control           string    `json:"control"`
	Reason            string    `json:"reason"`
	GrantedAt         time.Time `json:"granted_at"`
	ExpiresAt         time.Time `json:"expires_at"`
	PolicyFingerprint string    `json:"policy_fingerprint,omitempty"`
	Active            bool      `json:"active"`
	// GrantedFrom is "console" for an override granted on the owner's
	// device from Desk's console (desk.override.confirm), with the
	// credential Canary verified (Verified) and the terms it signed
	// (TermsID); empty for one granted from a terminal.
	GrantedFrom string `json:"granted_from,omitempty"`
	Verified    string `json:"verified,omitempty"`
	TermsID     string `json:"terms_id,omitempty"`
}

// RiskPolicyWriteResult acknowledges one governance write.
type RiskPolicyWriteResult struct {
	OK       bool            `json:"ok"`
	At       time.Time       `json:"at"`
	Message  string          `json:"message,omitempty"`
	Override *OverrideRecord `json:"override,omitempty"`
}
