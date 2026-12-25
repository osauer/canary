// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package riskcapital stores the capital facts the risk constitution is judged
// on: the equity peak, the drawdown brake's latch, deposits and withdrawals,
// reconciliations, overrides and the mandate's sleeves. State is kept per
// broker account and mode in daemon.db. NudgeStore keeps what the governance
// reminders count: the orders a latched brake would have refused, and the cash
// movements a statement has confirmed.
//
// It records and replays facts. The limits are the owner's, in risk-
// policy.toml, and internal/risk evaluates them.
package riskcapital
