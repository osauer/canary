// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ibkr adapts one *ibkr.Connector to the read seam in
// internal/broker. The adapter maps between the seam's neutral types and the
// client's own; it holds no state of its own beyond the side table of
// concrete session bindings, and the daemon builds one adapter per connector
// and discards it with the connector.
package ibkr
