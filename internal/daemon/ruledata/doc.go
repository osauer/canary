// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ruledata is the trading rulebook as data, on both sides of its
// evaluation in internal/risk.
//
// Going in, it turns the daemon's snapshots of the book into the rules' inputs
// and says of each source whether a rule may rest on it. What a snapshot does
// not say stays missing: a leg without a price or an FX rate is never filled in.
//
// Coming out, it gives a reader what an evaluated rulebook says: a copy, the
// rows of one symbol and the breached rules an order draft would make worse. Those warnings are advice
// on an order preview and never decide whether an order may be sent.
package ruledata
