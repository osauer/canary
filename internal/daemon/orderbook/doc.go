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
// The package judges no order and sends none.
package orderbook
