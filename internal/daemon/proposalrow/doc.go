// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package proposalrow is what a proposal row is: how it is made from a held
// row, what makes it the same row on the next refresh, what blocks it, and
// which of several rows for one contract stands.
//
// It asks the broker nothing and lets nothing through. Whether a row may be
// previewed or sent is decided in the daemon, beside the broker write.
package proposalrow
