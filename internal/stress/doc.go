// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package stress composes the portfolio Stress assessment from typed account,
// position, regime, and market-event inputs.
//
// ComputeStress owns deterministic evaluation after its inputs and clock are
// supplied; it performs no broker writes and owns no runtime state. Only the
// daemon evaluates: Compose gathers the snapshots through the daemon's own
// handlers and serves the result as MethodStressSnapshot. Readers (CLI, MCP,
// app, the exported Go client) call FetchStress and never compute a verdict,
// so a reader built at an older version cannot disagree with the daemon.
package stress
