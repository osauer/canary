# Connect your Interactive Brokers account to the LLM you already use

Updated: 2026-12-15 21:59 CET

After this page you can ask the AI assistant you already use about your own positions. Canary has no model of its own. It runs a small MCP server on your machine, and any MCP host on that machine can start it with whichever model the host uses.

## What you need

- Canary installed and connected to your gateway: [Install and first run](install.md).
- A desktop or terminal app on the same machine that supports MCP over stdio. A chat in a browser tab cannot start a local server.

## Claude Desktop and Claude Code

**Claude Desktop.** Open [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb) with Claude Desktop. The [Claude Desktop install page](../../claude-desktop-interactive-brokers/index.html) has each step.

**Claude Code.** The plugin does not carry the `canary` binary, so install that too.

```sh
claude plugin marketplace add osauer/canary
claude plugin install canary@canary
```

Claude may not be offered where you are: in November 2026 Anthropic's [list of supported regions](https://www.anthropic.com/supported-countries) did not include Hong Kong, Macau or mainland China. The CLI and the paired app work without it, and other MCP hosts can use the same tools with another model.

## Cursor, Continue, Zed and other hosts

Add this to the host's MCP configuration, then quit and reopen the host:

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

`which canary` prints the path. It must be absolute, because the host does not search your `PATH`. The file's location and the surrounding keys differ per host. [Connect an MCP host](hosts.md) has the rest, including how to tell a host fault from a gateway fault.

## Where your account data goes

Canary has no sign-up and sends no telemetry. Tool results go to your host and to the model it uses, so with a hosted model your positions and balances reach that provider under its terms. With a model on your own machine no model provider receives them; check what the host itself sends. Canary also asks Nasdaq for earnings dates by ticker, which can show that you hold a name. [Privacy](https://github.com/osauer/canary/blob/main/PRIVACY.md) lists every connection.

## What to ask

- "What needs my attention today?" Canary answers with the daily brief and names anything stale or missing.
- "Which of my positions break my limits?" This reads the rulebook, and says so if the limits are still Canary's unreviewed defaults.
- "What's my exposure by underlying?"
- "Is Hong Kong open now, and when does the lunch break end?"
- "How did prices move after my trades this past year?" This needs [broker reporting](reporting.md). It describes the past and does not forecast.

## Orders

No MCP tool can send an order, in any build. All of them only read, except `canary_reporting_setup`, which opens the statement setup page in your browser, and the two staging tools: `canary_staging_order` stages a limit order for a stock, an ETF or a single option contract in TWS, where it waits until you press Transmit, and `canary_staging` switches staging on or off. [Agentic trading](agentic-trading.md) explains what an agent can do and how an order gets sent.
