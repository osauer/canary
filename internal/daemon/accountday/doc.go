// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package accountday records an account's day as the broker showed it: its
// value through the session, the Daily P&L at the official close, and whether
// the P&L feed was healthy. Each record is kept per broker scope under an
// opaque fingerprint, survives a restart and names no account. What was not
// observed stays absent; nothing is carried forward.
package accountday
