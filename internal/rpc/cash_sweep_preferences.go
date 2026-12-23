// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "github.com/osauer/canary/v5/pkg/canaryrpc"

// PlatformCashSweepSettings exposes the effective ordering preference.
type PlatformCashSweepSettings struct {
	CurrencyPriority SettingsString `json:"currency_priority"`
}

// CashSweepPreferences is [canaryrpc.CashSweepPreferences].
type CashSweepPreferences = canaryrpc.CashSweepPreferences

// SetCashSweepPriorityRequest is [canaryrpc.SetCashSweepPriorityRequest].
type SetCashSweepPriorityRequest = canaryrpc.SetCashSweepPriorityRequest

// CodeSettingsConflict reports a stale expected settings revision.
const CodeSettingsConflict = "settings_conflict"
