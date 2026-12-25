// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stateio

import "github.com/osauer/canary/v5/internal/rpc"

// AccountDataCurrent reports whether an account or positions read is available,
// current and stamped with one account and mode.
func AccountDataCurrent(a *rpc.AccountDataAuthority) bool {
	return a != nil && a.Availability == rpc.AccountDataAvailable && a.Freshness == rpc.AccountDataFreshnessCurrent && a.Scope.AccountID != "" && a.Scope.AccountMode != ""
}
