# Your first session

Updated: 2026-12-17 09:23 CET

Run Canary's core read commands once against a connected Interactive Brokers
(IBKR) IB Gateway or Trader Workstation (TWS) session
([Install and first run](install.md)). Every command below is read-only; sample
figures are synthetic.

## 1. Check gateway and statement health

Verify the broker session and statement pipeline:

```sh
canary status
canary reporting status
```

```text
Canary  READY
Trading        disabled

Broker
  Session        DU0000000 (PAPER) via 127.0.0.1:4002, client 15
```

`READY` with `Trading disabled` confirms a healthy read session
([status row guide](install.md#check-it-worked-canary-status); if `OFFLINE`,
see [Troubleshooting](troubleshooting.md)). Statement-backed features
(reconciliation, statement equity, Canary Edge, FX contribution and cash rates)
require an IBKR Activity Flex Query configured via `canary setup reporting`
([Set up broker reporting](reporting.md)); `canary reporting status` prints any
required `action` or `missing` fields.

## 2. Read the account and book

Inspect account balances and grouped positions:

```sh
canary account
canary positions --by underlying
```

```text
Account  DU0000000 · base=EUR · paper · type=INDIVIDUAL
  Net liquidation         € 250,000.00
  Daily P&L                   € 500.00
```

Canary binds to a single account (multi-account logins without a `[gateway].account`
pin are refused, never pooled). Position amounts stay in native currency,
omitted broker fields remain missing rather than zero, and the table footer
stamps the `as of` observation time.

## 3. Read the daily brief

Run the pre-open and post-close summary:

```sh
canary brief
```

```text
Daily brief · 6 Nov 14:00 CET
  Markets read constructive with one unconfirmed stress signal; the book needs
  one review before the open.

Needs review
  SYNA concentration is 42.0% of net liquidation, above rule 1's act level
    of 40%; review the position size before adding exposure.
```

The brief summarises market state and book readiness, ranks items needing
review, and separates data-coverage gaps while preserving original timestamps.
Use `canary brief --details`, `canary regime --explain` and
`canary stress --details` to inspect source evidence.

## 4. Check rules, policy and reconciliation

Inspect rulebook breaches, risk-policy status and statement reconciliation:

```sh
canary rules
canary policy show
canary recon show
```

- `canary rules` ranks rulebook breaches (`ACT`, `WATCH`, then `?` for missing
  inputs, which never count as passing).
- `canary policy show` inspects `risk-policy.toml`; fresh installs show
  `NOT ARMED` until you replace the placeholder capital figures
  ([Trading policy](../understand/policy.md)).
- `canary recon show` compares retained Flex statements against declared
  deposits and withdrawals ([Reconciliation](../operate/reconciliation.md)).

## 5. Inspect proposals, exercises and open orders

List drafted protective proposals, option-exercise candidates and open orders:

```sh
canary proposals list
canary opportunities list
canary orders open
```

These commands list suggested protective closes/trims (plus cash-sweep rows if
enabled), held options worth exercising, and working orders from both Canary's
journal and the broker. Listing sends nothing
([Gated orders and the trading build](../operate/orders.md)).

## 6. Analyse a symbol

Check trend, relative strength against SPY, range and volume on a named ticker:

```sh
canary technical SYNA
```

Prints trend, relative strength against SPY, daily range and volume for named
stocks or ETFs; symbols with incomplete history report `partial` or `error`.

## 7. Query through an MCP host

Ask natural-language questions in your Model Context Protocol (MCP) host; the
model selects from the [MCP tools](../reference/mcp-tools.md)
([Working with agents](../operate/agents.md)):

| Question | Typical tool |
| --- | --- |
| "What needs attention today?" | `canary_brief` |
| "How does my account look?" | `canary_account`, `canary_positions` |
| "Is broker reporting ready?" / "Set up Canary broker reporting" | `canary_reporting` / `canary_reporting_setup` |
| "What did my past trades deliver?" | `canary_edge` |
| "Which rulebook inputs are unknown?" | `canary_rules` |
| "Are there protection or exercise candidates?" | `canary_proposals`, `canary_opportunities` |
| "Why is an order still open?" | `canary_orders_open`, `canary_order_status` |

## Try without TWS (synthetic demo)

With Go installed and a clone of the [repository](https://github.com/osauer/canary),
`cmd/canary-sim` runs the real daemon against a synthetic loopback simulator
(`U1234567`) inside `/tmp/canary-demo-*` without touching `~/.config/ibkr` or
`~/.local/state/ibkr`:

```sh
go run ./cmd/canary-sim demo
go run ./cmd/canary-sim exec brief
go run ./cmd/canary-sim exec rules --json
```

To test over stdio in an MCP host without an IBKR login:

```json
{
  "mcpServers": {
    "canary-demo": {
      "command": "go",
      "args": ["run", "github.com/osauer/canary/v5/cmd/canary-sim@latest", "mcp"]
    }
  }
}
```

Next: [The daily desk](../operate/daily-desk.md) · [Sensors](../understand/sensors.md) · [Updating](updating.md).
