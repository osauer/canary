// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexstatements gets the broker's Flex statements and keeps them.
//
// Lane sends IBKR one request at a time, for every purpose. DailyCheck
// decides when the day's report is due, fetches it once and remembers how
// that ended. Retain judges a received report against the ones already kept.
// JudgeSetup and JudgeCandidate say whether the owner's query, or one only
// being tried, gives Canary the reports it needs.
//
// The reports are files in the state directory, named after the query that
// asked for them, and stay unchanged as the broker's evidence. Cache reads
// them, parses each version once and brings daemon.db's view of them up to
// date; Accepted opens exactly the files that view has taken in, and
// LoadEvidence rebuilds an account's statements from it.
//
// Everything here is read-only toward the broker. The Flex token is read from
// its own 0600 file at fetch time and must never appear in any error, log
// line, journal, or redirect. IBKR's documented GET contract necessarily
// places it in the encrypted request URL, so the client refuses redirects and
// never reports request URLs in errors.
//
// The rules are in internal-docs/design/post-trade-truth.md.
package flexstatements
