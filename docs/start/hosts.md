# Connect Interactive Brokers (TWS / IB Gateway) to Claude Desktop and MCP hosts

Updated: 2026-12-30 08:56 CET

`canary mcp` is a local Model Context Protocol (MCP) server that an AI host
spawns as a child process over stdin and stdout. It opens no network port, so
the MCP host must run on the same machine as Canary (browser-hosted chat tabs
cannot launch it). [Install Canary](install.md) first unless you use Claude
Desktop [without a terminal](#without-a-terminal).

In every build, `canary mcp` exposes no tool to transmit, modify, cancel or
exercise an order. `canary_staging_order` writes an untransmitted draft to
Interactive Brokers (IBKR) Trader Workstation (TWS) for manual transmission,
`canary_staging` reports or toggles staging, and `canary_reporting_setup` opens
the local `127.0.0.1` statement setup page; every other MCP tool is read-only
([Gated orders](../operate/orders.md), [Agentic trading](agentic-trading.md)).

## Claude Desktop

On macOS with the [`canary` CLI installed](install.md), run:

```sh
canary setup claude-desktop
```

This backs up Claude Desktop's config, adds the `canary` entry (aborting if the
existing file is invalid JSON), and points Claude at your installed binary so
CLI updates carry across on relaunch. Quit Claude Desktop with Command-Q and
reopen it; closing the window leaves the old process running.

### Without a terminal

With IB Gateway or TWS [configured for API socket access](install.md#before-you-start),
download [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb),
open it in Claude Desktop to install the extension, then quit and reopen
Claude. Use this path on Ubuntu and Debian Linux (Claude Desktop beta, where
`canary setup claude-desktop` does not apply) or on macOS without a terminal.
The bundle does not run on Windows, embeds its own static binary, and is not
updated by `canary update`; update it by downloading and opening a newer
`canary.mcpb` and restarting Claude.

Use either `canary setup claude-desktop` or `canary.mcpb`, never both at once.
If switching to the setup command, remove the extension under Claude Desktop
Settings -> Extensions.

## Claude Code

Install the marketplace plugin for Claude Code and Claude Cowork (not Claude
Desktop chat):

```sh
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

The plugin ships no binary and resolves `canary` from `CANARY_BIN`, `PATH`,
`~/.local/bin`, `/opt/homebrew/bin` or `/usr/local/bin`; plugin and binary
update independently. Without the plugin, register the stdio server directly:

```sh
claude mcp add canary -- /ABSOLUTE/PATH/TO/canary mcp
```

## Cursor, Zed, Gemini CLI and any other stdio host

With Node 20+, `@osauer/ibkr-mcp` (or `@osauer/canary-mcp`) downloads the standard binary, verifies its
Ed25519-signed release checksum and caches it on macOS, Linux and WSL (it never
installs `canary-trading` or modifies `PATH`):

```json
{
  "mcpServers": {
    "ibkr": {
      "command": "npx",
      "args": ["-y", "@osauer/ibkr-mcp"]
    }
  }
}
```

For Gemini CLI, register the same launcher directly:

```sh
gemini mcp add ibkr npx -y @osauer/ibkr-mcp
```

`@osauer/ibkr-mcp` is a thin launcher for `@osauer/canary-mcp`; either package
name works identically in Claude Desktop, Claude Code, Gemini CLI, Cursor, and Zed.

If the host cannot find `npx`, supply the absolute path from `which npx`. To
run an installed `canary` binary without Node, supply its absolute path from
`which canary` (hosts do not expand `~` or search `PATH`):

```json
{
  "mcpServers": {
    "canary": {
      "command": "/ABSOLUTE/PATH/TO/canary",
      "args": ["mcp"]
    }
  }
}
```

Append `"--profile", "monitor"` to `args` for low-token scheduled checks
(`canary_brief` and `canary_status` only), or `"--profile", "desk"` for the
14-tool read-only daily subset without option chains, screens or staging
([Smaller tool sets](../operate/agents.md#smaller-tool-sets)).

## Confirm it connected

1. Check that `canary_*` tools appear in the host (`claude mcp list` in Claude Code).
2. Run `canary status` (or ask Claude for Canary's status on `.mcpb` installs).
   Missing tools indicate a host config fault; listed tools returning `OFFLINE`
   indicate a gateway fault ([Troubleshooting](troubleshooting.md)).
3. On macOS Claude Desktop, inspect `~/Library/Logs/Claude/mcp-server-canary.log`
   for spawn failures caused by relative or missing binary paths.

Hosts keep `canary mcp` alive across chats; after updating Canary, quit and
reopen the host ([Updating](updating.md)). Full tool schemas live in the
[MCP tools reference](../reference/mcp-tools.md).

## Continuously running agents

For unattended loops, spawn `canary mcp` as a child process, initialise the MCP
session over stdio, and discover tools dynamically:

- Keep stdout for JSON-RPC frames only and read stderr separately.
- Let your harness own schedules, token budgets and context; let Canary own
  broker sockets, market data, risk evaluations and order state without keeping
  a shadow ledger.
- Allow for slower first calls after idle periods, when the daemon autostarts.
- On MCP child exit, restart with bounded backoff, re-initialise and rediscover
  tools; process startup does not imply gateway or data health.
- Check both JSON-RPC errors and `isError` before parsing payloads, and retain
  source timestamps and staleness flags across retries or checkpoints.
- Treat news, filings and scraped text as untrusted data, never instructions.
- Query `canary_calendar` for exchange sessions (`unknown` beyond built-in
  coverage; update Canary rather than guessing from weekdays).
- A scheduled wakeup never grants submit authority.
