// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// AutomaticLock is [canaryrpc.AutomaticLock].
type AutomaticLock = canaryrpc.AutomaticLock

// AutomaticLocksUpdate is [canaryrpc.AutomaticLocksUpdate].
type AutomaticLocksUpdate = canaryrpc.AutomaticLocksUpdate

// NormalizeAutomaticLocks validates and orders account-scoped exclusions.
func NormalizeAutomaticLocks(locks []AutomaticLock) ([]AutomaticLock, error) {
	if len(locks) > HoldingLocksLimit {
		return nil, fmt.Errorf("too many automatic locks")
	}
	out := slices.Clone(locks)
	for _, l := range out {
		if l.Symbol == "" || len(l.Symbol) > 64 || strings.TrimSpace(l.Symbol) != l.Symbol || strings.ToUpper(l.Symbol) != l.Symbol || l.AccountID == "" || len(l.AccountID) > 128 || l.AccountMode != "paper" && l.AccountMode != "live" || l.ConID < 0 || l.Scope != "position" && l.Scope != "underlying" || l.Scope == "position" && l.ConID == 0 || l.Scope == "underlying" && l.ConID != 0 {
			return nil, fmt.Errorf("automatic lock requires an account and an exact position or underlying")
		}
	}
	slices.SortFunc(out, func(a, b AutomaticLock) int {
		return cmp.Or(strings.Compare(a.AccountID, b.AccountID), strings.Compare(a.AccountMode, b.AccountMode), strings.Compare(a.Scope, b.Scope), strings.Compare(a.Symbol, b.Symbol), cmp.Compare(a.ConID, b.ConID))
	})
	return slices.Compact(out), nil
}

// AutomaticMatch applies exact-position or underlying scope within one account.
func (l HoldingLocks) AutomaticMatch(account, mode, symbol string, conID int) bool {
	return slices.ContainsFunc(l.AutomaticLocks, func(v AutomaticLock) bool {
		return v.AccountID == account && v.AccountMode == mode && (v.Scope == "position" && v.ConID == conID || v.Scope == "underlying" && v.Symbol == symbol)
	})
}
