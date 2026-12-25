// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexstore keeps the broker's Flex statements.
//
// The reports are files in the state directory, named after the query that
// asked for them, and stay unchanged as the broker's evidence. Cache reads
// them, parses each version once and brings daemon.db's view of them up to
// date; Accepted opens exactly the files that view has taken in, and
// LoadEvidence rebuilds an account's statements from it.
//
// The rules of the evidence are in internal-docs/design/post-trade-truth.md.
package flexstore
