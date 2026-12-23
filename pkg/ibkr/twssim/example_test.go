// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim_test

import (
	"fmt"

	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

func ExampleListen() {
	sim, err := twssim.Listen(twssim.Options{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer sim.Close()

	book := sim.Book()
	conID, ok := book.StockConID("SYNA")
	if !ok {
		fmt.Println("missing SYNA")
		return
	}
	pos, _ := book.Position(conID)
	livePortErr := twssim.CheckLoopbackListen("127.0.0.1:7497")

	fmt.Printf("listening=%v account=%s cash=%.2f %s\n",
		sim.Port() > 0, book.Account(), book.Cash("USD"), book.Base())
	fmt.Printf("holding SYNA conID=%d qty=%.0f avgCost=%.2f\n",
		pos.ConID, pos.Quantity, pos.AvgCost)
	fmt.Printf("live_port_refused=%v\n", livePortErr != nil)
	// Output:
	// listening=true account=U1234567 cash=100000.00 USD
	// holding SYNA conID=900001 qty=100 avgCost=48.00
	// live_port_refused=true
}

func ExampleServer_ArmFault() {
	book := twssim.Default()
	if err := book.SetQuote("SYNA", 50.98, 51.02, 51.00); err != nil {
		fmt.Println(err)
		return
	}

	sim, err := twssim.Listen(twssim.Options{Book: book})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer sim.Close()

	sim.SetSession(twssim.MarketUSEquity, false)
	sim.ArmFault(twssim.Fault{
		Kind:    twssim.FaultReject,
		Code:    201,
		Message: "Order rejected - reason:synthetic demo",
	})
	sim.ClearFaults()

	conID, _ := book.StockConID("SYNA")
	in, _ := book.Contract(conID)
	fmt.Printf("symbol=%s bid=%.2f ask=%.2f last=%.2f frames=%d\n",
		in.Symbol, in.Bid, in.Ask, in.Price, len(sim.Recorder().Frames()))
	// Output:
	// symbol=SYNA bid=50.98 ask=51.02 last=51.00 frames=0
}
