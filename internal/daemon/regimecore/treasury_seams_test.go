// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"net/http"
)

func setTreasuryBillRatesXMLURLForTest(fn func(string) string) func(string) string {
	prev := treasuryBillRatesXMLURL
	treasuryBillRatesXMLURL = fn
	return prev
}

func setTreasuryHTTPClientForTest(c *http.Client) *http.Client {
	prev := regimeTreasuryHTTPClient
	regimeTreasuryHTTPClient = c
	return prev
}
