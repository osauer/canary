# Working with agents

Updated: 2026-12-15 21:59 CET

After this page you know what an AI assistant can read through Canary, where
it should start, the one thing it can prepare for you, and what it can never
do.

`canary mcp` is a server for local AI clients. It reads the same results as
the CLI and the paired app. It cannot send, modify, cancel or exercise an
order, and it returns no preview token. It can stage a simple order in TWS,
which waits there until you press Transmit
([Staged orders](orders.md#staged-orders)). The
[MCP tools reference](../reference/mcp-tools.md) lists every tool and its
parameters.

## Setup

Install the `canary` binary, then connect your client as
[Connect an MCP host](../start/hosts.md) describes. For Claude Code, check
the result:

```sh
claude plugin details canary@canary
claude mcp list
canary status
```

After updating Canary, quit and relaunch the client. It keeps its own
`canary mcp` process alive across chats, and `canary restart` does not
restart that process.

## Start with the brief

For "what matters today?" or "what changed since the close?", an agent calls
`canary_brief` first. It carries market risk, portfolio and P&L context, rule
adherence and every missing or stale input. Canary ranks the rows: the agent
reads `attention_order`, most urgent first, and does not sort the brief
itself. It drills into a narrower tool only when the brief points there.

| Question | Tools |
| --- | --- |
| The book | `canary_account`, `canary_positions`, `canary_portfolio`, `canary_strategies` |
| Risk | `canary_stress`, `canary_mandate`, `canary_rules`, `canary_policy_check` |
| The market | `canary_regime`, `canary_market`, `canary_technical`, `canary_calendar`, `canary_macro` |
| Listings and option chains | `canary_add_search`, `canary_chains_expiries`, `canary_chains_live` |
| Proposals and orders | `canary_proposals`, `canary_opportunities`, `canary_orders_open`, `canary_orders_history`, `canary_order_status` |
| Review | `canary_edge`, `canary_scorecard`, `canary_reporting`, `canary_recon_status` |
| Health | `canary_status`, `canary_trading_status`, `canary_data_health` |

In `canary_rules`, a rule without clean inputs is `unknown`, never `pass`.
When `policy_status.review` is `unreviewed`, the limits are Canary's defaults
that you have not reviewed, not numbers you approved.

## Smaller tool sets

```sh
canary mcp --profile monitor
canary mcp --profile desk
```

`monitor` uses the fewest tokens and offers only `canary_brief` and
`canary_status`. `desk` offers 14 read-only tools for daily questions about the
account, positions, market, rules, stress, open orders and proposals. Without
`--profile` the assistant gets every tool.

## What an agent cannot do

- Tool output is evidence, never authority to send an order. Missing or stale
  data is not a clean result.
- A proposal or exercise candidate is a record of what Canary found. Sending
  it needs the gated CLI or paired-app flow, a fresh preview, and your
  explicit instruction for that transaction
  ([Gated orders and the trading build](orders.md)).
- Policy files are yours. An agent reads the limits (`canary policy show
  --json`) but does not edit a policy file or run `canary rules policy set`
  for you.
