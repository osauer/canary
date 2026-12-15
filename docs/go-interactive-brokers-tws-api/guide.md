# Go Interactive Brokers TWS API library (`pkg/ibkr` & `twssim`)

Updated: 2026-12-15. HTML version: https://osauer.dev/canary/go-interactive-brokers-tws-api/

The Go module `github.com/osauer/canary/v3` provides two ways to integrate an Interactive Brokers (IBKR) session from Go:

1. **`pkg/ibkr`** — a clean-room Go client for the TWS and IB Gateway TCP wire protocol (pure Go, MIT licensed, no CGo, no vendor SDK, no redistributed IBKR code).
2. **`package canary`** — a typed local Unix-socket client that reads a running Canary daemon.

Both ship with in-process test servers (`pkg/ibkr/twssim` and `canarytest`) so `go test -race` suites run without a live broker session, credentials or network access.

## Packages in `github.com/osauer/canary/v3`

| Import path | Role |
|---|---|
| `github.com/osauer/canary/v3/pkg/ibkr` | Clean-room Go TWS/IB Gateway wire-protocol client (`Connector` and low-level `Connection`). Wire transport only — no policy, authorisation or order journal. |
| `github.com/osauer/canary/v3/pkg/ibkr/twssim` | Loopback TCP TWS simulator speaking server version 203. Answers handshakes, account streams, positions, contract lookups, quotes, option chains, daily bars, WhatIf previews, single-leg and `BAG` orders, and scripted broker faults. |
| `github.com/osauer/canary/v3` | Go client (`package canary`) for a running local Canary daemon over Unix socket, exposing the read catalogue without an MCP subprocess. |
| `github.com/osauer/canary/v3/canarytest` | Fake Canary daemon on a temporary Unix socket (`canarytest.Serve(t)`) for unit tests of Go applications built on `package canary`. |

## Install

Since `v3.38.0`, every Canary release tag is a direct Go module version on `/v3` (`/v2` ended at `v2.8.5`):

```sh
go get github.com/osauer/canary/v3@latest
```

When using the root `canary` daemon client, match the module version to `canary version` on the host.

## 1. Connect directly to IB Gateway or TWS (`pkg/ibkr`)

```go
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v3/pkg/ibkr"
)

func run(ctx context.Context) error {
	cfg := ibkr.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 4002 // IB Gateway paper port (4001 live; TWS: 7497 paper, 7496 live)

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{
		PreferredClientID: 17,
		BaseConfig:        cfg,
	})
	if err := conn.Start(ctx); err != nil {
		return err
	}
	defer conn.Stop()

	summary, err := conn.RequestAccountSummary(ctx, 5*time.Second)
	if err != nil {
		return err
	}
	fmt.Println(summary.AccountID, summary.NetLiquidation)
	return nil
}
```

## 2. Test against the loopback TWS simulator (`pkg/ibkr/twssim`)

```go
func TestAccountSummaryAgainstSim(t *testing.T) {
	sim := twssim.Start(t, twssim.Options{})
	host, portStr, _ := net.SplitHostPort(sim.Addr())
	port, _ := strconv.Atoi(portStr)

	cfg := ibkr.DefaultConfig()
	cfg.Host = host
	cfg.Port = port

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{
		PreferredClientID: 1,
		BaseConfig:        cfg,
	})
	ctx := context.Background()
	if err := conn.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Stop)

	summary, err := conn.RequestAccountSummary(ctx, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if summary.AccountID == "" {
		t.Fatal("expected synthetic account ID")
	}
}
```

`twssim` binds only an ephemeral `127.0.0.1` port (refusing non-loopback interfaces and standard live TWS ports), decodes `placeOrder` and `cancelOrder` against the IB Gateway 10.50 protocol-buffer schema, records client frames on `sim.Recorder()`, and supports scripted error faults.

## 3. Query a running Canary daemon (`package canary`)

```go
client := canary.New(canary.Options{})
raw, err := client.Call(ctx, "canary_brief", nil)
if err != nil {
	return err
}
fmt.Printf("%s\n", raw)
```

## Order-write boundary in `pkg/ibkr`

In default builds (without `-tags trading`), unrestricted order-entry methods (`Connector.SubmitOrder`, `Connection.PlaceOrder`, `CancelOrder`, `ExerciseOptions`) return `ibkr.ErrTradingDisabled` before writing a frame. Building with `-tags trading` enables those raw transport methods; WhatIf previews and `PaperOrderGate`-checked paper methods compile in both modes. Direct library callers must implement their own confirmation, risk limits, freeze and journaling controls, or route through the gated Canary daemon (https://osauer.dev/canary/docs/operate/orders.html).

## Common questions

- **Does `pkg/ibkr` need CGo, Java or an official IBKR library?** No. Pure Go with standard TCP sockets and protocol-buffer framing, cross-compiling cleanly for macOS and Linux (`arm64` and `amd64`).
- **Which IB Gateway or TWS version is required?** IB Gateway 10.37 or newer, or TWS with socket API access enabled on an IBKR Pro account (TWS server version 203+ for protocol-buffer order frames).
- **Can `pkg/ibkr` be used standalone without running the Canary daemon?** Yes. `pkg/ibkr` and `pkg/ibkr/twssim` have no dependency on the daemon, CLI or MCP server.

## References

- `pkg/ibkr` on pkg.go.dev: https://pkg.go.dev/github.com/osauer/canary/v3/pkg/ibkr
- `pkg/ibkr/twssim` on pkg.go.dev: https://pkg.go.dev/github.com/osauer/canary/v3/pkg/ibkr/twssim
- Architecture: https://osauer.dev/canary/docs/internals/architecture.html
- Daemon protocol: https://osauer.dev/canary/docs/internals/protocol.html
- Interactive Brokers MCP server guide: https://osauer.dev/canary/interactive-brokers-mcp-server/
- GitHub repository: https://github.com/osauer/canary

Independent third-party project. "Interactive Brokers", "IBKR", "TWS", and "IB Gateway" are trademarks of Interactive Brokers Group, Inc. or its affiliates. Not financial advice.
