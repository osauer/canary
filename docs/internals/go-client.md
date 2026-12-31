# Go Interactive Brokers TWS API library (`pkg/ibkr` & `twssim`)

Updated: 2026-12-24 13:10 CET

Module `github.com/osauer/canary/v5` provides two pure-Go Interactive Brokers
(IBKR) integration layers (MIT licensed, zero CGo, zero vendor SDK or
redistributed IBKR code), each paired with an in-process test server for
offline `go test -race` suites:

| Import path | Role |
|---|---|
| `github.com/osauer/canary/v5/pkg/ibkr` | Clean-room Trader Workstation (TWS) / IB Gateway TCP wire client (`Connector` and framed `Connection`; transport only, no policy or journal; requires IB Gateway 10.37+ / TWS v203+ on IBKR Pro). |
| `github.com/osauer/canary/v5/pkg/ibkr/twssim` | Ephemeral `127.0.0.1` loopback TWS v203 simulator validating IB Gateway 10.50 protobuf orders, recording frames (`sim.Recorder()`) and injecting faults. |
| `github.com/osauer/canary/v5/pkg/futu` (`pkg/futu/futusim`) | Clean-room read-only Go client and loopback simulator for Futu/moomoo OpenD. |
| `github.com/osauer/canary/v5/pkg/canary` (`pkg/canaryrpc`) | Local Unix-socket client (`package canary`) and shared wire types for querying a running Canary daemon without burning a second TWS client ID. |
| `github.com/osauer/canary/v5/pkg/canarytest` (`policyfile`) | Temporary-socket fake Canary daemon (`canarytest.Serve(t)`) and `risk-policy.toml` fixture helper. |

## Install

Release tags map directly to Go module versions (`/v5` from `v5.0.0`, `/v4` for
v4.x, `/v3` from `v3.38.0`; `/v2` ended at `v2.8.5`). Match the module version
to `canary version` when calling `pkg/canary`:

```sh
go get github.com/osauer/canary/v5@latest
```

## 1. Connect directly to IB Gateway or TWS (`pkg/ibkr`)

Dial the local gateway socket directly without running the Canary daemon
(omitted broker amounts return `nil`, never `0`):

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
	ctx := context.Background()
	cfg := ibkr.DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 4002 // IB Gateway paper (4001 live; TWS: 7497 paper, 7496 live)

	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{
		PreferredClientID: 17,
		BaseConfig:        cfg,
	})
	if err := conn.Start(ctx); err != nil {
		log.Fatal(err)
	}
	defer func() { _ = conn.Stop() }()

	summary, err := conn.RequestAccountSummary(ctx, 5*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	if summary.NetLiquidation == nil {
		fmt.Println(summary.AccountID, "net liquidation not reported")
		return
	}
	fmt.Printf("%s %.2f %s\n", summary.AccountID, *summary.NetLiquidation, summary.BaseCurrency)
}
```

## 2. Test against the loopback TWS simulator (`pkg/ibkr/twssim`)

Run deterministic wire-level unit tests without a broker login (`twssim` refuses
non-loopback addresses and standard live TWS ports):

```go
func TestAccountSummaryAgainstSim(t *testing.T) {
	sim := twssim.Start(t, twssim.Options{})
	host, portStr, _ := net.SplitHostPort(sim.Addr())
	port, _ := strconv.Atoi(portStr)

	cfg := ibkr.DefaultConfig()
	cfg.Host, cfg.Port = host, port
	conn := ibkr.NewConnector(&ibkr.ConnectorConfig{PreferredClientID: 1, BaseConfig: cfg})
	if err := conn.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Stop() })

	summary, err := conn.RequestAccountSummary(context.Background(), 3*time.Second)
	if err != nil || summary.AccountID == "" {
		t.Fatalf("unexpected summary: %v, err=%v", summary, err)
	}
}
```

## 3. Query a running Canary daemon (`package canary`)

Read shared daemon snapshots over the local Unix socket:

```go
import "github.com/osauer/canary/v5/pkg/canary"

client := canary.New(canary.Options{})
raw, err := client.Call(ctx, "canary_brief", nil)
```

## Order-write boundary in `pkg/ibkr`

Without `-tags trading`, raw order writes (`Connector.SubmitOrder`,
`Connection.PlaceOrder`, `CancelOrder`, `ExerciseOptions`) return
`ibkr.ErrTradingDisabled` before writing wire bytes. WhatIf previews and
`PaperOrderGate` methods (`SubmitPaperOrder`, `PlacePaperOrder`,
`CancelPaperOrder`) work in all builds. `PaperOrderGate` verifies before and at
send that the session's managed-account list has arrived, contains only `DU*`
paper accounts, and includes the gate target (rejecting `DF` adviser logins and
mismatched accounts with `definitely_unsent` disposition). Single orders inherit
the gate account, attached-stop entries must name it, and `twssim` tests call
`SetAccount("DU1234567")` before connecting. Direct `pkg/ibkr` callers own their
own risk limits, freeze and journalling unless routing through the gated daemon
([Gated orders](../operate/orders.md)).

## Comparison with other Go IBKR libraries

| Aspect | `EClient`/`EWrapper` ports (`scmhub/ibapi`, `hadrianl/ibapi`) | Channel wrappers (`ThomasMarcelis/ibkr-go`) | Canary (`pkg/ibkr`, `twssim`, `package canary`) |
|---|---|---|---|
| Concurrency & surface | 1:1 legacy opcode callbacks; caller correlates request IDs. | `context.Context` / channel helpers over core bot subset. | Reconnecting `Connector` + framed v203 protobuf `Connection`, request pacer, cash/settlement probes, bonds, `BAG` combos and WSH frames. |
| Hermetic testing | None built in (mock wrapper or live paper Gateway). | None built in. | In-process `pkg/ibkr/twssim` v203 server + `canarytest.Serve(t)`. |
| Default-build order gate | Unrestricted `PlaceOrder`/`CancelOrder` always compiled. | Unrestricted order calls always compiled. | Raw writes gated behind `-tags trading`; WhatIf and `DU*`-verified `PaperOrderGate` available in default builds. |
| Session sharing | One TCP socket and client ID per Go process. | One TCP socket and client ID per Go process. | Direct TCP (`pkg/ibkr`) or shared daemon Unix socket (`package canary`). |

References: [`pkg/ibkr` on pkg.go.dev](https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr) · [`pkg/ibkr/twssim`](https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr/twssim) · [TWS wire protocol](protocol.md) · [Architecture](architecture.md) · [Connect an MCP host](../start/hosts.md).

Independent third-party project; Interactive Brokers, IBKR, TWS and IB Gateway are Interactive Brokers Group, Inc. trademarks. Not financial advice.
