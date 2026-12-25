// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package reportsetup judges whether the owner's Flex query gives Canary the
// reports it needs, and says what to do when it does not.
//
// It judges the query in use and a candidate that is only being tried. A
// section IBKR left out is unproved, never taken for empty.
package reportsetup
