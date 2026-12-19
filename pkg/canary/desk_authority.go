// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// Desk automatic authority: the owner's device-confirmed standing mandate for
// Desk's controller. Like the cash policy methods these are outside the MCP
// catalogue and the CLI; only Desk's backend calls them. The controller
// capability passed to ControlDeskAuthority is private: never a browser,
// model, log or argv value. A daemon without these methods answers with an
// unknown-method error, which Desk treats as automatic trading unavailable.

// DeskAuthorityTerms are the exact mandate terms the owner confirms.
type DeskAuthorityTerms = canaryrpc.DeskAuthorityTerms

// DeskAuthorityPrepareParams asks for terms at a maximum scope.
type DeskAuthorityPrepareParams = canaryrpc.DeskAuthorityPrepareParams

// DeskAuthorityPrepared carries the canonical terms and their digest.
type DeskAuthorityPrepared = canaryrpc.DeskAuthorityPrepared

// DeskAuthorityConfirmParams carries the terms and the device confirmation.
type DeskAuthorityConfirmParams = canaryrpc.DeskAuthorityConfirmParams

// DeskAuthorityControlParams changes the running state under a generation fence.
type DeskAuthorityControlParams = canaryrpc.DeskAuthorityControlParams

// DeskAuthorityStatus is the persisted and effective authority.
type DeskAuthorityStatus = canaryrpc.DeskAuthorityStatus

// DeskAuthority reads the mandate's effective state, including a hold by the
// a breach of the mandate's loss room (HeldBy; before 2026-10-31 the drawdown brake).
func (c *Client) DeskAuthority(ctx context.Context) (*DeskAuthorityStatus, error) {
	var out DeskAuthorityStatus
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskAuthorityStatus, rpc.NoParams{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PrepareDeskAuthority returns exact terms for the owner's device review.
func (c *Client) PrepareDeskAuthority(ctx context.Context, in DeskAuthorityPrepareParams) (*DeskAuthorityPrepared, error) {
	var out DeskAuthorityPrepared
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskAuthorityPrepare, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ConfirmDeskAuthority stores the mandate after verifying the device
// confirmation. It does not start the controller.
func (c *Client) ConfirmDeskAuthority(ctx context.Context, in DeskAuthorityConfirmParams) (*DeskAuthorityStatus, error) {
	var out DeskAuthorityStatus
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskAuthorityConfirm, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ControlDeskAuthority runs, pauses, downgrades or disarms under the
// daemon-held generation. Upgrading needs a fresh confirmation.
func (c *Client) ControlDeskAuthority(ctx context.Context, in DeskAuthorityControlParams) (*DeskAuthorityStatus, error) {
	var out DeskAuthorityStatus
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskAuthorityControl, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Desk's one-click mandate override (owner, 2026-10-29 15:31 CET): Canary
// prepares exact terms for an override of mandate.vol_target_pct only, and
// grants it once the owner's device signature over Desk's review of them
// verifies against the key pinned in [desk_device]. No origin claim grants
// one; policy.override stays human-origin only.

// DeskOverridePrepareParams asks for the terms of one override.
type DeskOverridePrepareParams = canaryrpc.DeskOverridePrepareParams

// DeskOverrideTerms are the exact override terms the owner confirms.
type DeskOverrideTerms = canaryrpc.DeskOverrideTerms

// DeskOverridePrepared carries the canonical terms and their digest.
type DeskOverridePrepared = canaryrpc.DeskOverridePrepared

// DeskOverrideConfirmParams carries the terms and the device confirmation.
type DeskOverrideConfirmParams = canaryrpc.DeskOverrideConfirmParams

// RiskPolicyWriteResult is Canary's answer to a granted override, the
// override record (OverrideRecord) with it.
type RiskPolicyWriteResult = canaryrpc.RiskPolicyWriteResult

// OverrideRecord is one override as Canary keeps it; GrantedFrom is
// OverrideGrantedFromConsole for one granted on the owner's device.
type OverrideRecord = canaryrpc.OverrideRecord

// Override kinds and the console provenance an override record carries.
const (
	DeskOverrideTermsKind      = rpc.DeskOverrideTermsKind
	DeskOverrideReviewKind     = rpc.DeskOverrideReviewKind
	OverrideGrantedFromConsole = rpc.OverrideGrantedFromConsole
)

// PrepareDeskOverride returns exact override terms for the owner's device
// review.
func (c *Client) PrepareDeskOverride(ctx context.Context, in DeskOverridePrepareParams) (*DeskOverridePrepared, error) {
	var out DeskOverridePrepared
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskOverridePrepare, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ConfirmDeskOverride grants the override after Canary verified the device
// confirmation; a retry of the same terms answers with the same override.
func (c *Client) ConfirmDeskOverride(ctx context.Context, in DeskOverrideConfirmParams) (*RiskPolicyWriteResult, error) {
	var out RiskPolicyWriteResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.DeskOverrideConfirm, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
