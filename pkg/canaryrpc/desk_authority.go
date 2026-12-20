// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// DeskAuthorityPrepareParams requests terms for a controller capability and maximum scope.
type DeskAuthorityPrepareParams struct {
	Scope          string `json:"scope"`
	ControllerHash string `json:"controller_hash"`
}

// DeskAuthorityConfirmParams carries the prepared terms and device confirmation.
type DeskAuthorityConfirmParams struct {
	Terms        string                 `json:"terms"`
	Digest       string                 `json:"digest"`
	Confirmation CashPolicyConfirmation `json:"confirmation"`
}

// DeskAuthorityPrepared contains canonical terms and their confirmation digest.
type DeskAuthorityPrepared struct {
	Terms  string `json:"terms"`
	Digest string `json:"digest"`
}

// DeskAuthorityTerms binds the exact account, scope and execution semantics signed by the owner.
type DeskAuthorityTerms struct {
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker         string    `json:"broker,omitempty"`
	AuthorityEpoch string    `json:"authority_epoch"`
	Version        int       `json:"version"`
	Kind           string    `json:"kind"`
	ID             string    `json:"id"`
	AccountID      string    `json:"account_id"`
	AccountMode    string    `json:"account_mode"`
	MaximumScope   string    `json:"maximum_scope"`
	ControllerHash string    `json:"controller_hash"`
	Generation     int64     `json:"generation"`
	ConfirmBefore  time.Time `json:"confirm_before"`
	Pricing        string    `json:"pricing"`
	Algorithm      string    `json:"algorithm"`
	TIF            string    `json:"tif"`
	Protection     string    `json:"protection"`
	Capacity       string    `json:"capacity"`
	Selection      string    `json:"selection"`
}

// DeskAuthorityControlParams updates the controller state with a generation fence.
// Generation is daemon-held, never a caller assertion that
// its settings are current. A restriction is effective only after this update.
type DeskAuthorityControlParams struct {
	ID                 string `json:"id"`
	Capability         string `json:"capability"`
	ExpectedGeneration int64  `json:"expected_generation"`
	RequestID          string `json:"request_id"`
	Scope              string `json:"scope"`
	Running            bool   `json:"running"`
	PreferencesHash    string `json:"preferences_hash"`
	AdaptivePriority   string `json:"adaptive_priority"`
}

// DeskAuthorityStatus reports persisted scope and effective controller authority.
type DeskAuthorityStatus struct {
	Terms            *DeskAuthorityTerms `json:"terms,omitempty"`
	Generation       int64               `json:"generation"`
	Scope            string              `json:"scope"`
	Running          bool                `json:"running"`
	PreferencesHash  string              `json:"preferences_hash,omitempty"`
	AdaptivePriority string              `json:"adaptive_priority,omitempty"`
	// HeldBy names what holds a full mandate at protection:
	// DeskAuthorityHeldByMandate from each breach of the mandate's loss room
	// until the owner confirms full again on a device after the book is back
	// within it (older records carry "drawdown_brake", the [capital]
	// ladder's brake). Empty when nothing holds it.
	HeldBy      string    `json:"held_by,omitempty"`
	ConfirmedAt time.Time `json:"confirmed_at,omitzero"`
	Verified    string    `json:"verified,omitempty"`
}
