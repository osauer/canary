// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build race

package daemon

// raceBuild says the race detector is on: a scenario that times the daemon
// still runs, for the races it may show, and judges no speed.
const raceBuild = true
