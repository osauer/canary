// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"slices"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Desk execution is the one daemon path through which Desk sends several
// orders: a manual batch the owner confirms once on a device, and the
// automatic controller acting under its standing mandate (DeskAuthority*).
// The two authorisations stay distinct inputs; the items, the admission
// gates, shared capacity, request deduplication, episode consumption and
// receipts are the same machinery. Every item is sent on its own: a refusal
// never holds the others, and nothing is all-or-nothing.
//
// Served: capabilities, lookup and submit with the automatic
// authorisation (the standing mandate); the manual batch is still contract
// only. A daemon that does not list a method in DeskExecutionCapabilities is
// unavailable to Desk for it, never a silent fallback to another write path.
const (
	MethodDeskExecutionCapabilities = "desk.execution.capabilities"
	MethodDeskExecutionPrepareBatch = "desk.execution.prepare_batch"
	MethodDeskExecutionSubmit       = "desk.execution.submit"
	MethodDeskExecutionLookup       = "desk.execution.lookup"
)

// DeskExecutionContractVersion names this contract; a caller refuses a
// daemon that reports another version.
const DeskExecutionContractVersion = 1

// Item classes. Canary classifies the exact order itself at admission; an
// item whose order Canary classifies differently from its class is refused
// (DeskBlockerClassMismatch), never re-labelled.
const (
	// DeskClassProtect is [canaryrpc.DeskClassProtect].
	DeskClassProtect = canaryrpc.DeskClassProtect
	// DeskClassReduce is [canaryrpc.DeskClassReduce].
	DeskClassReduce = canaryrpc.DeskClassReduce
	// DeskClassAdd is [canaryrpc.DeskClassAdd].
	DeskClassAdd = canaryrpc.DeskClassAdd
)

// Item outcomes. Accepted means a known broker order exists (working, partly
// filled or filled) under OrderRef. Refused is definitive: Canary's own
// records establish that nothing reached the broker for this request.
// Unknown means the request may have reached the broker and nothing proves
// either way; it is resolved only by Lookup, never by a retry under a new
// request ID. Absent is a Lookup answer only: Canary's durable request
// journal, written before any dispatch, holds no record of this request ID.
// A lookup that cannot read that journal returns an error, never Absent.
const (
	// DeskOutcomeAccepted is [canaryrpc.DeskOutcomeAccepted].
	DeskOutcomeAccepted = canaryrpc.DeskOutcomeAccepted
	// DeskOutcomeRefused is [canaryrpc.DeskOutcomeRefused].
	DeskOutcomeRefused = canaryrpc.DeskOutcomeRefused
	// DeskOutcomeUnknown is [canaryrpc.DeskOutcomeUnknown].
	DeskOutcomeUnknown = canaryrpc.DeskOutcomeUnknown
	// DeskOutcomeAbsent is [canaryrpc.DeskOutcomeAbsent].
	DeskOutcomeAbsent = canaryrpc.DeskOutcomeAbsent
)

// Typed blocker codes a Desk adapter may branch on. Other TradingBlocker
// codes keep their existing meaning; an unrecognised code is a refusal.
const (
	// DeskBlockerDrawdownBrake is the hard drawdown brake refusing a
	// risk-adding order (the existing order-path code).
	DeskBlockerDrawdownBrake = "drawdown_brake"
	// DeskBlockerEpisodeConsumed: an earlier request of this episode was
	// journaled, whatever became of it (accepted, refused or unknown); an
	// episode yields at most one order.
	DeskBlockerEpisodeConsumed = "episode_consumed"
	// DeskBlockerRequestConflict: the request ID was used before with a
	// different intent digest. Nothing is sent.
	DeskBlockerRequestConflict = "request_conflict"
	// DeskBlockerAuthorityChanged: the mandate's generation, scope,
	// preferences or running state no longer matches, checked at the wire.
	DeskBlockerAuthorityChanged = "authority_changed"
	// DeskBlockerClassMismatch: Canary classifies the exact order as a
	// different class than the item claims.
	DeskBlockerClassMismatch = "class_mismatch"
	// DeskBlockerOwnerReview: the row goes to the owner for review (its
	// entry holds and only the sale the rule wants is served), so the
	// standing mandate never sends it; nothing is journaled.
	DeskBlockerOwnerReview = "owner_review"
	// DeskBlockerPriorUnknown: an earlier item of the same submission ended
	// unknown, so later additions are not sent; protection and reductions
	// still are.
	DeskBlockerPriorUnknown = "prior_outcome_unknown"
	// DeskBlockerProposalChanged: the named proposal revision is no longer
	// current.
	DeskBlockerProposalChanged = "proposal_changed"
)

