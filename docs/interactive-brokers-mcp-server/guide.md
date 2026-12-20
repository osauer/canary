# Interactive Brokers (IBKR) MCP server for local trading research

Updated: 2026-12-20. HTML version: https://osauer.dev/canary/interactive-brokers-mcp-server/

Canary (`canary mcp`) is a local stdio Model Context Protocol (MCP) server for Interactive Brokers (IBKR). It connects your local IB Gateway (10.37+) or Trader Workstation (TWS) session to Claude Desktop, Claude Code, Cursor, Zed, Continue and other local stdio MCP hosts.

## Summary

- **Local stdio MCP:** runs beside your AI host and talks to Canary's local daemon over a Unix socket.
- **IB Gateway or TWS:** uses your local Interactive Brokers API session, with no hosted broker connector in the middle.
- **Workflow tools:** covers health, account, positions, grouped option strategies, technical evidence, broker reporting, FX and stock-lending reports, borrowing-fee and FINRA short-interest research, Edge review, the daily brief, risk rules, policy checks, protection proposals, option-exercise opportunities, settings, readiness and order history.
- **Hard execution boundary:** the MCP server has no tools to transmit, modify, cancel or exercise broker orders, and no tools to edit limits or policy files, in any build. It can stage a limit order for a stock, an ETF or a single option contract in TWS, where the order waits until you press Transmit.

## What an assistant can read

- **Account:** net liquidation, cash, margin, buying power, positions, P&L, option legs, Greek coverage and per-underlying exposure.
- **Brief:** market and session context, source health, the daily brief and the combined Action Queue.
- **Edge:** broker-confirmed stock and ETF decisions against fixed market context, closed option positions reviewed separately, and registered forward tests.
- **Rules:** ranked verdicts on every risk rule with unknown or degraded inputs kept visible, plus policy plausibility checks against the live book.
- **Action Queue:** protection and option-exercise candidates (read-only; no preview or execution authority).
- **Technical:** daily trend, relative strength, ATR and liquidity evidence for named stocks or ETFs.
- **Listings and option chains:** stock and ETF listings by symbol or company name, and live option expiries and chains with quotes, implied volatility, Greeks and open interest.
- **Reporting:** statement-backed performance, FX contribution per period and net stock-lending fees from IBKR Activity Flex statements.
- **Research:** dated borrowing-fee comparisons and FINRA twice-monthly short-interest screens.
- **Lifecycle:** open and past orders observed in the local journal.

Every figure carries its source and age. Unavailable, stale or delayed inputs remain explicitly labelled and are never filled in with zero.

## What it does not expose

- No MCP tool for transmitting, modifying, cancelling or exercising broker orders. Staging an order in TWS for you to transmit is the one order tool; IB Gateway has no order window, so staging refuses it.
- No MCP tool for changing risk limits or policy files.
- No remote broker proxy or hosted service holding broker credentials.
- No Python bridge or IBKR jar dependency for the bundled binary.

A separate, opt-in `canary-trading` binary exists for explicitly confirmed CLI and paired-app order execution; `canary mcp` has no tool that transmits, modifies or cancels an order in either build.

## Install

Requirements: an IBKR Pro account (IBKR Lite has no TWS API), IB Gateway 10.37+ or TWS running locally with API socket access enabled, and macOS or Linux (`arm64` / `amd64`; Windows via WSL).

- **Claude Desktop (macOS):** download and open `https://github.com/osauer/canary/releases/latest/download/canary.mcpb`, approve the extension, then quit and reopen Claude Desktop.
- **CLI, Claude Code, Cursor, Zed, Continue:**
  ```sh
  curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh | sh
  # or: brew install osauer/tap/canary
  canary setup claude-desktop
  canary setup reporting   # optional: IBKR Activity Flex statements for performance, Edge and FX
  ```
- **Claude Code:** install the plugin (`claude plugin marketplace add osauer/canary && claude plugin install canary@canary`) or add directly (`claude mcp add canary -- /ABSOLUTE/PATH/TO/canary mcp`).

### Generic stdio MCP config

Provide the absolute path to `canary` (`exec` does not expand `~`):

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

Without an installed binary, any stdio MCP host can launch `npx -y @osauer/canary-mcp` with Node 20 or newer. It downloads the standard binary, checks its release signature and keeps it for next time (macOS, Linux and WSL).

## Canary vs IBKR's official MCP connector

Interactive Brokers offers a hosted remote MCP connector for direct account queries and order drafts that you submit at IBKR. In IBKR Autonomous Trading, a separate mode that eligible clients set up, the assistant places orders itself with cash you set aside for it. Canary runs locally beside IB Gateway or TWS, gives the assistant no tool that transmits, changes or cancels an order, and adds a continuous local risk and statement engine (rulebook, risk budget, market regime, SPX dealer gamma, S&P 500 breadth, Flex reconciliation, FX attribution, lending fees and Edge review). You can use both side by side.

Full side-by-side comparison: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/ (Markdown: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/comparison.md).

## References

- Canary home: https://osauer.dev/canary/
- Connect Claude to IBKR: https://osauer.dev/canary/connect-claude-to-ibkr/
- MCP tools reference: https://osauer.dev/canary/docs/reference/mcp-tools.html
- Go TWS API library: https://osauer.dev/canary/go-interactive-brokers-tws-api/
- GitHub repository: https://github.com/osauer/canary

Independent third-party project. "Interactive Brokers", "IBKR", "TWS", and "IB Gateway" are trademarks or registered trademarks of Interactive Brokers Group, Inc. or its affiliates. Not built, endorsed, sponsored, or supported by Interactive Brokers. Not financial advice.
