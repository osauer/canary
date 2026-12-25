// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package closeseries keeps the daily closes a decision is taken on: the
// mandate's verdict, the strategies in the register and their replay.
//
// Store holds one series per contract, in daemon.db and in memory. It says whose
// a series is, how fresh it is and when a read of it is due: after every
// completed session, within a budget of attempts, and once a session where the
// broker refused it for want of a market data permission. It reads no broker
// itself; the daemon makes the read and hands it the answer.
//
// The charts and the reviews of past decisions (decisionreview) serve what they
// have and label the gaps. A decision may not: a read replaces a series whole, a
// series whose contract or calendar is not proven is not served, and one that
// lags the last sessions is marked stale.
package closeseries
