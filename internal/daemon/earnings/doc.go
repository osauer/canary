// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package earnings keeps the next earnings date of each name the rulebook asks
// about, and the evidence for it.
//
// Cache asks its providers (Nasdaq and, where the account is entitled, Wall
// Street Horizon through IBKR), keeps each one's last attempt and last good
// answer apart, and resolves them to one view. Providers that disagree yield
// no date. When a provider fails, its last good date is served, marked stale.
// ReleaseList reads the published list of past releases and gives a name
// without a current date the window its next report is expected in.
// TerminalStore holds reviewed, expiring evidence that a contract's issuer no
// longer reports.
//
// Of the names in the book it says how good their dates are (BookHealth) and
// which reviewed or broker evidence an evaluated rulebook rested on
// (TerminalAuthorities, IdentityAuthorities).
package earnings
