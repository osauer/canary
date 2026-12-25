// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package orderprice works out what price an order may carry: the grid the
// venue accepts, and for a trailing stop how far it trails, where it rests
// and what the holder then stands to lose.
//
// It judges nothing. Whether an order may be previewed or sent is decided in
// the daemon, beside the broker write.
package orderprice
