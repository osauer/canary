// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package closeseries keeps the daily closes a decision may rest on: which
// contract a series belongs to, how fresh it is on its exchange's calendar,
// and the copy in daemon.db with the time of its last read.
//
// The charts serve what they have and label the gaps. A verdict must instead
// refuse a missing or stale series, so a series whose contract is not proven,
// or that lacks a completed session, is not served as current. Store also says
// when a read is due: once per completed session, a failed one again after a
// pause, and one the broker refused only at the next session. It asks the
// broker for nothing itself.
package closeseries
