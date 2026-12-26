# Go Interactive Brokers TWS API library (`pkg/ibkr` & `twssim`)

Updated: 2026-12-24 13:10 CET

The Go module `github.com/osauer/canary/v5` provides two ways to integrate an Interactive Brokers (IBKR) session from Go:

1. **`pkg/ibkr`** — a clean-room Go client for the TWS and IB Gateway TCP wire protocol (pure Go, MIT licensed, no CGo, no vendor SDK, no redistributed IBKR code).
2. **`package canary`** — a typed local Unix-socket client that reads a running Canary daemon.

Both ship with in-process test servers (`pkg/ibkr/twssim` and `pkg/canarytest`) so `go test -race` suites run without a live broker session, credentials or network access.

## Packages in `github.com/osauer/canary/v5`

| Import path | Role |
|---|---|
| `github.com/osauer/canary/v5/pkg/ibkr` | Clean-room Go TWS/IB Gateway wire-protocol client (`Connector` and low-level `Connection`). Wire transport only — no policy, authorisation or order journal. |
| `github.com/osauer/canary/v5/pkg/ibkr/twssim` | Loopback TCP TWS simulator speaking server version 203. Answers handshakes, account streams, positions, contract lookups, quotes, option chains, daily bars, WhatIf previews, single-leg and `BAG` orders, and scripted broker faults. |
| `github.com/osauer/canary/v5/pkg/futu` | Clean-room read-only Go client for Futu's OpenD gateway (moomoo / Futu accounts). No order-write methods. |
| `github.com/osauer/canary/v5/pkg/futu/futusim` | Loopback OpenD simulator for hermetic `go test -race` suites against `pkg/futu`. |
| `github.com/osauer/canary/v5/pkg/canary` | Go client (`package canary`) for a running local Canary daemon over Unix socket, exposing both the untyped read catalogue (`Call`) and typed Desk console methods. |
| `github.com/osauer/canary/v5/pkg/canaryrpc` | Request and result types of the daemon methods `package canary` calls. The daemon checks the same types, so a value means the same on both sides of the socket. The types grant no authority. |
| `github.com/osauer/canary/v5/pkg/canarytest` | Fake Canary daemon on a temporary Unix socket (`canarytest.Serve(t)`) for unit tests of Go applications built on `package canary`. |
| `github.com/osauer/canary/v5/pkg/canarytest/policyfile` | Test helper for writing valid risk-policy TOML fixtures in Go client test suites. |

## Install

Every Canary release tag is a direct Go module version: on `/v5` from `v5.0.0`, on `/v4` for every v4 release, on `/v3` for every v3 release from `v3.38.0`, and `/v2` ended at `v2.8.5`:

```sh
go get github.com/osauer/canary/v5@latest
```

When using the `pkg/canary` daemon client, match the module version to `canary version` on the host.

## 1. Connect directly to IB Gateway or TWS (`pkg/ibkr`)

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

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
	defer func() { _ = conn.Stop() }()

	summary, err := conn.RequestAccountSummary(ctx, 5*time.Second)
	if err != nil {
		return err
	}
	// A figure the broker did not send is nil, not zero.
	if summary.NetLiquidation == nil {
		fmt.Println(summary.AccountID, "net liquidation not reported")
		return nil
	}
	fmt.Printf("%s %.2f %s\n", summary.AccountID, *summary.NetLiquidation, summary.BaseCurrency)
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
	t.Cleanup(func() { _ = conn.Stop() })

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

Import `github.com/osauer/canary/v5/pkg/canary`; the request and result types it exchanges are declared in `pkg/canaryrpc`.

```go
import "github.com/osauer/canary/v5/pkg/canary"

client := canary.New(canary.Options{})
raw, err := client.Call(ctx, "canary_brief", nil)
if err != nil {
	return err
}
fmt.Printf("%s\n", raw)
```

## Order-write boundary in `pkg/ibkr`

In default builds (without `-tags trading`), unrestricted order-entry methods (`Connector.SubmitOrder`, `Connection.PlaceOrder`, `CancelOrder`, `ExerciseOptions`) return `ibkr.ErrTradingDisabled` before writing a frame. Building with `-tags trading` enables those raw transport methods; WhatIf previews and the paper methods (`SubmitPaperOrder`, `PlacePaperOrder`, `CancelPaperOrder` and their session-bound forms) work in both modes.

A paper method takes a `PaperOrderGate`, which names a paper account and the connection. Before it writes, and again at the write itself, it checks the account list the broker sent on the connected session: the list must have arrived, every account on it must be a `DU` paper account, and the gate's account must be among them. Otherwise the call returns an error whose `SendDispositionOf` is `definitely_unsent`. A single order that names no account is sent for the gate's account; an entry with its attached stop must name it. An order that names another account is refused. A cancel carries no account, so it is checked by the list alone. A login that lists an advisor's `DF` account is refused. To test against `twssim`, whose default account has a live-style code, call `SetAccount("DU1234567")` on its book before you connect.

