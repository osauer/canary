# Canary for Claude Code and Cowork

Canary is an open-source program that runs on your own computer and watches
the risk in an Interactive Brokers account. This plugin connects Claude Code
and Cowork to it. Claude can read a daily brief, whether markets are calm or stressed,
how the portfolio would fare in a sell-off, the account, positions, option
chains, the user's own trading rules and order history.

When the user asks, Claude can stage an order in Trader Workstation (TWS): it
waits there unsent until the user presses Transmit. The plugin's tools cannot
send, change or cancel an order, and neither can the standard `canary`
program. A separately published trading build can; the plugin's hook blocks
those commands unless the user has turned trading on in that build.

## Requirements

- The `canary` program, installed separately from the project's GitHub
  releases. The install guide is at https://osauer.dev/canary/docs/start/install.html.
- IB Gateway or TWS, normally on the same computer, for account data.
  Without them, Claude can still draft a Canary bug report
  (`canary_feedback`).

## Install

In Claude Code:

```
/plugin install canary --marketplace osauer/canary
```

The plugin's tools load in Claude Code, and in Cowork when the session runs
on your own computer. Chat in the Claude desktop app does not load a plugin's
local tools; connect it with `canary setup claude-desktop` instead, as the
guide at https://osauer.dev/canary/docs/start/hosts.html describes.

## What the plugin runs

Paths below are given from the repository root; in an installed plugin the
same files sit directly in the plugin's folder.

- An MCP server: `claude-plugin/scripts/canary-mcp.sh` finds the installed `canary`
  program (`CANARY_BIN`, then
  `PATH`, then `~/.local/bin`, `/opt/homebrew/bin` and `/usr/local/bin`) and
  starts `canary mcp`. Its tools start the local Canary daemon if it is not
  running; on macOS a launchd agent keeps the daemon running. The plugin
  downloads nothing; if `canary` is missing it prints a link to the install
  guide and stops.
- One tool, `canary_reporting_setup`, opens a temporary page on 127.0.0.1
  where the user connects IBKR statements. The statement token is typed into
  that page, never into the chat.
- A SessionStart hook, `claude-plugin/hooks/session-start.sh`, that runs `canary version`
  and warns when `canary` is missing or its version differs from the plugin's.
- A PreToolUse hook on shell commands, `claude-plugin/hooks/pre-tool-use.sh`, which runs
  the check in `claude-plugin/hooks/canary-pre-tool-use.sh` with all its output on standard
  error, so it can only block, never answer for the user. It reads the
  command Claude is about to run, blocks broker-changing `canary`
  commands unless trading is turned on, and blocks shell commands that change
  Canary's risk limits or settings. For a broker-changing command it asks the
  local `canary` program for its trading status.
- A skill, `claude-plugin/skills/canary`, that tells Claude which tool to read first.

## What it sends and where

Canary needs no account with its maintainer and sends no telemetry. Tool
results, including balances, positions and orders, go to Claude and so
to Anthropic as part of the conversation.

The local daemon talks to IB Gateway or TWS and fetches public data: earnings
dates from Nasdaq by ticker, bond details from TreasuryDirect or OpenFIGI by
identifier, German bill factsheets by ISIN, and public files from Nasdaq,
FINRA, FRED, CBOE, the Federal Reserve, the US Treasury, BLS, BEA, the New
York Fed, the ECB, Wikipedia and GitHub Releases. These requests carry no
account number, quantity or balance, but a ticker or bond identifier can let
the service infer that the name is held or being considered.

If the user sets them up, two features contact IBKR's own services.
Statement reconciliation fetches the user's statements from IBKR's Flex
service; the statement token the user typed into Canary's setup page stays
on the user's computer and goes only to IBKR. The cash ledger reads the
account's currency balances over the user's own IBKR Web API session,
through a local Client Portal Gateway or `api.ibkr.com`, and the sign-in the
user set up for it goes nowhere else. Two phone-app
features are off unless the user turns them on: the remote relay passes the
app's traffic, account fields included, through a server the maintainer runs
at its default address, and Web Push sends redacted alerts through the
browser's push service.

Canary keeps logs and a local database of account state under
`~/.local/state/ibkr/`. The privacy notice lists every connection and how to
delete local data: https://osauer.dev/canary/privacy/

## Licence and support

MIT licence. Source, issues and security reporting:
https://github.com/osauer/canary
