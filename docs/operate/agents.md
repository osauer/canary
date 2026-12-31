# Working with agents

Updated: 2026-12-15 21:59 CET

`canary mcp` serves local Model Context Protocol (MCP) clients from the same
daemon snapshots as the CLI and paired app. It exposes no tool to transmit,
modify, cancel or exercise an order and mints no preview token; apart from
`canary_reporting_setup` and untransmitted Interactive Brokers (IBKR) Trader
Workstation (TWS) draft staging ([Staged orders](orders.md#staged-orders)),
every tool in the [MCP tools reference](../reference/mcp-tools.md) is
read-only.

## Setup

Install `canary` and configure your host ([Connect an MCP host](../start/hosts.md)).
In Claude Code, verify registration with:

```sh
claude plugin details canary@canary
claude mcp list
canary status
```

Hosts keep `canary mcp` alive across chat turns; quit and relaunch the host
after updating Canary.

## Start with the brief

For open-ended portfolio or session questions, agents should call `canary_brief`
first, follow its pre-ranked `attention_order` list without re-sorting, and
drill into narrower tools only where flagged:

| Domain | Tools |
| --- | --- |
| Book | `canary_account`, `canary_positions`, `canary_portfolio`, `canary_strategies` |
| Risk | `canary_stress`, `canary_mandate`, `canary_rules`, `canary_policy_check` |
| Market | `canary_regime`, `canary_market`, `canary_technical`, `canary_calendar`, `canary_macro` |
| Listings & chains | `canary_add_search`, `canary_chains_expiries`, `canary_chains_live` |
| Proposals & orders | `canary_proposals`, `canary_opportunities`, `canary_orders_open`, `canary_orders_history`, `canary_order_status` |
| Post-trade & statements | `canary_edge`, `canary_scorecard`, `canary_reporting`, `canary_recon_status` |
| Health | `canary_status`, `canary_trading_status`, `canary_data_health` |

In `canary_rules`, missing inputs report `unknown` (never `pass`), and
`policy_status.review: "unreviewed"` marks unapproved default thresholds.

## Smaller tool sets

Select a reduced tool profile when registering `canary mcp`:

```sh
canary mcp --profile monitor    # canary_brief and canary_status only (scheduled polls)
canary mcp --profile desk       # 14 read-only daily desk tools (no chains, screens or staging)
```

Omitting `--profile` exposes the full MCP catalogue.

## Operational boundaries

- Tool outputs, proposals and exercise candidates are evidence, never submit
  authority; executing an order requires the gated CLI or paired app, a fresh
  preview token and your current-turn instruction
  ([Gated orders and the trading build](orders.md)).
- Policy files belong to you: agents inspect limits via `canary policy show --json`
  or `canary_policy_check` and never edit policy TOMLs or run
  `canary rules policy set`.
