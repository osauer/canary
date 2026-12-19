// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package rpc defines the stable method names, envelopes, and typed payloads
// shared by the daemon and its CLI, MCP, and app adapters.
//
// The daemon protocol is custom newline-delimited JSON, not JSON-RPC 2.0. Each
// request and response is one JSON object. An id correlates replies, ok selects
// either result or error, and a streaming response emits frame objects followed
// by an end marker. Types in this package are transport contracts; runtime and
// broker authority remain in the daemon.
package rpc
