// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package markettape measures one market-tape row per completed US session,
// from daily histories and the breadth series, and archives it. A session with
// fewer measured legs never replaces a fuller one, and a missing measure stays
// missing. The reading beside a row describes; it does not predict.
package markettape
