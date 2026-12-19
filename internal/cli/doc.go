// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package cli adapts typed daemon contracts and local workflows into Canary
// commands, machine-readable output, and terminal rendering. Broker-connected
// and runtime-state commands call the daemon over its typed Unix-socket
// protocol, while update, restart, stop, and offline policy workflows have
// entry points that never autospawn the daemon and may run locally. Handlers
// return process exit codes; the daemon remains authoritative
// for broker state, policy decisions, and gated broker writes.
package cli
