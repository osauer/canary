// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bookdelta

import (
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// IsIndexFutureContract reports a Micro E-mini S&P 500 future in USD, the
// one future Canary trades.
func IsIndexFutureContract(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "FUT") && wording.Code(c.Symbol) == IndexFutureSymbol && wording.Code(c.Currency) == "USD"
}
