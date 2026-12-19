// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package procinfo reads the identity of local processes for lifecycle
// commands (stop, restart, update activation) and best-effort discovery.
//
// Every reader returns a process's command line in the shape "ps -o args="
// prints it: argv joined by single spaces. Callers decide identity from that
// text exactly as before; this package only changes where the text comes
// from. On Linux it is read from procfs, the same source procps reads, so
// BusyBox systems (Alpine) and images without ps behave like any other
// distribution. Elsewhere (macOS, the BSDs) the system ps is used unchanged.
// A failure names its cause, including ps's own stderr, so a caller can say
// why a process could not be verified instead of a bare exit status.
package procinfo
