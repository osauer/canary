// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr_test

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v3/pkg/ibkr"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

func ExampleNewConnector() {
	sim, err := twssim.Listen(twssim.Options{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer sim.Close()

	cfg := ibkr.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = sim.Port()
	cfg.ClientID = 1
	cfg.AutoReconnect = false
	cfg.EnableTLSFallback = false

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{BaseConfig: cfg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := conn.Start(ctx); err != nil {
		fmt.Println(err)
		return
	}
	defer func() { _ = conn.Stop() }()

	summary, err := conn.RequestAccountSummary(ctx, 2*time.Second)
	if err != nil {
		fmt.Println(err)
		return
	}
	if err := conn.RequestAccountUpdates(summary.AccountID); err != nil {
		fmt.Println(err)
		return
	}

	var positions []*ibkr.RawPosition
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		var health ibkr.PortfolioStreamHealth
		positions, health, err = conn.CachedPositionsWithHealth()
		if err != nil {
			fmt.Println(err)
			return
		}
		if !health.InitialCompletedAt.IsZero() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	var nlv float64
	if summary.NetLiquidation != nil {
		nlv = *summary.NetLiquidation
	}
	fmt.Printf("ready=%v account=%s nlv=%.2f %s\n",
		conn.IsReady(), summary.AccountID, nlv, summary.BaseCurrency)
	for _, pos := range positions {
		fmt.Printf("%s %s %.0f @ %.2f\n",
			pos.Contract.Symbol, pos.Contract.SecType, pos.Position, pos.AverageCost)
	}
	// Output:
	// ready=true account=U1234567 nlv=105000.00 USD
	// SYNA STK 100 @ 48.00
}

func ExampleConnector_FetchMarketSnapshot() {
	sim, err := twssim.Listen(twssim.Options{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer sim.Close()

	cfg := ibkr.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = sim.Port()
	cfg.ClientID = 2
	cfg.AutoReconnect = false
	cfg.EnableTLSFallback = false

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{BaseConfig: cfg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := conn.Start(ctx); err != nil {
		fmt.Println(err)
		return
	}
	defer func() { _ = conn.Stop() }()

	snap, err := conn.FetchMarketSnapshot(ctx, "SYNA", 2*time.Second)
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Printf("%s bid=%.2f ask=%.2f last=%.2f\n",
		snap.Symbol, *snap.Bid, *snap.Ask, *snap.Last)
	// Output:
	// SYNA bid=49.99 ask=50.01 last=50.00
}

func ExampleConnector_PreviewOrderWhatIf() {
	sim, err := twssim.Listen(twssim.Options{})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer sim.Close()

	cfg := ibkr.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = sim.Port()
	cfg.ClientID = 3
	cfg.AutoReconnect = false
	cfg.EnableTLSFallback = false

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{BaseConfig: cfg})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := conn.Start(ctx); err != nil {
		fmt.Println(err)
		return
	}
	defer func() { _ = conn.Stop() }()

	res, err := conn.PreviewOrderWhatIf(
		ctx,
		&ibkr.Contract{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"},
		&ibkr.RawOrder{Action: "BUY", TotalQty: 10, OrderType: "LMT", LmtPrice: 50.10, LmtPriceSet: true, TIF: "DAY", Account: twssim.DefaultAccount},
	)
	if err != nil {
		fmt.Println(err)
		return
	}

	var comm float64
	if res.Margin.Commission != nil {
		comm = *res.Margin.Commission
	}
	fmt.Printf("status=%s commission=%.2f %s working_orders=%d\n",
		res.Status, comm, res.Margin.CommissionCurrency, len(sim.Book().Orders()))
	// Output:
	// status=accepted commission=1.00 USD working_orders=0
}
