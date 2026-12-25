// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package datafarms says which of the broker's services work, from the
// data-farm notices TWS sends.
//
// The notices are edge-triggered: TWS does not repeat a healthy one to a client
// that connects later. A missing notice is therefore only weak evidence, while
// a broken or disconnected farm always counts.
package datafarms
