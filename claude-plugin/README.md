# Canary for Claude Code

Canary is an open-source, local risk desk for an Interactive Brokers account.
This plugin connects Claude Code to it. Claude can read a daily brief, the
market regime, portfolio stress, the account, positions, option chains, the
user's own trading rules and order history. When the user asks, Claude can
also stage one order in Trader Workstation (TWS) as an untransmitted line.
Nothing reaches the market until the user presses Transmit in TWS. The
plugin cannot send, change or cancel an order.

## Requirements

- The `canary` program, installed separately from the project's GitHub
  releases. The install guide is at https://osauer.dev/canary/docs/start/install.html.
- IB Gateway or TWS running on the same computer, for account data. Without
  them, `canary_status` and `canary_feedback` still answer.

## What the plugin runs

- An MCP server: `scripts/canary-mcp.sh` finds the installed `canary`
  program (`CANARY_BIN`, then `PATH`, then the usual install folders) and
  starts `canary mcp`. It downloads nothing; if `canary` is missing it prints
  the install command and stops.
- A SessionStart hook, `hooks/session-start.sh`, that warns when `canary` is
  not installed or its version differs from the plugin's.
- A PreToolUse hook on shell commands, `hooks/canary-pre-tool-use.sh`. It
  reads the command Claude is about to run and blocks broker-changing
  `canary` commands unless the user has enabled trading, and blocks edits to
  the user's limits and settings. For a broker-changing command it asks the
  local `canary` program for its trading status.
- A skill, `skills/canary`, that tells Claude which tool to read first.

## What it sends and where

Canary has no account with its maintainer and sends no telemetry. Tool
results go to Claude Code. The local `canary` daemon talks to IB Gateway or
TWS on this computer and fetches public data: earnings dates from Nasdaq by
ticker, bond details from TreasuryDirect or OpenFIGI by identifier, and
public market, rates and macro files. Those requests carry no account
number, quantity or balance. The optional remote relay for the phone app is
off unless the user turns it on.

The full data map is in the privacy notice:
https://osauer.dev/canary/privacy/

## Licence and support

MIT licence. Source, issues and security reporting:
https://github.com/osauer/canary
