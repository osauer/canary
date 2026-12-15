# Canary vs IBKR's official MCP connector

Updated: 2026-12-15. HTML version: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/

Both give an AI assistant read access to your Interactive Brokers account. IBKR's connector is hosted and can draft orders. Canary runs on your machine, checks the account against your risk rules and has no order tool. They work side by side.

Yes and No are stated by the product. "Not listed" means IBKR's published tool list does not mention it.


## What you can ask

| | IBKR's official connector | Canary |
|---|---|---|
| Balances, positions and P&L | Yes | Yes |
| Open orders and past trades | Yes | Yes. Broker and local order journal |
| Quotes and price history | Yes | Yes. Follows your IBKR market-data subscriptions |
| Allocation and exposure | Yes. Portfolio allocation | Yes. By underlying, option strategies kept as one unit |
| Which positions break your risk rules | Not listed | Yes. Checked every minute |
| Risk budget against your own limits | Not listed | Yes. Measured against the mandate you set |
| Market regime and breadth | Not listed | Yes. Each reading carries its source and age |
| A daily brief of what changed | Not listed | Yes |
| Returns, currency effect and lending fees from statements | Not listed | Yes. Reconciled against IBKR Activity Flex statements |
| Borrowing-fee and short-interest screens | Not listed | Yes |
| Source and age on every figure | Not listed | Yes. Missing values are reported as missing, never as zero |
| Contract search | Yes | No. In the CLI, not through MCP |

## What the assistant can do

| | IBKR's official connector | Canary |
|---|---|---|
| Read the account | Yes | Yes |
| Draft an order for you to approve | Yes. You review and approve it at IBKR | No. No order or preview tool, in any build |
| Send an order without your approval | No | No |
| Change limits or settings | Not listed | No |

## Where you can use it

| | IBKR's official connector | Canary |
|---|---|---|
| Assistants in a browser or on a phone | Yes. ChatGPT, Claude, Grok | No. The host must run on the same machine |
| Desktop and coding hosts | Yes. Any tool that accepts a remote MCP server | Yes. Claude Desktop, Claude Code, Cursor, Zed, Continue |
| Terminal and scripts | No | Yes. Every command returns JSON |
| The same figures on every surface | Not listed | Yes. Assistant, CLI and paired phone app read one daemon |

## Security and privacy

| | IBKR's official connector | Canary |
|---|---|---|
| Sign-in | On IBKR's own screen. The AI tool never receives your password. | None. Canary uses your logged-in IB Gateway or TWS session and never sees your password. |
| Revoking access | In Client Portal, under Settings. | Remove the server from the host, or stop the daemon. |
| Where the broker connection runs | IBKR's cloud. | Your machine. Local Unix socket, no network port. |
| What the AI provider receives | Whatever the assistant reads through a tool. | The same. |
| Other parties that see data | IBKR, which already holds the account. | No telemetry. Nasdaq receives ticker symbols for the earnings refresh, without quantities or account details. |
| If the assistant is misled by text it reads | It can draft an order. Nothing is sent until you approve at IBKR. | It can read. It has no tool that reaches an order or a limit. |
| Account data stored on your machine | None by the connector. | A local database and logs, as safe as your user account. |
| Statement credentials | Not needed. | The Flex token is entered on a local page and stays out of chat. |
| Software you have to trust | IBKR's service. Nothing is installed. | An open-source binary with signed checksums. |
| Who stands behind it | Interactive Brokers, with its support. | An independent maintainer, with no support contract. Vulnerabilities are reported privately on GitHub. |

## Technical

| | IBKR's official connector | Canary |
|---|---|---|
| Made by | Interactive Brokers | Independent open-source project, MIT licence |
| Runs | Hosted, as a remote MCP server | Locally, as a daemon with a stdio MCP server |
| Needs running | Nothing | IB Gateway 10.37+ or TWS, logged in, with API access on |
| Account | An IBKR account | IBKR Pro. IBKR Lite has no TWS API. |
| Platforms | Any, through the AI tool | macOS and Linux. Windows through WSL. |
| Setup | Add the connector, sign in, authorise | Open one bundle or install one binary |

## What a risk review needs

- **Figures computed before the assistant sees them** Given raw position rows, an assistant works out exposure, Greeks and concentration itself, and can give a different answer each time. Canary's daemon computes them and the assistant reads the verdicts.
- **The age of every number** In a chat answer, a delayed or stale quote looks the same as a live one. Canary marks each figure with its source and age.
- **Checks that run while you are not asking** An assistant answers when asked. A limit can be crossed between two questions. Canary's rulebook runs every minute and the daily brief lists what changed.
- **Statements checked against the live account** Returns, the currency effect and lending fees come from broker statements. The live session does not show them. Canary reconciles the statements and reports each.
- **An order boundary that holds whatever the prompt says** An assistant acts on text it reads, including text you did not write. Canary's MCP server has no order tool in any build.

## When IBKR's connector is the better choice

- **You do not want to keep IB Gateway or TWS open** Canary needs one of them running and logged in on the same machine.
- **You use an assistant in a browser or on a phone** Canary's MCP server reaches only hosts on its own machine.
- **You want the assistant to draft orders** Canary's MCP server will not draft, preview or send one.
- **You want a product IBKR supports** Canary is an independent project with no IBKR support behind it.

## Common questions

- **Can I use both?** Yes. IBKR's connector signs in through IBKR's cloud, and Canary reads the local IB Gateway or TWS session. You can run the daily risk review on Canary and keep IBKR's connector for a look from your phone or an order draft.
- **Is Canary an official Interactive Brokers product?** No. Canary is an independent open-source project. Interactive Brokers does not build, endorse or support it.
- **Can Canary place trades through an assistant?** Not through MCP. Orders exist only in the separate trading build, through its gated CLI or the paired app. See the order guide.
- **Does my account data stay on my machine?** The broker connection does. Whatever the assistant reads through a tool goes to the AI provider you chose, as with any connector.

## Sources

- IBKR AI integrations: https://investors.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR connector listing for Claude: https://claude.com/connectors/interactive-brokers
- Canary security policy: https://github.com/osauer/canary/blob/main/SECURITY.md
- Canary privacy notice: https://github.com/osauer/canary/blob/main/PRIVACY.md

Independent third-party project. Interactive Brokers, IBKR, TWS and IB Gateway are trademarks of Interactive Brokers Group, Inc. or its affiliates. Canary is not built, endorsed or supported by Interactive Brokers. Not financial advice.