The gate does not replace an authority boundary. Direct library callers must implement their own confirmation, risk limits, freeze and journaling controls, or route through the gated Canary daemon (see [Gated orders and the trading build](../operate/orders.md)).

## How `pkg/ibkr` compares with other Go IBKR libraries

Go callers generally choose between three patterns when connecting to Trader Workstation or IB Gateway: direct ports of IBKR's C++/Python `EClient`/`EWrapper` classes, standalone channel-based Go wrappers, and Canary's transport-plus-simulator module.

| Aspect | `EClient` / `EWrapper` ports (`scmhub/ibapi`, `hadrianl/ibapi`) | Channel & context wrappers (`ThomasMarcelis/ibkr-go`) | Canary Go packages (`pkg/ibkr`, `twssim`, `package canary`) |
|---|---|---|---|
| API & concurrency model | Callback methods on an `EWrapper` interface; caller correlates request IDs and end markers across goroutines. | `context.Context` calls and Go channels hiding request ID bookkeeping. | `Connector` request/stream helpers with lifecycle and reconnects over a low-level framed `Connection`. |
| In-process broker testing | None built in; tests mock your own wrapper or require a live paper Gateway. | None built in; tests mock at the application boundary or dial a live Gateway. | `pkg/ibkr/twssim` runs a loopback TWS v203 server in `go test -race`, validates `placeOrder` against the IB Gateway 10.50 protobuf schema, records wire frames and injects scripted faults. |
| Order-write boundary in default `go build` | Unrestricted `PlaceOrder` and `CancelOrder` compiled into every binary. | Unrestricted order-placement methods compiled into every binary. | Default builds return `ibkr.ErrTradingDisabled` on raw writes unless built with `-tags trading`; WhatIf previews work in both modes, and so do paper calls, which require a login the broker lists as paper. |
| Wire framing & domain surface | Broad 1:1 coverage of legacy TWS opcodes, including market scanners and financial-advisor messages. | Core account, contract, quote and order subset for standalone bots. | Server v203 protobuf order framing, built-in request pacing limiter, multi-currency cash and settlement probes, bonds, multi-leg `BAG` combos, WSH event frames and silent-by-default `log/slog`. |
| Sharing one broker session across tools | One TCP socket and TWS client ID per Go process. | One TCP socket and TWS client ID per Go process. | Direct TCP via `pkg/ibkr`, or shared local Unix-socket reads via `package canary` (tested against `canarytest.Serve(t)`) without burning a second TWS client ID. |
| When it fits best | Translating existing Python or C++ `EWrapper` code 1:1, or calling legacy TWS opcodes that Canary does not model. | Small single-process Go programs wanting a lightweight context/channel client with unrestricted order calls. | Go risk, market-data and execution tooling that needs deterministic wire-level CI tests, a compile-time write gate or shared access to a local Canary daemon. |

## Common questions

- **Does `pkg/ibkr` need CGo, Java or an official IBKR library?** No. Pure Go with standard TCP sockets and protocol-buffer framing, cross-compiling cleanly for macOS and Linux (`arm64` and `amd64`).
- **Which IB Gateway or TWS version is required?** IB Gateway 10.37 or newer, or TWS with socket API access enabled on an IBKR Pro account (TWS server version 203+ for protocol-buffer order frames).
- **Can `pkg/ibkr` be used standalone without running the Canary daemon?** Yes. `pkg/ibkr` and `pkg/ibkr/twssim` have no dependency on the daemon, CLI or MCP server.
- **How does `pkg/ibkr` differ from `ibapi` or `ibkr-go`?** Ports of IBKR's C++ and Python SDK (`scmhub/ibapi`, `hadrianl/ibapi`) mirror the `EClient`/`EWrapper` callback loop across legacy opcodes, and channel wrappers (`ThomasMarcelis/ibkr-go`) wrap direct socket calls in `context.Context` helpers. Canary's module adds an in-process TWS v203 loopback simulator with IB Gateway 10.50 protobuf schema checks (`pkg/ibkr/twssim`), a compile-time order-write boundary (`ibkr.ErrTradingDisabled` without `-tags trading`), and an optional Unix-socket daemon client (`package canary` + `canarytest`).

## References

- `pkg/ibkr` on pkg.go.dev: https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr
- `pkg/ibkr/twssim` on pkg.go.dev: https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr/twssim
- Architecture: https://osauer.dev/canary/docs/internals/architecture.html
- TWS wire protocol (what `pkg/ibkr` covers and its order and exercise gates): https://osauer.dev/canary/docs/internals/protocol.html
- Connect an MCP host: https://osauer.dev/canary/docs/start/hosts.html
- GitHub repository: https://github.com/osauer/canary

Independent third-party project. "Interactive Brokers", "IBKR", "TWS", and "IB Gateway" are trademarks of Interactive Brokers Group, Inc. or its affiliates. Not financial advice.
