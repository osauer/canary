// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package scorecard is the decision scorecard's pure core. It builds the
// append-only ledger of position changes from Edge's classified changes,
// scores each decision at fixed horizons against the underlying's own
// history, and accumulates sequential evidence per sleeve. It performs no I/O
// and owns no runtime state; only the daemon evaluates it, readers fetch the
// daemon's result (internal-docs/design/decision-scorecard.md).
package scorecard
