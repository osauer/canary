// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// Desk execution contract (rpc.MethodDeskExecution*): one daemon path for a
// device-confirmed manual batch and the standing automatic mandate. These
// aliases let Desk build its adapter against the exact wire types; calling
// the methods goes through the gated private backend, not this Client.

// DeskExecutionContractVersion is the contract version a daemon must report.
const DeskExecutionContractVersion = rpc.DeskExecutionContractVersion

// Desk execution item classes and outcomes.
const (
	DeskClassProtect    = canaryrpc.DeskClassProtect
	DeskClassReduce     = canaryrpc.DeskClassReduce
	DeskClassAdd        = canaryrpc.DeskClassAdd
	DeskOutcomeAccepted = canaryrpc.DeskOutcomeAccepted
	DeskOutcomeRefused  = canaryrpc.DeskOutcomeRefused
	DeskOutcomeUnknown  = canaryrpc.DeskOutcomeUnknown
	DeskOutcomeAbsent   = canaryrpc.DeskOutcomeAbsent
)

// Desk execution blocker codes.
const (
	DeskBlockerDrawdownBrake    = rpc.DeskBlockerDrawdownBrake
	DeskBlockerEpisodeConsumed  = rpc.DeskBlockerEpisodeConsumed
	DeskBlockerRequestConflict  = rpc.DeskBlockerRequestConflict
	DeskBlockerAuthorityChanged = rpc.DeskBlockerAuthorityChanged
	DeskBlockerClassMismatch    = rpc.DeskBlockerClassMismatch
	DeskBlockerPriorUnknown     = rpc.DeskBlockerPriorUnknown
	DeskBlockerProposalChanged  = rpc.DeskBlockerProposalChanged
)

// DeskExecutionCapabilitiesResult lists the served desk.execution methods.
type DeskExecutionCapabilitiesResult = canaryrpc.DeskExecutionCapabilitiesResult

// DeskExecutionIntent is one order's exact intent.
type DeskExecutionIntent = canaryrpc.DeskExecutionIntent

// DeskExecutionProposal names one served proposal revision.
type DeskExecutionProposal = canaryrpc.DeskExecutionProposal

// DeskExecutionAdd is an automatic stock entry.
type DeskExecutionAdd = canaryrpc.DeskExecutionAdd

// DeskExecutionItem is one order request with its stable identities.
type DeskExecutionItem = canaryrpc.DeskExecutionItem

// DeskExecutionPrepareBatchParams names a manual batch's proposals.
type DeskExecutionPrepareBatchParams = canaryrpc.DeskExecutionPrepareBatchParams

// DeskExecutionBatchTerms are a manual batch's confirmed terms.
type DeskExecutionBatchTerms = canaryrpc.DeskExecutionBatchTerms

// DeskExecutionBatchItem is one confirmed batch item.
type DeskExecutionBatchItem = canaryrpc.DeskExecutionBatchItem

// DeskExecutionPrepareBatchResult carries batch terms and the private reference.
type DeskExecutionPrepareBatchResult = canaryrpc.DeskExecutionPrepareBatchResult

// DeskBatchAuthorization is the one-use manual authorisation.
type DeskBatchAuthorization = canaryrpc.DeskBatchAuthorization

// DeskAutomaticAuthorization is the standing mandate as the controller holds it.
type DeskAutomaticAuthorization = canaryrpc.DeskAutomaticAuthorization

// DeskExecutionSubmitParams sends items under exactly one authorisation.
type DeskExecutionSubmitParams = canaryrpc.DeskExecutionSubmitParams

// DeskExecutionReceipt is one item's result.
type DeskExecutionReceipt = canaryrpc.DeskExecutionReceipt

// DeskExecutionSubmitResult reports every item in send order.
type DeskExecutionSubmitResult = canaryrpc.DeskExecutionSubmitResult

// DeskExecutionLookupParams names requests by ID.
type DeskExecutionLookupParams = canaryrpc.DeskExecutionLookupParams

// DeskExecutionLookupResult answers every named request.
type DeskExecutionLookupResult = canaryrpc.DeskExecutionLookupResult

// DeskExecutionCapabilities reports the served contract version, methods and
// authorisations. A daemon without it is unavailable to Desk.
func (c *Client) DeskExecutionCapabilities(ctx context.Context) (*DeskExecutionCapabilitiesResult, error) {
	var out DeskExecutionCapabilitiesResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskExecutionCapabilities, rpc.NoParams{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LookupDeskExecution answers named requests from Canary's journal. It is
// read-only; an error never means that nothing happened.
func (c *Client) LookupDeskExecution(ctx context.Context, in DeskExecutionLookupParams) (*DeskExecutionLookupResult, error) {
	var out DeskExecutionLookupResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskExecutionLookup, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeskIntentDigest binds a request to its receipt.
func DeskIntentDigest(item DeskExecutionItem) string { return rpc.DeskIntentDigest(item) }

// ValidateAutomaticOrder refuses an addition listed before protection or a reduction.
func ValidateAutomaticOrder(items []DeskExecutionItem) error {
	return rpc.ValidateAutomaticOrder(items)
}

// SubmitDeskExecution sends items under exactly one authorisation. Since
// 2026-10-18 the daemon serves the automatic authorisation: the standing
// mandate the owner confirmed on a device, presented by Desk's controller
// with its private capability, generation and preferences hash. Every item is
// journaled before dispatch and answered with its own receipt; a retry of a
// journaled request returns the original receipt and sends nothing. An
// error from this call never means that nothing happened: resolve the request
// IDs with LookupDeskExecution.
func (c *Client) SubmitDeskExecution(ctx context.Context, in DeskExecutionSubmitParams) (*DeskExecutionSubmitResult, error) {
	var out DeskExecutionSubmitResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskExecutionSubmit, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
