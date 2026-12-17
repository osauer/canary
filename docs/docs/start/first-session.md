# Your first session

Updated: 2026-12-17 09:23 CET

After this page you have run each of Canary's main reads once and know what its answer means. Every command here only reads. Canary must be installed with IB Gateway or TWS running: [Install and first run](install.md). The samples carry synthetic values.

## 1. Check the connection

```sh
canary status
```

```text
Canary  READY
Trading        disabled

Broker
  Session        DU0000000 (PAPER) via 127.0.0.1:4002, client 15
```

The first line is Canary's verdict. `Trading disabled` is the default: Canary reads your account and sends no orders. `Session` names the account, paper or live, and the port. `OFFLINE` with a `Reason` row means the broker connection is not up; see [Troubleshooting](troubleshooting.md). [Install and first run](install.md#check-it-worked-canary-status) explains the other rows.

A working gateway connection does not give Canary your broker statements. Reconciliation, statement equity, Canary Edge, FX contribution and broker cash rates read them through one Activity Flex Query. Run `canary setup reporting` (or ask Claude to set up Canary broker reporting) to open the local browser setup page, or follow [Set up broker reporting](reporting.md). Then check it:

```sh
canary reporting status
```

The `action` line says what to change, and `missing` lists fields that a statement row proved absent.

## 2. Read the account and book

```sh
canary account
canary positions --by underlying
```

```text
Account  DU0000000 · base=EUR · paper · type=INDIVIDUAL
  Net liquidation         € 250,000.00
  Daily P&L                   € 500.00
```

Both reads name one account and say whether it is paper or live. Each position shows money in its own currency. A value IBKR did not send stays missing; it never reads as zero. A login that carries several accounts is refused, not combined. Check the `as of` time under the positions table before relying on it.

## 3. Read the daily brief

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

The brief opens with one sentence on markets and the book, then lists what needs review, then coverage gaps: inputs Canary could not read. A finding carried over from an earlier read keeps its own time. `canary brief --details` adds the evidence and the state of each source; `canary regime --explain` and `canary stress --details` open the market and portfolio-risk evidence.

## 4. Check the rules and your limits

```sh
canary rules
canary policy show
canary recon show
```

- `canary rules` runs the trading rulebook against the book, most serious first: `ACT`, then `WATCH`, then `?` for a rule whose input could not be read. A `?` is never a pass.
- `canary policy show` reads your risk policy, the capital and loss limits you write in `risk-policy.toml`. On a new install its capital numbers are placeholders, so it reads `NOT ARMED` and lists the decisions still to write (this is about the missing numbers, not about automatic orders). [Trading policy](../understand/policy.md) explains them.
- `canary recon show` compares the broker statements Canary has kept with the deposits and withdrawals you declared. [Reconciliation](../operate/reconciliation.md) explains each line.

None of these commands acknowledges, dismisses or changes anything.

## 5. Look at pending work

```sh
canary proposals list
canary opportunities list
canary orders open
```

Proposals are orders Canary suggests to close or reduce positions, plus the cash sweep's bill orders when you enable it. Opportunities are held options worth exercising. `canary orders open` shows Canary's own order record and the orders the broker reports.

None of these lists can send anything. An order needs the separate trading build, a fresh preview of that exact order, and the daemon checking it again before it sends. It then goes on your instruction for that order, or, for a row you pre-authorised, after its veto window once a standing authority is armed. [Gated orders and the trading build](../operate/orders.md) has the full rules.

## 6. Analyse a named symbol

```sh
canary technical SYNA
```

This gives the trend, strength relative to SPY, the daily range and volume for each stock or ETF you name. A name with incomplete history reads `partial` or `error`; it is not ranked on what is missing.

## 7. Ask through an MCP host

The MCP tools only read, with three exceptions: `canary_reporting_setup` opens the statement setup page in your own browser and takes no input, `canary_staging_order` stages an order in TWS that does nothing until you press Transmit there, and `canary_staging` switches that staging on or off. Ask the question; the host picks the tool.

| Ask | Typical tool |
| --- | --- |
| "What needs attention today?" | `canary_brief` |
| "How does my account look?" | `canary_account`, then `canary_positions` |
| "Is broker reporting ready for reconciliation and Edge?" | `canary_reporting` |
| "Set up Canary broker reporting" | `canary_reporting_setup` |
| "What did my past trades deliver?" | `canary_edge` |
| "Which rulebook inputs are unknown?" | `canary_rules` |
| "Are there protection or exercise candidates?" | `canary_proposals` or `canary_opportunities` |
| "Why is an order still open?" | `canary_orders_open`, then `canary_order_status` |

The [MCP tools reference](../reference/mcp-tools.md) lists every tool, and [Working with agents](../operate/agents.md) covers how an agent should use them.

## Try without TWS (synthetic demo)

If IB Gateway or TWS is not installed yet, run Canary against a simulated broker with the invented account `U1234567`. It boots in `/tmp/canary-demo-*`, never reads `~/.config/ibkr` or `~/.local/state/ibkr`, and removes its temporary directory on exit. The commands below need the Go toolchain, and the first three a clone of the [repository](https://github.com/osauer/canary); the simulator is not part of the installed binary. Every figure it shows is invented, including the prices on real tickers such as SPY and the VIX:

```sh
go run ./cmd/canary-sim demo          # tour brief, positions, rules, proposals, regime, edge, recon
go run ./cmd/canary-sim exec brief    # run a single CLI command against the simulated account
go run ./cmd/canary-sim exec rules --json
```

To evaluate Canary over stdio in an MCP host (Claude Desktop, Claude Code, Cursor, or MCP Inspector) without a broker login:

```json
{
  "mcpServers": {
    "canary-demo": {
      "command": "go",
      "args": ["run", "github.com/osauer/canary/v3/cmd/canary-sim@latest", "mcp"]
    }
  }
}
```

## Where to go next

- [The daily desk](../operate/daily-desk.md) for the recurring workflow.
- [Sensors](../understand/sensors.md) for what each data warning means.
- [Updating](updating.md) to keep Canary current.
