// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mcp adapts Canary's desk tools to the Model Context
// Protocol over stdio. It exposes no streaming surface and no tool that
// sends, changes or cancels an order; one tool stages an order untransmitted
// in TWS for the person to transmit there.
// Wire: newline-delimited JSON-RPC 2.0 over stdin/stdout, no framing headers.
package mcp
