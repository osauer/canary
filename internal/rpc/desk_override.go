// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "github.com/osauer/canary/v4/pkg/canaryrpc"

// The owner's one-click mandate override from Desk's console (owner,
// 2026-10-29 15:31 CET: "one-click: yes, ok"). policy.override stays
// human-origin only; these two methods are the one other way to grant an
// override, and only of mandate.vol_target_pct: Canary prepares exact terms,
// the owner's device signs Desk's review of them, and Canary verifies that
// signature itself against the key pinned in the constitution's
// [desk_device] before it grants. Like the cash policy and authority
// methods they are outside the MCP catalogue and the CLI; only Desk's
// backend calls them, and no origin a caller claims reaches them.
const (
	MethodDeskOverridePrepare = "desk.override.prepare"
	MethodDeskOverrideConfirm = "desk.override.confirm"
	// DeskOverrideTermsKind names the prepared terms; DeskOverrideReviewKind
	// the review the owner's device signs.
	DeskOverrideTermsKind  = "canary.mandate_override"
	DeskOverrideReviewKind = "mandate_override"
	// OverrideGrantedFromConsole marks an override granted on the owner's
	// device from Desk's console.
	OverrideGrantedFromConsole = "console"
)

// DeskOverridePrepareParams is [canaryrpc.DeskOverridePrepareParams].
type DeskOverridePrepareParams = canaryrpc.DeskOverridePrepareParams

// DeskOverrideTerms is [canaryrpc.DeskOverrideTerms].
type DeskOverrideTerms = canaryrpc.DeskOverrideTerms

// DeskOverridePrepared is [canaryrpc.DeskOverridePrepared].
type DeskOverridePrepared = canaryrpc.DeskOverridePrepared

// DeskOverrideConfirmParams is [canaryrpc.DeskOverrideConfirmParams].
type DeskOverrideConfirmParams = canaryrpc.DeskOverrideConfirmParams
