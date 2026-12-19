// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package core is the strategy evaluator's arithmetic
// (internal-docs/design/strategy-evaluator.md): one fund held while a trend
// filter from a small library says so, sized so its volatility is at most
// its sleeve's risk allocation of the mandate's budget. The core sleeve
// (internal-docs/design/core-sleeve.md) is its first instance, the rule
// core-ibcf-v1: the lab's s0_core_sleeve spec as registered on 2026-10-14,
// IBCF held while its month-end close is above its 10-month average. It is
// a beta allocation the owner chose with a drawdown filter, not an edge
// claim; every entry of the strategy register that names a filter from the
// library is sized the same way.
//
// Only the daemon evaluates: it gathers the decision-grade closes, the
// exchange calendar, the mandate's capital and the book, calls MeasureWith,
// SizeTarget, Headroom and Decide, and serves the result as the strategy's
// target. The package holds no state and performs no I/O. Its numbers are
// tested against the lab's Python implementation through a shared fixture
// (testdata/core_ibcf_v1_parity.json), which names no instrument: it proves
// the filter and the sizing, so every entry on the same filter is tested by
// it. A change on either side fails a test, and a filter's parameters
// change only with a new library entry and its own fixture.
package core
