// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package strategymonth works out one register strategy's month: the line it
// trades, the session its month is decided on and the sessions its row is
// served for, whether that row stands and for how many shares, and the book the
// decision is judged on. Every entry of the register runs through it, the core
// as the first.
//
// A date the exchange calendars do not cover yields no session, and the reason
// is named. It sends nothing: the daemon builds the row and every gate on it.
package strategymonth
