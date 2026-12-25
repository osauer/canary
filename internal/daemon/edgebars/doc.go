// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package edgebars keeps the daily closes the Edge review judges decisions on.
//
// Contracts lists what the statements traded, RefreshContracts and
// RefreshMarketContext read what is due, and AnalyzeWindows runs the review
// on what is held. The broker deletes an option's closes at expiry, so they
// are read after every US close and never thrown away. The daemon supplies
// the broker reads and the store.
package edgebars
