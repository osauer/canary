// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package briefquote takes one brief look at a symbol's quote: it opens a line
// for a bounded time, or reads one the caller holds, keeps the ticks that
// arrived and resolves them to one price that says where it came from.
package briefquote
