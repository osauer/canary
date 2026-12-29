// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package rpc stands in for the daemon's contract with its callers.
package rpc

// ContractParams names an instrument, for an order as for a quote.
type ContractParams struct{ Symbol string }

// OrderDraft is the order a preview shows.
type OrderDraft struct {
	Contract ContractParams
	Quantity int
}

// OrderPreviewResult answers a preview.
type OrderPreviewResult struct{ Draft *OrderDraft }
