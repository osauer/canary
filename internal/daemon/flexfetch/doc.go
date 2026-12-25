// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexfetch asks IBKR's Flex Web Service for one report.
//
// Lane sends one request at a time, for every purpose, since IBKR counts
// requests across all of Canary's queries. Failure says why a request brought
// no usable report, in a reason Canary serves and, where IBKR gave one, its
// code.
//
// This is the only part that touches that service and the Flex token. The
// token is read from its own 0600 file at fetch time and must never appear in
// any error, log line, journal or redirect. IBKR's documented GET contract
// necessarily places it in the encrypted request URL, so the client refuses
// redirects and never reports request URLs in errors.
package flexfetch
