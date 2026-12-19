// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Go-doc-audit reports missing, duplicated, and malformed Go
// documentation comments without evaluating build constraints.
//
// The base rules (GODOC001 to GODOC005) gate every commit. Three further rule
// sets are added with -rules:
// shape judges the package comment as go doc renders it, complete requires
// every rendered comment to finish and to hold no backtick, and surface
// keeps internal types out of the public packages and asks each for an
// example.
package main
