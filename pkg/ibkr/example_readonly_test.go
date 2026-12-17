// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !trading

package ibkr_test

import (
	"errors"
	"fmt"

	"github.com/osauer/canary/v3/pkg/ibkr"
)

func ExampleErrTradingDisabled() {
	conn := ibkr.NewConnector(nil)
	err := conn.SubmitOrder(
		&ibkr.Contract{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"},
		&ibkr.RawOrder{Action: "BUY", TotalQty: 1, OrderType: "LMT", LmtPrice: 49.50, LmtPriceSet: true, TIF: "DAY"},
	)
	fmt.Printf("disabled=%v unsent=%v\n",
		errors.Is(err, ibkr.ErrTradingDisabled),
		ibkr.SendDispositionOf(err) == ibkr.SendDispositionDefinitelyUnsent,
	)
	// Output:
	// disabled=true unsent=true
}
