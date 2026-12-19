// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package chainrec records a daily option-chain snapshot for research: one
// row per contract per run, with quotes, model greeks and open interest, so
// the desk owns its own options panel instead of buying one.
//
// The package is broker-agnostic. The daemon supplies a [Broker] adapter over
// the gateway connector; selection, scheduling, pacing and persistence live
// here and are tested against fakes. Contract:
// internal-docs/design/option-chain-recorder.md.
package chainrec
