// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package policyedit works out what a change from Desk to the policy files
// means: the cash settings and order caps in scope, what a draft loosens and
// lands on, the terms the owner's device signs, and the lines each file would
// then hold.
//
// It writes nothing and confirms nothing. The daemon's policy.cash handlers
// check the origin, the revision and the owner's confirmation, and keep the
// order of backup, write, reload and receipt.
package policyedit
