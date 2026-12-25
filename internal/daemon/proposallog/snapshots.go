// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func OpportunitiesDigest(snap rpc.OpportunitySnapshot) ([sha256.Size]byte, bool) {
	snap.AsOf = time.Time{}
	return contentDigest(snap)
}

// OpportunitiesUsable reports whether snap carries generated
// opportunities worth preserving; blocker shells and never-generated
// snapshots regenerate instead.
func OpportunitiesUsable(snap rpc.OpportunitySnapshot) bool {
	return snap.Kind == rpc.OpportunitySnapshotKind && snap.Revision != "" && snap.Revision != "empty" && len(snap.Opportunities) > 0
}

func OpportunitiesUnderPolicy(snap rpc.OpportunitySnapshot, status rpc.OpportunityPolicyStatus) bool {
	return samePolicyIdentity(
		policyIdentity{snap.PolicyID, snap.PolicyVersion, snap.PolicyFingerprint, snap.EffectivePolicyFingerprint},
		policyIdentity{status.PolicyID, status.PolicyVersion, status.Fingerprint, status.EffectiveFingerprint},
	)
}

func OpportunitiesPersistable(snap rpc.OpportunitySnapshot) bool {
	return snap.Kind == rpc.OpportunitySnapshotKind && snap.Revision != "" && snap.Revision != "empty" && stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode).Concrete()
}

func EmptyOpportunities(now time.Time) rpc.OpportunitySnapshot {
	return rpc.OpportunitySnapshot{Kind: rpc.OpportunitySnapshotKind, SchemaVersion: rpc.OpportunitySnapshotSchemaVersion, AsOf: now, Revision: "empty", Opportunities: []rpc.Opportunity{}}
}

func ProposalsDigest(snap rpc.TradeProposalSnapshot) ([sha256.Size]byte, bool) {
	snap.AsOf = time.Time{}
	return contentDigest(snap)
}

func proposalsClean(snap rpc.TradeProposalSnapshot) bool {
	return snap.Kind == rpc.TradeProposalSnapshotKind &&
		snap.SchemaVersion == rpc.TradeProposalSnapshotSchemaVersion &&
		!snap.LoadedFromState && !snap.AsOf.IsZero() && snap.Revision == "empty" &&
		strings.TrimSpace(snap.AccountID) == "" && strings.TrimSpace(snap.AccountMode) == "" &&
		len(snap.Proposals) == 0
}

func opportunitiesClean(snap rpc.OpportunitySnapshot) bool {
	return snap.Kind == rpc.OpportunitySnapshotKind &&
		snap.SchemaVersion == rpc.OpportunitySnapshotSchemaVersion &&
		!snap.LoadedFromState && !snap.AsOf.IsZero() && snap.Revision == "empty" &&
		strings.TrimSpace(snap.AccountID) == "" && strings.TrimSpace(snap.AccountMode) == "" &&
		len(snap.Opportunities) == 0
}

func ProposalsValid(snap rpc.TradeProposalSnapshot) bool {
	if snap.LoadedFromState {
		return false
	}
	if proposalsClean(snap) {
		return true
	}
	if snap.Kind != rpc.TradeProposalSnapshotKind ||
		snap.SchemaVersion != rpc.TradeProposalSnapshotSchemaVersion ||
		snap.AsOf.IsZero() || !ProposalsPersistable(snap) {
		return false
	}
	// Each row carries its own revision (proposalRowRevision); only the
	// cash-sweep row shares the list's. A row is malformed without a key or
	// a revision, never for differing from the list.
	for _, proposal := range snap.Proposals {
		if strings.TrimSpace(proposal.Key) == "" || strings.TrimSpace(proposal.Revision) == "" {
			return false
		}
		if proposal.Bucket == rpc.TradeProposalBucketCashSweep && proposal.Revision != snap.Revision {
			return false
		}
	}
	return true
}

func opportunitiesValid(snap rpc.OpportunitySnapshot) bool {
	if snap.LoadedFromState {
		return false
	}
	if opportunitiesClean(snap) {
		return true
	}
	if snap.Kind != rpc.OpportunitySnapshotKind ||
		snap.SchemaVersion != rpc.OpportunitySnapshotSchemaVersion ||
		snap.AsOf.IsZero() || !OpportunitiesPersistable(snap) {
		return false
	}
	for _, opportunity := range snap.Opportunities {
		if strings.TrimSpace(opportunity.Key) == "" || opportunity.Revision != snap.Revision {
			return false
		}
	}
	return true
}

func ProposalsUsable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Kind == rpc.TradeProposalSnapshotKind && snap.Revision != "" && snap.Revision != "empty" && len(snap.Proposals) > 0
}

// ProposalsPersistable reports whether snap is a generated,
// concretely scoped snapshot (including a legitimate zero-proposal
// generation) rather than a transient error/unscoped shell. Only these
// are written to disk; see replaceSnapshot.
func ProposalsPersistable(snap rpc.TradeProposalSnapshot) bool {
	return snap.Revision != "" && snap.Revision != "empty" &&
		stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode).Concrete()
}

func ProposalsUnderPolicy(snap rpc.TradeProposalSnapshot, status rpc.ProtectionPolicyStatus) bool {
	return samePolicyIdentity(
		policyIdentity{snap.PolicyID, snap.PolicyVersion, snap.PolicyFingerprint, snap.EffectivePolicyFingerprint},
		policyIdentity{status.PolicyID, status.PolicyVersion, status.Fingerprint, status.EffectiveFingerprint},
	)
}

func EmptyProposals(now time.Time) rpc.TradeProposalSnapshot {
	return rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion, AsOf: now, Revision: "empty", Proposals: []rpc.TradeProposal{}}
}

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

// contentDigest hashes v as JSON. It reports false when v cannot be
// encoded.
func contentDigest(v any) ([sha256.Size]byte, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}
