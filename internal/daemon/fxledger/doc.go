// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package fxledger completes the account's currency ledger: it finds the
// exchange rates the broker's stream left out, reads them as currency-pair
// quotes and says which held currencies still have none.
package fxledger
