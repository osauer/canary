// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Earnings-list builds the published list of earnings releases that
// Canary's earnings windows are computed from, and measures those windows.
//
//	earnings-list build -out FILE [-refresh] [-archive FILE]
//	earnings-list backtest [-archive FILE]
//
// Build first downloads the list now on the project site; that file is the
// job's memory. Without -refresh it writes that list back unchanged, and
// builds a new one only when the site has none. With -refresh it downloads
// SEC EDGAR's nightly archive of every filer when it is newer than the
// published list, pairs the filings of every company SEC lists on NYSE or
// Nasdaq into releases, keeps each company's latest, compares the result
// with the published list, and writes it. When
// the new list lost more than the job's limits allow, it writes the
// published list back and exits non-zero.
//
// Backtest reads the archive's full history and prints, for the S&P 500
// and for the other NYSE and Nasdaq companies, how the windows would have
// done since 2019 against the bar a window must pass before it may clear a
// rule.
//
// Archive reads a downloaded copy of the archive instead of fetching it,
// for repeated local runs. Every request to SEC carries the job's identity,
// as SEC's fair-access policy asks; no daemon sends it.
package main
