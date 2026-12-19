// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// StockEntryLink preserves the exact pair identity through replay. ParentFill
// and activation are derived from broker events, never this local intent.
type StockEntryLink struct {
	PairRef       string `json:"pair_ref"`
	ParentRef     string `json:"parent_ref"`
	ParentID      int    `json:"parent_id"`
	EntryQuantity int    `json:"entry_quantity"`
}

// AttachedStockStop is signed with its entry, never an independent instruction.
// Scope is added shares only, SELL STP GTC, regular session, LAST trigger.
type AttachedStockStop struct {
	Price float64 `json:"price"`
}

// AddReview is immutable sizing evidence carried by the signed order draft.
// No field is submission authority; Canary recomputes capacity at admission.
type AddReview struct {
	RegimeStage           string       `json:"regime_stage,omitempty"`
	RegimeAsOf            time.Time    `json:"regime_as_of,omitzero"`
	PolicyFingerprint     string       `json:"policy_fingerprint"`
	RulebookFingerprint   string       `json:"rulebook_fingerprint"`
	CashPolicyFingerprint string       `json:"cash_policy_fingerprint"`
	AsOf                  time.Time    `json:"as_of"`
	Plan                  StockAddPlan `json:"plan"`
}
