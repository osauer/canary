// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package fxrates holds what a currency rate is read from: the major pair the
// broker lists for two currencies, and the last rate that was good.
//
// A gateway often streams a rate of exactly 1 for a foreign currency or
// answers no quote at all. Cache holds the last rate that was real, says how
// old it is, and stores it in daemon.db so a restart does not start cold. It
// never asks the broker itself.
package fxrates
