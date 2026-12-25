// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/sha256"
	"encoding/json"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// policyIdentity names the policy a snapshot was built under, or the one in
// force now.
type policyIdentity struct {
	id          string
	version     int
	fingerprint rpc.Fingerprint
	effective   rpc.Fingerprint
}

// samePolicyIdentity reports whether a stored snapshot was built under the
// policy in force, so that it may be served again. When either side carries an
// effective fingerprint it decides. Without one on both sides, only fields
// both sides carry can tell them apart.
func samePolicyIdentity(snap, current policyIdentity) bool {
	if snap.effective.Key != "" || current.effective.Key != "" {
		if snap.effective.Key != "" {
			return snap.id == current.id && policyfiles.SameEffective(snap.effective, current.effective)
		}
		// A legacy snapshot may be reused only against its exact validated provenance.
		return snap.id == current.id && snap.version == current.version && snap.fingerprint.Key != "" && snap.fingerprint == current.fingerprint
	}

	if snap.id != "" && current.id != "" && snap.id != current.id {
		return false
	}
	if snap.version != 0 && current.version != 0 && snap.version != current.version {
		return false
	}
	if snap.fingerprint.Key != "" && current.fingerprint.Key != "" && snap.fingerprint.Key != current.fingerprint.Key {
		return false
	}
	return true
}

// jsonContentDigest hashes v as JSON. It reports false when v cannot be
// encoded.
func jsonContentDigest(v any) ([sha256.Size]byte, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}
