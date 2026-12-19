// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// DeskOverrideConfirmParams carries the prepared terms and the owner's
// device confirmation of Desk's review of them.
type DeskOverrideConfirmParams struct {
	Terms        string                 `json:"terms"`
	Digest       string                 `json:"digest"`
	Confirmation CashPolicyConfirmation `json:"confirmation"`
}

// DeskOverrideTerms are the exact override terms the owner confirms: the
// account they apply to, the control, the reason and hours, and when the
// confirmation must arrive by.
type DeskOverrideTerms struct {
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker        string    `json:"broker,omitempty"`
	Version       int       `json:"version"`
	Kind          string    `json:"kind"`
	ID            string    `json:"id"`
	AccountID     string    `json:"account_id"`
	AccountMode   string    `json:"account_mode"`
	Control       string    `json:"control"`
	Reason        string    `json:"reason"`
	Hours         int       `json:"hours"`
	ConfirmBefore time.Time `json:"confirm_before"`
}

// DeskOverridePrepared carries the canonical terms and their digest.
type DeskOverridePrepared struct {
	Terms  string `json:"terms"`
	Digest string `json:"digest"`
}

// DeskOverridePrepareParams asks for terms of one override. Control must be
// mandate.vol_target_pct; reason and hours are mandatory, the hours at most
// override.max_duration_hours.
type DeskOverridePrepareParams struct {
	Control string `json:"control"`
	Reason  string `json:"reason"`
	Hours   int    `json:"hours"`
}
