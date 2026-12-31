# Agentic trading on an Interactive Brokers account

Updated: 2026-12-15 21:59 CET

An AI agent connected to Canary can read your Interactive Brokers (IBKR)
portfolio and market sensors, poll on a schedule, inspect risk proposals and
stage an untransmitted draft in Trader Workstation (TWS). Every transmitted
order stays your decision.

## Standard build and MCP boundary

With IB Gateway 10.37+ or TWS running ([Install and first run](install.md)) and
a Model Context Protocol (MCP) host connected ([Connect an MCP host](hosts.md)),
an assistant can:

- Read the daily brief, positions, underlying exposure, portfolio stress, the
  20-rule rulebook, exchange calendars (including Tokyo and Hong Kong lunch
  breaks) and order history, with source and age attached to every figure.
- Run low-token scheduled checks via `canary mcp --profile monitor`
  (`canary_brief` and `canary_status` only).
- Inspect Canary's drafted protection proposals and work out candidate trades.
- Stage an untransmitted limit day draft in TWS for a stock, an ETF, a single
  option contract or a debit roll of a held long option into a later expiry via
  `canary_staging_order`, awaiting manual Transmit in TWS
  ([Staged orders](../operate/orders.md#staged-orders)).

Standard downloads contain no compiled path that transmits an order to the
market, and no MCP tool transmits, modifies or cancels an order in any build.

## What it takes to send an order

1. Install the separate opt-in `canary-trading` archive (experimental, provided
   as-is).
2. Set `[trading].mode` (`paper` first) and pin `[gateway].account` and
   `[gateway].client_id` in `~/.config/ibkr/config.toml`.
3. Review `[order_limits]` in `~/.config/ibkr/policies/risk-policy.toml`; a
   missing required limit blocks every preview.
4. Instruct the agent in your current turn to execute that exact trade (prior
   turns, plans and proposals carry no authority).
5. Let the agent run the gated CLI preview (IBKR WhatIf) and submit. Canary
   verifies pins, preview token, limits, mandate gates and `trading.freeze`,
   and journals the order with `origin = "agent"`.

Canary enforces risk limits, not chat intent: once `canary-trading` is enabled,
any shell-capable agent can invoke the CLI within your limits, so grant shell
access only to agents you trust. In Claude Code, the plugin's `PreToolUse` hook
also blocks unready or chained write commands and blocks edits to policy limits
or safety settings ([Gated orders and the trading build](../operate/orders.md)).

## Pre-authorised rules, custom loops and regional accounts

In `canary-trading`, close/reduce buckets and cash-sweep bill orders listed in
your policy files still wait for manual confirmation unless a standing
authority is signed on a paired device through Canary Desk (private); nothing
ships armed ([Protection](../operate/protection.md#pre-authorised-buckets)).
For custom unattended MCP harnesses, see
[Continuously running agents](hosts.md#continuously-running-agents). For HKD,
SGD and JPY base accounts and cross-currency preview limits, see
[Hong Kong and Singapore accounts](ibkr-hong-kong-singapore.md).
