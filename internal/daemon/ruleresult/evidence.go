// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ruleresult

import (
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/rpc"
)

// TerminalAuthority is the minimum exact-contract linkage a
// rule transition needs to name the accepted terminal/non-reporting authority
// it consumed. Human-facing issuer text and source-document references remain
// on the live RulesResult; immutable transition evidence carries only typed
// identities, revisions, timestamps, and fingerprints.
type TerminalAuthority struct {
	ContractConID        int       `json:"contract_con_id"`
	AuthorityRevision    int64     `json:"authority_revision"`
	AuthorityFingerprint string    `json:"authority_fingerprint"`
	AuthorityBinding     string    `json:"authority_binding"`
	AuthorityReviewedAt  time.Time `json:"authority_reviewed_at"`
	VerifiedAt           time.Time `json:"verified_at"`
	RevalidateAfter      time.Time `json:"revalidate_after"`
	Classification       string    `json:"classification"`
}

// IdentityAuthority links an accepted broker-nonissuer proof to
// its exact append-only observation and state revision without exposing the
// held contract identifier.
type IdentityAuthority struct {
	AuthorityRevision    int64     `json:"authority_revision"`
	AuthorityFingerprint string    `json:"authority_fingerprint"`
	ObservationID        string    `json:"observation_id"`
	AuthorityBinding     string    `json:"authority_binding"`
	ObservedAt           time.Time `json:"observed_at"`
	Outcome              string    `json:"outcome"`
}

// IdentityAuthorities lists the accepted broker proofs that a held name has no
// issuer to report earnings, one per revision; conflicting ones are left out.
func IdentityAuthorities(res *rpc.RulesResult) []IdentityAuthority {
	out := make([]IdentityAuthority, 0)
	if res == nil || res.AsOf.IsZero() {
		return out
	}
	type candidate struct {
		symbol    string
		authority IdentityAuthority
	}
	candidates := make([]candidate, 0, len(res.Earnings))
	receipts := make(map[string]candidate)
	conflictedReceipts := make(map[string]bool)
	for _, info := range res.Earnings {
		if !earnings.ValidBrokerEarningsAuthority(info, res.AsOf.UTC()) {
			continue
		}
		identity := info.Identity
		authority := IdentityAuthority{
			AuthorityRevision: identity.AuthorityRevision, AuthorityFingerprint: identity.AuthorityFingerprint,
			ObservationID: identity.ObservationID, AuthorityBinding: identity.AuthorityBinding,
			ObservedAt: identity.ProofObservedAt.UTC(), Outcome: identity.ProofOutcome,
		}
		item := candidate{symbol: info.Symbol, authority: authority}
		if previous, exists := receipts[authority.ObservationID]; exists && previous != item {
			conflictedReceipts[authority.ObservationID] = true
		}
		receipts[authority.ObservationID] = item
		candidates = append(candidates, item)
	}

	byRevision := make(map[int64]IdentityAuthority)
	conflicted := make(map[int64]bool)
	for _, item := range candidates {
		authority := item.authority
		if conflictedReceipts[authority.ObservationID] || conflicted[authority.AuthorityRevision] {
			continue
		}
		if previous, exists := byRevision[authority.AuthorityRevision]; exists && previous != authority {
			delete(byRevision, authority.AuthorityRevision)
			conflicted[authority.AuthorityRevision] = true
			continue
		}
		byRevision[authority.AuthorityRevision] = authority
	}
	for _, authority := range byRevision {
		out = append(out, authority)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AuthorityRevision != out[j].AuthorityRevision {
			return out[i].AuthorityRevision < out[j].AuthorityRevision
		}
		return out[i].AuthorityFingerprint < out[j].AuthorityFingerprint
	})
	return out
}

// TerminalAuthorities lists the accepted reviews that a held contract's issuer
// no longer reports, one per contract; conflicting ones are left out.
func TerminalAuthorities(res *rpc.RulesResult) []TerminalAuthority {
	// A non-nil empty slice deliberately serializes as [] on every transition:
	// omission must not be mistaken for a writer-version or ingest failure.
	out := make([]TerminalAuthority, 0)
	if res == nil || res.AsOf.IsZero() {
		return out
	}
	byConID := make(map[int]TerminalAuthority)
	conflicted := make(map[int]bool)
	for _, info := range res.Earnings {
		if !earnings.ValidTerminalEarningsAuthority(info, res.AsOf.UTC()) {
			continue
		}
		terminal := info.Terminal
		authority := TerminalAuthority{
			ContractConID:        terminal.ContractConID,
			AuthorityRevision:    terminal.AuthorityRevision,
			AuthorityFingerprint: terminal.AuthorityFingerprint,
			AuthorityBinding:     terminal.AuthorityBinding,
			AuthorityReviewedAt:  terminal.AuthorityReviewedAt.UTC(),
			VerifiedAt:           terminal.VerifiedAt.UTC(),
			RevalidateAfter:      terminal.RevalidateAfter.UTC(),
			Classification:       terminal.Classification,
		}
		if conflicted[authority.ContractConID] {
			continue
		}
		if previous, exists := byConID[authority.ContractConID]; exists && previous != authority {
			delete(byConID, authority.ContractConID)
			conflicted[authority.ContractConID] = true
			continue
		}
		byConID[authority.ContractConID] = authority
	}
	for _, authority := range byConID {
		out = append(out, authority)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ContractConID != out[j].ContractConID {
			return out[i].ContractConID < out[j].ContractConID
		}
		return out[i].AuthorityFingerprint < out[j].AuthorityFingerprint
	})
	return out
}
