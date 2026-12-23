// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package earningsdates turns a company's SEC filings into its past
// earnings releases and the window in which the next one is expected.
//
// One published list carries every NYSE and Nasdaq company's latest
// releases, built each weekday from SEC EDGAR's nightly archive by
// internal/cmd/earnings-list; no daemon contacts SEC. The job pairs the
// filings into releases and judges whether each company is measured; the
// daemon builds the window from the list. Pairing, the estimate, the
// window and the measured test all live here, so the job, the backtest and
// the daemon share one implementation.
//
// A release is an 8-K carrying item 2.02, one per fiscal period, paired
// with the 10-Q or 10-K that closes the period. The estimate for a quarter
// is last year's release for the same fiscal quarter plus 364 days, which
// keeps the weekday; it scored best of nine estimators in a walk-forward
// backtest. The window reaches Guard sessions before the estimate and ends
// at the later of Guard sessions after it and the statutory deadline for
// the period's report. A window only warns: it never clears a rule.
//
// The backtest command (internal/cmd/earnings-list backtest) measures the
// windows against the bar a window must pass before it could ever clear a
// rule. The S&P 500 passes it; the other NYSE and Nasdaq companies do not.
package earningsdates
