// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package earnings keeps the next earnings date of each name the rulebook asks
// about, and the evidence for it.
//
// Cache asks its providers (Nasdaq and, where the account is entitled, Wall
// Street Horizon through IBKR), keeps each one's last attempt and last good
// answer apart, and resolves them to one view. Providers that disagree yield
// no date. When a provider fails, its last good date is served, marked stale.
// TerminalStore holds reviewed, expiring evidence that a contract's issuer no
// longer reports.
package earnings
