// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package mcp adapts Canary's desk tools to the Model Context
// Protocol over stdio. It exposes no streaming surface and no tool that
// sends, changes or cancels an order; one tool stages an order untransmitted
// in TWS for the person to transmit there.
// Wire: newline-delimited JSON-RPC 2.0 over stdin/stdout, no framing headers.
//
// A tool's Description and its parameter descriptions are documentation: a
// model reads them to decide whether to call the tool. Each says when to use
// the tool in the user's terms, names the overlapping tool to use instead
// (canary_proposals sends option exercise to canary_opportunities), and
// explains each parameter's meaning, default and good values, not only its
// type. make docs-regen writes them to docs/docs/reference/mcp-tools.md, and
// make check fails when that page drifts.
package mcp
