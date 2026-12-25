// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ruleresult reads an evaluated trading rulebook for those who use it:
// a copy of their own, the rows of one symbol, the earnings evidence a changed
// verdict rested on, and the breached rules an order draft would make worse.
//
// It judges nothing itself. The warnings are advice on an order preview and
// never decide whether an order may be sent.
package ruleresult
