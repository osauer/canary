// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// TradeProposalVetoResult reports whether the veto took effect and the
// resulting automatic record.
type TradeProposalVetoResult struct {
	Accepted  bool                    `json:"accepted"`
	Key       string                  `json:"key"`
	Revision  string                  `json:"revision,omitempty"`
	State     string                  `json:"state,omitempty"`
	Message   string                  `json:"message,omitempty"`
	Automatic *TradeProposalAutomatic `json:"automatic,omitempty"`
	AsOf      time.Time               `json:"as_of"`
}

// TradeProposalAutomatic reports whether the daemon will place this proposal
// itself under the protection policy's pre_authorised list, and the state of
// that automatic submission for this key and revision. PreAuthorised is the
// policy fact; State and the timestamps are the durable record, absent until
// an unblocked proposal creates one. It is read-only on every surface.
type TradeProposalAutomatic struct {
	PreAuthorised bool `json:"pre_authorised"`
	// Bucket is the pre-authorised bucket identifier the policy names
	// (trailing_stop, option_loss_exit, option_profit_trail,
	// budget_reduction, mandate_reduction, cash_sweep); empty for a proposal
	// outside that vocabulary.
	Bucket    string    `json:"bucket,omitempty"`
	State     string    `json:"state,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// NoticeID identifies this veto clock, surviving routine re-sizing and
	// session deferral but changing when a new full window is required.
	NoticeID string `json:"notice_id,omitempty"`
	// SubmitAt is when the daemon submits unless vetoed first; it equals the
	// creation time when the drawdown brake latch skipped the window.
	SubmitAt    time.Time `json:"submit_at,omitzero"`
	NoticedAt   time.Time `json:"noticed_at,omitzero"`
	VetoedAt    time.Time `json:"vetoed_at,omitzero"`
	SubmittedAt time.Time `json:"submitted_at,omitzero"`
	// OrderReference is the journaled order reference once submitted.
	OrderReference     string `json:"order_reference,omitempty"`
	Reason             string `json:"reason,omitempty"`
	LatchSkippedWindow bool   `json:"latch_skipped_window,omitempty"`
	VetoWindow         string `json:"veto_window,omitempty"`
	// DeferredAt is when trading.freeze first deferred the submission;
	// ResubmitAt is the earliest resubmission once the freeze is lifted.
	DeferredAt time.Time `json:"deferred_at,omitzero"`
	ResubmitAt time.Time `json:"resubmit_at,omitzero"`
	// HeldAt is when the settling rule began holding a due submission behind
	// a hand order placed or modified after the record was created that is
	// still working at the broker; Reason says why. The veto window is not
	// restarted by the hold.
	HeldAt time.Time `json:"held_at,omitzero"`
	// RestartRetry says the order was not sent before the daemon restarted and
	// waits to be sent once more; Reason says what it waits for.
	RestartRetry bool `json:"restart_retry,omitempty"`
}

// TradeProposalVetoParams stops the pending automatic submission for one
// proposal key. Origin must be a human origin; agent and missing origins are
// refused. The veto holds for the key until its revision changes.
// NoticeID and VetoUntil are optional together: notification requests bind to
// that stored window and must reach the atomic mutation before the deadline.
// A batch's earliest deadline may precede this row's own SubmitAt. An exact
// retry of an already-persisted veto acknowledges it without another mutation.
type TradeProposalVetoParams struct {
	Key       string    `json:"key"`
	Revision  string    `json:"revision,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Origin    string    `json:"origin,omitempty"`
	NoticeID  string    `json:"notice_id,omitempty"`
	VetoUntil time.Time `json:"veto_until,omitzero"`
}
