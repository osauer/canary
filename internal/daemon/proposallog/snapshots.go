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

// ProposalsIdlePersistInterval bounds how far the stored proposals may lag the
// served ones. What ProposalsDigest covers is saved at once; a refresh that
// moved only clocks, marks and re-measured figures is saved on this slower
// pace. A start after a crash therefore shows such figures up to one interval
// older than the crash, under their own time and marked as loaded, until the
// first refresh. Nothing is previewed, sent or repriced on a loaded snapshot.
const ProposalsIdlePersistInterval = time.Hour

// ProposalsDigest identifies what must be stored the moment it changes: what
// the first refresh after a restart carries forward from the stored copy, and
// the states a reader is shown before it.
//
// Carried forward are the list and row revisions with the policy they stand
// under, each row's quantity and holding, a profit trail's high-water mark
// with the cost and count it was recorded against, an exit's economic role,
// and a mandate row's cut: its place, size, phase, session and episode, from
// which the next sizing is damped and a held row rebuilt. A field a refresh
// reads from the previous snapshot belongs here: left out, a restart after a
// crash would continue from an older value, and a trail would sell later than
// it should. A daemon that stops in order saves the last served snapshot
// whole, so only a crash meets the interval at all.
//
// Two fields are left out though they are no figures: how many verdicts in a
// row read over, which rises for as long as a breach stands, and why a cut is
// held, a text that can tell the verdict's clock or age. A start counts the
// verdicts and words the hold anew. That a batch began, and that a cut is held,
// is covered.
func ProposalsDigest(snap rpc.TradeProposalSnapshot) ([sha256.Size]byte, bool) {
	type trail struct {
		HighWater, Cost *float64
		Units           int
		Role            string
	}
	type cut struct {
		Rank, BatchRows, Units, Lot                    int
		Phase, Session, Episode, Sleeve, VerdictStatus string
		Held                                           bool
	}
	type row struct {
		Key, Revision, State, Bucket, CoveredBy string
		Action, PositionEffect                  string
		ConID, Quantity                         int
		PositionQuantity                        float64
		Exit, Unit                              *trail
		Cut                                     *cut
		Blockers                                []string
	}
	type source struct{ Source, Status, RefreshState string }
	type mandate struct {
		State, VerdictStatus, Episode string
		Rows, Withdrawn               int
		Held, TargetReached           bool
	}
	codes := func(blockers []rpc.TradingBlocker) (out []string) {
		for _, b := range blockers {
			out = append(out, b.Code)
		}
		return out
	}
	kept := struct {
		Kind, SchemaVersion, Revision, EffectiveRevision string
		Broker, AccountID, AccountMode, PolicyID         string
		PolicyVersion                                    int
		PolicyFingerprint, EffectivePolicyFingerprint    rpc.Fingerprint
		Blockers                                         []string
		Rows                                             []row
		Sources                                          []source
		Mandate                                          *mandate
	}{
		Kind: snap.Kind, SchemaVersion: snap.SchemaVersion, Revision: snap.Revision, EffectiveRevision: snap.EffectiveRevision,
		Broker: snap.Broker, AccountID: snap.AccountID, AccountMode: snap.AccountMode,
		PolicyID: snap.PolicyID, PolicyVersion: snap.PolicyVersion,
		PolicyFingerprint: snap.PolicyFingerprint, EffectivePolicyFingerprint: snap.EffectivePolicyFingerprint,
		Blockers: codes(snap.Blockers),
	}
	for _, p := range snap.Proposals {
		r := row{Key: p.Key, Revision: p.Revision, State: p.State, Bucket: p.Bucket, CoveredBy: p.CoveredBy,
			Action: p.Action, PositionEffect: p.PositionEffect,
			ConID: p.Contract.ConID, Quantity: p.Quantity, PositionQuantity: p.PositionQuantity, Blockers: codes(p.Blockers)}
		if m := p.Mandate; m != nil {
			r.Cut = &cut{Rank: m.Rank, BatchRows: m.BatchRows, Units: m.Units, Lot: m.Lot, Phase: m.Phase, Session: m.Session,
				Episode: m.Episode, Sleeve: m.Sleeve, VerdictStatus: m.VerdictStatus, Held: m.Held}
		}
		if x := p.OptionExit; x != nil {
			r.Exit = &trail{HighWater: x.HighWaterPerShare, Cost: x.CostBasisPremium, Role: x.EconomicRole}
		}
		if u := p.Unit; u != nil {
			r.Unit = &trail{HighWater: u.HighWaterPerShare, Cost: &u.CostPerShare, Units: u.Units}
		}
		kept.Rows = append(kept.Rows, r)
	}
	if snap.MarketEvents != nil {
		for _, h := range snap.MarketEvents.SourceHealth {
			kept.Sources = append(kept.Sources, source{h.Source, h.Status, h.RefreshState})
		}
	}
	if m := snap.MandateReduction; m != nil {
		kept.Mandate = &mandate{State: m.State, VerdictStatus: m.VerdictStatus, Episode: m.Episode,
			Rows: m.Rows, Withdrawn: m.Withdrawn, Held: m.Held, TargetReached: m.TargetReached}
	}
	return contentDigest(kept)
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
