// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "github.com/osauer/canary/v4/pkg/canaryrpc"

// Cash policy settings: the owner's cash management settings in the
// protection policy file ([cash.leveling] and [cash.sweep]), read, checked and
// written by the daemon for Desk's Settings screen. Like
// settings.cash_sweep.get and set_priority, these methods are in no
// catalogue: not in MCP, not in the CLI and not in any agent tool grant.
// The daemon owns the file: the read, the validation, the write, the
// policy_version raise, the backup and the provenance comment.
const (
	MethodCashPolicyGet   = "policy.cash.get"
	MethodCashPolicyCheck = "policy.cash.check"
	MethodCashPolicyApply = "policy.cash.apply"
)

// Error codes policy.cash.apply reports besides CodeSettingsConflict (the
// file changed since it was read; nothing was written) and bad_request.
const (
	// CodePolicyInvalid means Canary's loader refuses the changed file;
	// nothing was written.
	CodePolicyInvalid = "policy_invalid"
	// CodePolicyUnwritable means the file cannot be saved from here (drift,
	// refused, missing, or a table that is not a plain section); nothing was
	// written.
	CodePolicyUnwritable = "policy_unwritable"
	// CodeConfirmationRequired means the request carried no owner
	// confirmation; nothing was written.
	CodeConfirmationRequired = "confirmation_required"
	// CodeRequestReused means the request id already names other terms.
	CodeRequestReused = "request_reused"
	// CodeConfirmationUnverifiable means the save changes an [order_limits]
	// key and Canary could not verify the owner's device confirmation itself:
	// the constitution pins no key for the credential, or the envelope does
	// not carry a signature over these exact terms. Nothing was written.
	CodeConfirmationUnverifiable = "confirmation_unverifiable"
)

// Preset ids policy.cash.get derives from the files' values (owner decisions
// 2026-10-07 08:30 CEST). Nothing is stored as a label: a desk whose five
// covered keys match a preset's table reads that preset, any other reads
// custom.
const (
	CashPolicyPresetCautious   = "cautious"
	CashPolicyPresetBalanced   = "balanced"
	CashPolicyPresetAggressive = "aggressive"
	CashPolicyPresetCustom     = "custom"
)

// File states of the protection policy file as policy.cash.get reads it.
const (
	// CashPolicyFileOK is a file Canary runs as written.
	CashPolicyFileOK = "ok"
	// CashPolicyFileAhead is a valid file with a higher policy_version than
	// the policy in force; Canary adopts it at its next reread.
	CashPolicyFileAhead = "ahead"
	// CashPolicyFileDrift is a file edited without a higher policy_version;
	// Canary keeps the policy in force and does not adopt the edits.
	CashPolicyFileDrift = "drift"
	// CashPolicyFileRefused is a file Canary's loader refuses.
	CashPolicyFileRefused = "refused"
	// CashPolicyFileMissing is no file at the configured path.
	CashPolicyFileMissing = "missing"
)

// Sources of a setting's value.
const (
	// CashPolicySourceFile is a value written in the file.
	CashPolicySourceFile = "file"
	// CashPolicySourceCanaryDefault is a key the file leaves out whose
	// built-in value applies; for a per-currency settlement float, the
	// common keep_cash applies.
	CashPolicySourceCanaryDefault = "canary_default"
	// CashPolicySourceNotWritten is a key the file leaves out that the
	// feature waits for: it holds until the key is written.
	CashPolicySourceNotWritten = "not_written"
)

// Setting types, units and sections.
const (
	CashPolicyTypeNumber  = "number"
	CashPolicyTypeInteger = "integer"
	CashPolicyTypeBool    = "bool"
	CashPolicyTypeChoice  = "choice"

	// CashPolicyUnitBase is the account's base currency at the ledger rate.
	CashPolicyUnitBase = "base"
	// CashPolicyUnitOwn is each currency's own unit.
	CashPolicyUnitOwn = "own"
	// CashPolicyUnitPctNLV is a percentage of net liquidation value.
	CashPolicyUnitPctNLV = "pct_nlv"
	// CashPolicyUnitBP is basis points.
	CashPolicyUnitBP = "bp"
	// CashPolicyUnitDays is whole calendar days.
	CashPolicyUnitDays = "days"

	CashPolicySectionLeveling = "leveling"
	CashPolicySectionSweep    = "sweep"
	// CashPolicySectionOrderLimits is the risk constitution's [order_limits]
	// table, the second file these methods edit (owner decision 2026-10-07
	// 08:33 CEST): the order cap's floor and share of NLV and the option
	// contracts per order. Every change to it needs the owner's device,
	// verified by Canary, in both directions.
	CashPolicySectionOrderLimits = "order_limits"
)

// CashPolicySnapshot is [canaryrpc.CashPolicySnapshot].
type CashPolicySnapshot = canaryrpc.CashPolicySnapshot

// CashPolicyFile is [canaryrpc.CashPolicyFile].
type CashPolicyFile = canaryrpc.CashPolicyFile

// CashPolicyPreset is [canaryrpc.CashPolicyPreset].
type CashPolicyPreset = canaryrpc.CashPolicyPreset

// CashPolicyPresetOption is [canaryrpc.CashPolicyPresetOption].
type CashPolicyPresetOption = canaryrpc.CashPolicyPresetOption

// CashPolicyPresetFacts is [canaryrpc.CashPolicyPresetFacts].
type CashPolicyPresetFacts = canaryrpc.CashPolicyPresetFacts

// CashPolicyRestore is [canaryrpc.CashPolicyRestore].
type CashPolicyRestore = canaryrpc.CashPolicyRestore

// CashPolicyDevice is [canaryrpc.CashPolicyDevice].
type CashPolicyDevice = canaryrpc.CashPolicyDevice

// CashPolicySections is [canaryrpc.CashPolicySections].
type CashPolicySections = canaryrpc.CashPolicySections

// CashPolicySection is [canaryrpc.CashPolicySection].
type CashPolicySection = canaryrpc.CashPolicySection

// CashPolicySetting is [canaryrpc.CashPolicySetting].
type CashPolicySetting = canaryrpc.CashPolicySetting

// CashPolicyCurrency is [canaryrpc.CashPolicyCurrency].
type CashPolicyCurrency = canaryrpc.CashPolicyCurrency

// CashPolicyFinding is [canaryrpc.CashPolicyFinding].
type CashPolicyFinding = canaryrpc.CashPolicyFinding

// CashPolicyCheckRequest is [canaryrpc.CashPolicyCheckRequest].
type CashPolicyCheckRequest = canaryrpc.CashPolicyCheckRequest

// CashPolicyCheckResult is [canaryrpc.CashPolicyCheckResult].
type CashPolicyCheckResult = canaryrpc.CashPolicyCheckResult

// CashPolicyChange is [canaryrpc.CashPolicyChange].
type CashPolicyChange = canaryrpc.CashPolicyChange

// CashPolicyApplyRequest is [canaryrpc.CashPolicyApplyRequest].
type CashPolicyApplyRequest = canaryrpc.CashPolicyApplyRequest

// CashPolicyConfirmation is [canaryrpc.CashPolicyConfirmation].
type CashPolicyConfirmation = canaryrpc.CashPolicyConfirmation

// CashPolicyApplyResult is [canaryrpc.CashPolicyApplyResult].
type CashPolicyApplyResult = canaryrpc.CashPolicyApplyResult

// CashPolicyPartial is [canaryrpc.CashPolicyPartial].
type CashPolicyPartial = canaryrpc.CashPolicyPartial
