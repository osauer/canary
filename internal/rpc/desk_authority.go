// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "github.com/osauer/canary/v4/pkg/canaryrpc"

// Desk authority is a broker-enforced delegation, not a CLI strategy engine.
// Desk/Torok owns deterministic signals and operating preferences. Canary owns
// signature verification, revocation, broker gates and at-most-once dispatch.
const (
	MethodDeskAuthorityPrepare = "desk.authority.prepare"
	MethodDeskAuthorityConfirm = "desk.authority.confirm"
	MethodDeskAuthorityControl = "desk.authority.control"
	MethodDeskAuthorityStatus  = "desk.authority.status"
)

// DeskAuthorityTerms is [canaryrpc.DeskAuthorityTerms].
type DeskAuthorityTerms = canaryrpc.DeskAuthorityTerms

// DeskAuthorityPrepareParams is [canaryrpc.DeskAuthorityPrepareParams].
type DeskAuthorityPrepareParams = canaryrpc.DeskAuthorityPrepareParams

// DeskAuthorityConfirmParams is [canaryrpc.DeskAuthorityConfirmParams].
type DeskAuthorityConfirmParams = canaryrpc.DeskAuthorityConfirmParams

// DeskAuthorityControlParams is [canaryrpc.DeskAuthorityControlParams].
type DeskAuthorityControlParams = canaryrpc.DeskAuthorityControlParams

// DeskAuthorityHeldByMandate is HeldBy while a breach of the mandate's loss
// room, now or since full scope was confirmed, holds the mandate at protection.
const DeskAuthorityHeldByMandate = "mandate_breach"

// DeskAuthorityStatus is [canaryrpc.DeskAuthorityStatus].
type DeskAuthorityStatus = canaryrpc.DeskAuthorityStatus

// DeskAuthorityPrepared is [canaryrpc.DeskAuthorityPrepared].
type DeskAuthorityPrepared = canaryrpc.DeskAuthorityPrepared
