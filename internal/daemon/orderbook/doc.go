// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package orderbook is the record of orders: what was ordered, and what
// became of it.
//
// The record is a journal of order events in daemon.db, appended to and never
// rewritten. Every view of an order is a fold of its events in the order they
// were stored. Readers share a kept fold that new events are added to; it
// reads exactly as a fold of the whole journal does.
//
// An order is on a contract, and often on one that is held. held.go says which
// held row an order is on, how much of it the order would close and what an
// order that closes it names.
//
// A broker callback names its order by a reference, an order ID or a permanent
// ID, not always by all of them. pairing.go says which stored order it is
// about, and names none when that is not certain.
//
// The package judges no order and sends none.
package orderbook