// DeskExecutionCapabilitiesResult is [canaryrpc.DeskExecutionCapabilitiesResult].
type DeskExecutionCapabilitiesResult = canaryrpc.DeskExecutionCapabilitiesResult

// DeskExecutionIntent is [canaryrpc.DeskExecutionIntent].
type DeskExecutionIntent = canaryrpc.DeskExecutionIntent

// DeskExecutionProposal is [canaryrpc.DeskExecutionProposal].
type DeskExecutionProposal = canaryrpc.DeskExecutionProposal

// DeskExecutionAdd is [canaryrpc.DeskExecutionAdd].
type DeskExecutionAdd = canaryrpc.DeskExecutionAdd

// DeskExecutionItem is [canaryrpc.DeskExecutionItem].
type DeskExecutionItem = canaryrpc.DeskExecutionItem

// DeskExecutionPrepareBatchParams is [canaryrpc.DeskExecutionPrepareBatchParams].
type DeskExecutionPrepareBatchParams = canaryrpc.DeskExecutionPrepareBatchParams

// DeskExecutionBatchTerms is [canaryrpc.DeskExecutionBatchTerms].
type DeskExecutionBatchTerms = canaryrpc.DeskExecutionBatchTerms

// DeskExecutionBatchTermsKind names DeskExecutionBatchTerms.
const DeskExecutionBatchTermsKind = "canary.desk_batch"

// DeskExecutionBatchItem is [canaryrpc.DeskExecutionBatchItem].
type DeskExecutionBatchItem = canaryrpc.DeskExecutionBatchItem

// DeskExecutionPrepareBatchResult is [canaryrpc.DeskExecutionPrepareBatchResult].
type DeskExecutionPrepareBatchResult = canaryrpc.DeskExecutionPrepareBatchResult

// DeskBatchAuthorization is [canaryrpc.DeskBatchAuthorization].
type DeskBatchAuthorization = canaryrpc.DeskBatchAuthorization

// DeskAutomaticAuthorization is [canaryrpc.DeskAutomaticAuthorization].
type DeskAutomaticAuthorization = canaryrpc.DeskAutomaticAuthorization

// DeskExecutionSubmitParams is [canaryrpc.DeskExecutionSubmitParams].
type DeskExecutionSubmitParams = canaryrpc.DeskExecutionSubmitParams

// DeskExecutionReceipt is [canaryrpc.DeskExecutionReceipt].
type DeskExecutionReceipt = canaryrpc.DeskExecutionReceipt

// DeskExecutionSubmitResult is [canaryrpc.DeskExecutionSubmitResult].
type DeskExecutionSubmitResult = canaryrpc.DeskExecutionSubmitResult

// DeskExecutionLookupParams is [canaryrpc.DeskExecutionLookupParams].
type DeskExecutionLookupParams = canaryrpc.DeskExecutionLookupParams

// DeskExecutionLookupResult is [canaryrpc.DeskExecutionLookupResult].
type DeskExecutionLookupResult = canaryrpc.DeskExecutionLookupResult

// DeskIntentDigest is [canaryrpc.DeskIntentDigest].
func DeskIntentDigest(item DeskExecutionItem) string { return canaryrpc.DeskIntentDigest(item) }

// ValidateAutomaticOrder refuses an automatic submission that lists an
// addition before a protection or reduction. It sets no order between
// protection and reductions.
func ValidateAutomaticOrder(items []DeskExecutionItem) error {
	firstAdd := slices.IndexFunc(items, func(it DeskExecutionItem) bool { return it.Intent.Class == DeskClassAdd })
	if firstAdd >= 0 && slices.ContainsFunc(items[firstAdd:], func(it DeskExecutionItem) bool { return it.Intent.Class != DeskClassAdd }) {
		return fmt.Errorf("an addition is listed before a protection or reduction")
	}
	return nil
}
