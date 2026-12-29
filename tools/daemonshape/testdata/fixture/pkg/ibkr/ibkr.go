// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ibkr stands in for the broker client.
package ibkr

// Connector sends orders.
type Connector struct{}

// SubmitOrder sends one.
func (*Connector) SubmitOrder() {}

// SaveChartCache is named as one of the store's raw writes.
func (*Connector) SaveChartCache() {}
