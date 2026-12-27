// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package worklist says how much the daemon saved and spent beside what
// happened on the account, so that work nothing called for shows.
//
// A reading takes the counters the store keeps anyway (the commit number,
// each document's revision, the row ids of the append-only tables) and the
// process's own processor time. The Log keeps one reading an hour for eight
// days in a small file beside the store, never in it: a reading changes
// nothing in the database. Two readings subtract to a window, so the last 24
// hours and the last 7 days survive a restart.
//
// The list ranks stored types by saves and carries, for each count, the part
// that fell while the US market was closed. It sets no limit and judges
// nothing: a save with no order, no fill and no open market is for the reader
// to explain.
package worklist
