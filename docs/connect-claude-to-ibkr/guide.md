# Connect Claude to IBKR (Interactive Brokers)

Updated: 2026-12-20. HTML version: https://osauer.dev/canary/connect-claude-to-ibkr/

To connect Claude to an Interactive Brokers (IBKR) account locally, run `canary` on the same machine as IB Gateway or TWS and add it to Claude as a stdio MCP server. Claude can then read your account, positions, market context and risk checks. It can stage a simple order in TWS for you to send, and gets no tool to send, change or cancel one.

## Pick your host

| Host | How to connect | What it takes |
|---|---|---|
| Claude Desktop on macOS | Open the `canary.mcpb` bundle | One download |
| Claude Code | Install the binary, then the plugin | Three commands |
| Cursor, Zed or another local stdio MCP host | Point the host at `canary mcp` | One config entry |

Claude in a browser cannot use this connection: the host program must run on the same machine as Canary.

## Before you start

- An IBKR Pro account (IBKR Lite has no TWS API access).
- IB Gateway 10.37 or newer, or Trader Workstation (TWS), running and logged in (paper and live both work).
- API socket access enabled in IB Gateway or TWS under Global Configuration -> API -> Settings.
- macOS or Linux (`arm64` or `amd64`). On Windows, install inside WSL as on Linux.

## Connect Claude Desktop to IBKR

1. Start IB Gateway or TWS and log in.
2. Download `https://github.com/osauer/canary/releases/latest/download/canary.mcpb` and open it with Claude Desktop.
3. Approve the extension, then quit Claude Desktop (Command-Q) and reopen it.

Detailed walkthrough: https://osauer.dev/canary/claude-desktop-interactive-brokers/

## Connect Claude Code to IBKR

Install the binary, then add the plugin:

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
# or: brew install osauer/tap/canary
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

The plugin does not contain the binary; it runs the `canary` binary installed on your machine. Without the plugin, register the server directly:

```sh
claude mcp add canary -- /ABSOLUTE/PATH/TO/canary mcp
```

## Cursor, Zed and other MCP hosts

Every stdio host takes the absolute path of the `canary` binary and the single argument `mcp`. Host-by-host config: https://osauer.dev/canary/docs/start/hosts.html

## Ask the first question

With IB Gateway or TWS running, open a new chat and ask:

> How does my IBKR account look today?

If Claude reports that the gateway is unreachable, verify IB Gateway or TWS is logged in with API socket access enabled, or run `canary status` to see which Gateway setting differs from what Canary expects.

**Safety boundary:** Claude reads account and market context through this server and can stage a limit order for a stock, an ETF or a single option contract in TWS for you to transmit there. The MCP server has no tools to transmit, modify, cancel or exercise broker orders, in any build.

## Canary or IBKR's official connector?

IBKR's hosted connector exposes direct broker access through the cloud. It drafts orders for you to submit at IBKR. In IBKR Autonomous Trading, a separate mode that eligible clients set up as a custom connector, the assistant places orders itself with cash you set aside for it. Canary runs locally against IB Gateway or TWS and adds a continuous risk engine behind an MCP boundary with no tool that sends an order. Full comparison: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/ (Markdown: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/comparison.md).

## Next

- Portfolio review prompts: https://osauer.dev/canary/portfolio-review-with-claude-ibkr/
- MCP tools reference: https://osauer.dev/canary/docs/reference/mcp-tools.html
- Troubleshooting: https://osauer.dev/canary/docs/start/troubleshooting.html
- Repository: https://github.com/osauer/canary

Not financial advice. Canary is independent open-source analysis software, unaffiliated with Interactive Brokers.
