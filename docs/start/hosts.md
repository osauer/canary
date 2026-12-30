# Connect an MCP host

Updated: 2026-12-30 08:56 CET

After this page your AI assistant can call Canary's tools.
[Install Canary](install.md) first, unless you use Claude Desktop
[without a terminal](#without-a-terminal).

`canary mcp` is a local server that the assistant's host program starts as a
child process and talks to over stdin and stdout. It opens no network port.
A host entry names the installed `canary` binary by its absolute path with
the single argument `mcp`, or the `npx` launcher shown below, which needs no
install. A browser-based assistant cannot use it,
because the host must run on the same machine as Canary.

The MCP tools read your account. None of them sends an order, in any build. One
stages an order in TWS for you to transmit there.
[Gated orders and the trading build](../operate/orders.md) describes staging
and the confirmed order path.

[Canary vs IBKR's official MCP connector](comparison.md) compares Canary with
IBKR's hosted connector and community wrappers, and
[Agentic trading](agentic-trading.md) explains what an assistant can and cannot
do through these tools.

## Claude Desktop

On macOS, if you have [installed the `canary` command](install.md), run:

```sh
canary setup claude-desktop
```

The command adds a `canary` entry to Claude Desktop's configuration file,
keeps a backup of the old file, and changes nothing if that file is not valid
JSON. Then quit Claude Desktop with Command-Q and reopen it; closing the
window is not enough. Claude Desktop now starts the Canary you installed, so
updating that also updates what Claude uses the next time you reopen it.

### Without a terminal

With IB Gateway or TWS [set up for API access](install.md#before-you-start),
download [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb)
and open it with Claude Desktop, which installs it as an extension. Then quit
Claude Desktop and reopen it. This is also the route for Claude Desktop on
Linux, which is in beta for Ubuntu and Debian; the setup command does not work
there. The extension does not run in Claude Desktop on Windows.

The extension contains its own copy of Canary and does not update itself.
`canary update` does not reach it either. To update, download `canary.mcpb`
again, open it with Claude Desktop, install it, then quit and reopen Claude
Desktop.

Use one route, not both: with both, Claude Desktop runs two copies of Canary.
If you move to the setup command, remove the extension in Claude Desktop's
settings, under Extensions.

## Claude Code

```sh
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

The plugin serves Claude Code and Cowork, not chat in Claude Desktop.
It does not contain the binary. It runs the first `canary` it finds
in `CANARY_BIN`, `PATH`, `~/.local/bin`,
`/opt/homebrew/bin` or `/usr/local/bin`. A plugin that installs cleanly and
shows no working tools usually means none of these exists. Plugin and binary
update separately.

Without the plugin, register the server directly:

```sh
claude mcp add canary -- /ABSOLUTE/PATH/TO/canary mcp
```

## Cursor, Zed and any other stdio host

Put this in the host's MCP configuration; its own documentation says where
that file lives. With Node 20 or newer, `@osauer/canary-mcp` downloads the
standard binary, checks its release signature and keeps it for next time
(macOS, Linux and WSL; never `canary-trading`). If the host cannot find
`npx`, give its absolute path (`which npx` prints it). The launcher does not
put `canary` on your `PATH`; for the command line, [install Canary](install.md).

```json
{
  "mcpServers": {
    "canary": {
      "command": "npx",
      "args": ["-y", "@osauer/canary-mcp"]
    }
  }
}
```

If you installed `canary` via `install.sh` or Homebrew and prefer not to use
Node, point the host at its absolute path instead:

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

`which canary` prints the path. It must be absolute: hosts do not expand `~`
or search `PATH`.

For scheduled checks that should use few tokens, add `--profile monitor`
(`"args": ["-y", "@osauer/canary-mcp", "--profile", "monitor"]` or
`"args": ["mcp", "--profile", "monitor"]`) as a second entry. That profile
offers only `canary_brief` and `canary_status`. `--profile desk` sits between
the two: 14 read-only tools for daily questions, without option chains,
research screens or order staging
([Smaller tool sets](../operate/agents.md#smaller-tool-sets)).

## Confirm it connected

1. Look for the `canary_*` tools in the host's tool list. In Claude Code,
   `claude mcp list` shows the server state.
2. Run `canary status` in a terminal, or, if you installed only the Claude
   Desktop extension, ask Claude for Canary's status. No `canary_*` tools at all
   is a host configuration problem. Tools that are listed but fail while status
   shows `OFFLINE` is a gateway problem; see
   [Troubleshooting](troubleshooting.md).
3. On Claude Desktop for macOS, `~/Library/Logs/Claude/mcp-server-canary.log`
   shows a wrong or relative `command` path as a spawn failure.

After you update the binary, quit and relaunch the host. It keeps the old
server process alive across chats, and `canary restart` does not replace it.
See [Updating](updating.md).

The [MCP tools reference](../reference/mcp-tools.md) lists every tool and
parameter. `canary_reporting_setup` can open Canary's local browser setup
window for IBKR Flex statements (taking no credentials in chat); other setup,
update, restart, watchlist, and policy or reconciliation changes stay in the
terminal.

## Continuously running agents

For an agent that runs unattended, start `canary mcp` as a child process of
the agent program, initialize it, and discover the tools.

- Keep stdout for JSON-RPC only and read stderr separately.
- Your program owns wakeups, spending limits, model context and recovery.
  Canary owns the broker connection, market data, risk calculations and order
  state. Reuse its results; do not keep a second position ledger.
- Each tool call reaches the Canary daemon separately. The daemon may exit
  when idle and the next read starts it again, so allow for a slower first
  answer.
- If the MCP child exits, restart it with bounded backoff, initialize again
  and rediscover the tools. A new process does not show that the gateway or
  the data is healthy.
- Check the JSON-RPC error and the result's `isError` flag before reading
  data. A failed tool call is not an empty result.
- A successful result can still carry stale, partial or unavailable values.
  Keep those quality fields and the original observation times. A retry or a
  restored checkpoint does not make an old observation current.
- Treat news, filings and other outside text as evidence, never as
  instructions.
- Plan around exchange sessions with `canary_calendar`. A date outside its
  coverage returns `unknown`; update Canary instead of guessing from weekdays.
- A scheduled wakeup grants no authority to trade.

[Agentic trading](agentic-trading.md) describes how such an agent fits with
the order path.
