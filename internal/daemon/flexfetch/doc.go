// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexfetch asks IBKR's Flex service for account reports.
//
// Lane sends one request at a time, for every purpose. DailyCheck decides
// when the day's report is due, fetches it once and remembers how that ended.
// Retain judges a received report against the ones already kept and keeps it
// through flexstore.
//
// Everything here is read-only toward the broker. The Flex token is read from
// its own 0600 file at fetch time and must never appear in any error, log
// line, journal, or redirect. IBKR's documented GET contract necessarily
// places it in the encrypted request URL, so the client refuses redirects and
// never reports request URLs in errors.
//
// The rules are in internal-docs/design/post-trade-truth.md.
package flexfetch
