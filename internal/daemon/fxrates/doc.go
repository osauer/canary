// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package fxrates finds what one unit of a currency is worth in the account's
// base currency.
//
// The broker's currency ledger carries the rates, but a gateway often streams
// a rate of exactly 1 for a foreign currency or none at all. RepairLedger
// replaces such a rate with the pair's quote (BasePerCurrency, the one place
// here that asks the broker), and a rate it cannot find is zero, never 1.
// Cache holds the last rate that was real, says how old it is and stores it in
// daemon.db, so a restart does not start cold; it asks nobody. MajorPair is
// the pair the broker lists for two major currencies, and ReadPair adds the
// Hong Kong and Singapore dollar pairs a rate is read from and nothing is
// converted on.
package fxrates
