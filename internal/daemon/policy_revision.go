// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Existing public revisions carry vetoes, receipts and reviewed preparations.
// Reuse one only when current settings/evidence prove equivalence. A legacy
// mapping additionally requires the exact old provenance and old hash. Persist
// the effective revision in the same snapshot so this proof survives restart.
func retainedPolicyRevision(effective, legacy, previous, previousEffective string, sameCurrent, exactLegacy bool) string {
	if previous != "" && ((sameCurrent && previousEffective == effective) || (exactLegacy && previousEffective == "" && previous == legacy)) {
		return previous
	}
	return effective
}

func proposalPolicyRevision(previous rpc.TradeProposalSnapshot, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, rows []rpc.TradeProposal) (string, string) {
	effective := proposalrow.ListRevision(status.EffectiveFingerprint, sources, scope, rows)
	legacySources := sources
	legacySources.EffectiveRulebook = rpc.Fingerprint{}
	legacy := proposalrow.RankedListRevision(status.Fingerprint, legacySources, scope, rows)
	scoped := previous.Kind == rpc.TradeProposalSnapshotKind && sameBrokerScope(stateio.RecordScope(previous.Broker, previous.AccountID, previous.AccountMode), scope) && previous.PolicyID == status.PolicyID
	current := scoped && policyfiles.SameEffective(previous.EffectivePolicyFingerprint, status.EffectiveFingerprint)
	exactLegacy := scoped && previous.EffectivePolicyFingerprint.Key == "" && previous.PolicyVersion == status.PolicyVersion && previous.PolicyFingerprint.Key != "" && previous.PolicyFingerprint == status.Fingerprint
	previousEffective := previous.EffectiveRevision
	if current && previousEffective != effective && previousEffective == proposalrow.RankedListRevision(status.EffectiveFingerprint, sources, scope, previous.Proposals) {
		// An older build bound the ranking too. Its rows, by key, are compared.
		previousEffective = proposalrow.ListRevision(status.EffectiveFingerprint, sources, scope, previous.Proposals)
	}
	revision := retainedPolicyRevision(effective, legacy, previous.Revision, previousEffective, current, exactLegacy)
	if scoped && previous.Revision != "" && previousEffective != effective && revision != previous.Revision &&
		(hasCashSweepProposal(previous.Proposals) || hasCashSweepProposal(rows)) {
		// A sweep may disappear after filling, then recur with the same bill
		// and capped units. Chain semantic transitions to the persisted prior
		// revision so that a new episode never reuses an old terminal record.
		// Equivalent order terms still retain their revision and veto window.
		envelope, _ := json.Marshal([]string{"cash-sweep-episode-v1", previous.Revision, effective})
		sum := sha256.Sum256(envelope)
		revision = "sha256:" + hex.EncodeToString(sum[:])
	}
	return revision, effective
}

func hasCashSweepProposal(rows []rpc.TradeProposal) bool {
	for _, row := range rows {
		if row.Bucket == rpc.TradeProposalBucketCashSweep {
			return true
		}
	}
	return false
}

func opportunityPolicyRevision(previous rpc.OpportunitySnapshot, status rpc.OpportunityPolicyStatus, sources rpc.OpportunitySourceFingerprints, scope stateio.BrokerScope, rows []rpc.Opportunity) (string, string) {
	effective := opportunityRevision(status.EffectiveFingerprint, sources, scope, rows)
	legacy := opportunityRevision(status.Fingerprint, sources, scope, rows)
	scoped := previous.Kind == rpc.OpportunitySnapshotKind && sameBrokerScope(stateio.RecordScope(previous.Broker, previous.AccountID, previous.AccountMode), scope) && previous.PolicyID == status.PolicyID
	current := scoped && policyfiles.SameEffective(previous.EffectivePolicyFingerprint, status.EffectiveFingerprint)
	exactLegacy := scoped && previous.EffectivePolicyFingerprint.Key == "" && previous.PolicyVersion == status.PolicyVersion && previous.PolicyFingerprint.Key != "" && previous.PolicyFingerprint == status.Fingerprint
	return retainedPolicyRevision(effective, legacy, previous.Revision, previous.EffectiveRevision, current, exactLegacy), effective
}
