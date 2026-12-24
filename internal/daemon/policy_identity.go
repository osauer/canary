// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/osauer/canary/v5/internal/rpc"
)

func effectiveOpportunityPolicy(p opportunityPolicy) rpc.Fingerprint {
	p.Kind, p.SchemaVersion, p.PolicyVersion, p.Profile = opportunityPolicyKind, 0, 0, ""
	p.Authority.ExerciseReduceOnly = false            // retired; code owns close/reduce-only
	p.Buckets.OptionExercise.AllowNoOptionBid = false // retired; a bid is required
	p.Add = opportunityAddPolicy{}                    // picks suggestions; no exercise authority
	return effectivePolicyFingerprint(p)
}

func effectiveProtectionPolicy(p protectionPolicy) rpc.Fingerprint {
	// Profile is display text; no evaluator or grant reader consumes it.
	// Every authority field, including pre-authorised buckets, stays in the key.
	p.Kind, p.SchemaVersion, p.PolicyVersion, p.Profile = protectionPolicyKind, 0, 0, ""
	return effectivePolicyFingerprint(p)
}

func effectivePolicyFingerprint(policy any) rpc.Fingerprint {
	raw, err := json.Marshal(policy)
	if err != nil {
		return rpc.Fingerprint{} // invalid data is never an equivalence proof
	}
	sum := sha256.Sum256(raw)
	return rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: "sha256:" + hex.EncodeToString(sum[:])}
}

func sameEffectivePolicy(a, b rpc.Fingerprint) bool {
	return a.Version == rpc.EffectivePolicyFingerprintVersion && a.Key != "" && a == b
}
