// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexstmt parses IBKR Flex query statements into typed records
// for the post-trade reconciliation engine
// (internal-docs/design/post-trade-truth.md). Pure parsing: no I/O, no policy, no
// matching. Statement content is untrusted broker data — everything is
// extracted through typed attributes, an unknown cash-transaction type
// lands in Uncategorized rather than being dropped, and nothing in a
// statement can carry an instruction anywhere.
package flexstmt
