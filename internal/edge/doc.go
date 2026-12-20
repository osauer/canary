// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package edge is Canary Edge's pure analytical core. It accepts typed broker
// evidence and cached price series, performs no I/O, and returns a deterministic
// result suitable for replay, property tests, and daemon-owned publication.
//
// Edge explains what happened to price after the owner's past trades, with
// evidence context attached. It does not grade skill, approve a trading
// policy or infer the intent behind a trade. This package owns coverage by
// action and direction, monthly samples, concentration and comparisons of the
// same decisions across horizons; the daemon owns selection and the link to
// retained local protection records; the CLI, MCP and app render the result.
//
//   - An observation names its action, direction, horizon, scored and
//     eligible counts, and its evidence limits. It never becomes a strength,
//     a drag or an instruction to change position size.
//   - Materiality gates are reporting filters, never trading-policy
//     thresholds. Monthly totals and concentration are descriptive, not
//     confidence estimates or proof of independent opportunities.
//   - A matched horizon comparison includes only changes scored at both
//     endpoints and discloses the common sample.
//   - An unknown amount stays unknown. A known subtotal is never labelled
//     complete coverage.
//   - An option position cycle needs exact-contract execution chronology and
//     a reconciled quantity path from flat to flat. Strategy identity across
//     contracts is not inferred; incomplete openings, transfers and ambiguous
//     fills are explicit exclusions. A cycle result never replaces the
//     broker's realised and open P&L.
//   - Risk context needs an exact broker execution joined to one consistent
//     local protection proposal. It describes local provenance, not
//     broker-confirmed intent or proven effectiveness. A missing, conflicting
//     or partial link assigns no purpose to a change and never changes the
//     price arithmetic. When the daemon's order or proposal read reaches its
//     page cap, context is withheld; a prefix is never trusted.
//   - Results are the same under reordered evidence and after a reload.
package edge
