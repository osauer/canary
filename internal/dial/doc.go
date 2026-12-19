// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package dial connects local adapters to the daemon's typed, newline-delimited
// JSON protocol over a Unix socket. A Conn serializes one unary call or stream
// at a time; connection recovery and autospawn coordinate process availability
// without taking ownership of daemon state.
package dial
