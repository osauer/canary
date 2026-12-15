# Canary vs IBKR's official MCP connector

Updated: 2026-12-15. HTML version: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/

Both let an AI assistant read your Interactive Brokers account. IBKR's connector is hosted and can draft orders for you to submit. Canary runs on your machine, checks the account against your risk rules and can stage a simple order in TWS for you to send. Neither sends an order by itself. You can use both.

Yes and No come from each product's own pages, listed under Sources. "Not listed" means IBKR's two pages do not mention it.

## At a glance

- **Both:** The same account, read by your assistant.
  - Balances, positions and P&L
  - Orders, trades, quotes and price history
  - An order prepared for you to send; neither sends one
- **Only IBKR's connector:** Hosted, with nothing to install.
  - Nothing to install or keep running
  - Works with assistants in a browser or on a phone
  - Reads several linked accounts
- **Only Canary:** Local, and it checks your risk rules.
  - Every position checked every minute
  - Source and age on every figure
  - A staged order is checked against your limits first

## What you can ask

| | IBKR's connector | Canary |
|---|---|---|
| Balances, positions and P&L | Yes | Yes |
| Margin and buying power | Yes | Yes |
| Open orders and past trades | Yes | Yes. From the broker and from Canary's own order journal |
| Quotes and price history | Yes | Yes. Follows your IBKR market-data subscriptions |
| Allocation and exposure | Yes. Portfolio allocation and risk exposures | Yes. By underlying, with an option strategy kept as one position |
| Contract search | Yes | Yes. Stock and ETF listings, by symbol or company name |
| Option chains | Yes | Yes. Live expiries and strikes with quotes, implied volatility, Greeks and open interest. Recorded daily snapshots are in Canary's command line only. |
| Several linked accounts | Yes | No. Canary reads one account |
| Which positions break your risk rules | Not listed | Yes. Checked every minute |
| Risk budget against your own limits | Not listed | Yes. For the whole book, against limits you set |
| Plans to protect or reduce positions | Yes. The assistant works them out when you ask | Yes. Canary works them out from your rules: stops, exits and reductions, with their cost |
| A plan for surplus cash (cash sweep) | Not listed | Yes. Short-dated government bills in the currency you hold. Off by default. |
| Market regime and breadth | Not listed | Yes. Stress indicators, and the share of S&P 500 stocks above their averages |
| A daily brief of what changed | Not listed | Yes |
| Returns, currency effect and lending fees from statements | Not listed | Yes. Reconciled against IBKR Activity Flex statements |
| Borrowing-fee and short-interest screens | Not listed | Yes |
| Source and age on every figure | Not listed | Yes. A missing value is reported as missing, never as zero |

## What the assistant can do

| | IBKR's connector | Canary |
|---|---|---|
| Read the account | Yes | Yes |
| Draft an order for you to approve | Yes. You review and submit it in the AI Instructions tab of an IBKR platform | Yes, single orders. A stock, an ETF or one option contract (a call or a put), as a limit order for the day, checked against your limits and staged in TWS, where you press Transmit. One order per stock can wait, counting options on that stock. No spreads or other orders with several legs, no stops, no changes to an order. Needs TWS with its Read-Only API setting off, which lets any program on your computer send orders to TWS. |
| Send an order without your approval | No. A draft never becomes an order by itself | No. A staged order does nothing until you press Transmit in TWS |
| Change limits or settings | Not listed | No. It cannot change a limit or a rule. It can do two things: open the statement setup page on your machine, and switch order staging on or off |

## Where you can use it

| | IBKR's connector | Canary |
|---|---|---|
| Assistants in a browser or on a phone | Yes. ChatGPT, Claude, Grok, Perplexity | No. The assistant has to run on the same machine as Canary |
| Desktop and coding tools | Yes. Any tool that accepts a remote MCP server, such as Claude Code or Cursor | Yes. Claude Desktop, Claude Code, Cursor, Zed, Continue |
| A command line for scripts | Not listed | Yes. Every data command can return JSON |
| One set of figures for assistant, terminal and Canary's phone app | Not listed | Yes. All three read the same local service |

## Security and privacy

| | IBKR's connector | Canary |
|---|---|---|
| Sign-in | On IBKR's own login screen. The AI tool never receives your password. | No separate sign-in. Canary uses the IB Gateway or TWS session you are logged in to and never sees your password. |
| Keys and tokens | No API keys are shared with the AI tool. | The Flex token for statements is typed into a local page and never passes through chat. |
| Revoking access | IBKR says you control what the AI can access. Its pages do not say how. | Remove Canary from the assistant's settings, or stop Canary. |
| Where the broker connection runs | On IBKR's servers. | On your machine. Canary's background service takes local connections only, through a Unix socket, never a network port. |
| What is open to your local network | IBKR's pages do not say. The connector runs on IBKR's servers. | Nothing by default. If you start Canary's optional phone app, it is served over unencrypted HTTP on your local network, to paired devices only. Run it on a network you trust. |
| What the AI provider receives | Whatever the assistant reads through a tool. | The same. |
| Other parties that receive data | None named besides IBKR. Its privacy policy is linked from the connector listing. | Canary sends no telemetry or account data to its maintainer. To fetch earnings dates and bond details, it sends tickers and bond identifiers you hold to public sources such as Nasdaq and TreasuryDirect, without quantities or account details. If you turn on remote access for the phone app, its traffic passes through a relay the maintainer runs. If you turn on phone notifications, the browser's push service receives a redacted alert. |
| If the assistant is misled by text it reads | It can draft an order. Nothing is submitted until you submit it yourself at IBKR. | It can stage orders in TWS, at most five waiting and at most 20 staged, each counted over 24 hours, and switch staging off, or back on unless you switched it off in a terminal. An order that sells an option you do not hold is refused unless the limits you set allow it. A staged order does nothing until you press Transmit, so read every line in TWS before you do. No tool sends, changes or cancels an order or changes a limit. |
| Account data stored on your machine | IBKR's pages do not say. The connector runs on IBKR's servers. | A local database and logs, protected only by your user account. |
| Software you have to trust | IBKR's hosted service. | An open-source program. Each release has signed checksums, so you can check that a download is genuine. |
| Who stands behind it | Interactive Brokers, with its customer support. | An independent maintainer. No support contract. Security problems can be reported privately on GitHub. |

## Technical

| | IBKR's connector | Canary |
|---|---|---|
| Made by | Interactive Brokers | An independent open-source project, MIT licence |
| Where it runs | On IBKR's servers, as a remote MCP server | On your machine, as a daemon with a stdio MCP server |
| What must be running | Only the AI tool | IB Gateway 10.37+ or TWS, logged in, with API access on |
| Account | An IBKR account. Not available in India or Japan. | IBKR Pro. IBKR Lite has no TWS API. |
| Platforms | Any, through the AI tool | macOS and Linux. Windows through WSL. |
| Cost | No additional cost | No charge |
| Setup | Add the connector, sign in, authorise | One download to open in Claude Desktop, or one install command |

## What a risk review needs

Balances and quotes say what you hold. Knowing whether the portfolio is within your limits takes more, with any assistant and any connector.

- **Checks done before the assistant answers** Given a list of positions, an assistant does the sums itself and may answer differently each time. Canary does them in its background service, and the assistant reads the result.
- **The age of every number** In a chat answer a delayed quote looks the same as a live one. Canary marks each figure with its source and age.
- **Checks that run while you are not asking** An assistant answers when asked, and a limit can be crossed between two questions. Canary checks your rules every minute, and the daily brief lists what changed.
- **Statements reconciled with the account** Returns, the currency effect and lending fees are in broker statements, not in the live session. Canary reads the statements, reconciles them with the account and reports each figure.
- **No MCP tool sends an order** An assistant acts on text it reads, including text you did not write. Canary's MCP server gives the assistant no tool that sends an order. With the standard version, the most a misled assistant can do is stage orders in TWS, and those do nothing until you press Transmit.

## When IBKR's connector is the better choice

- **You do not want to keep IB Gateway or TWS open** Canary needs one of them running and logged in on the same machine.
- **You use an assistant in a browser or on a phone** Canary's MCP server works only with assistants that run on the same machine.
- **You want to approve orders outside TWS** Canary stages an order only in TWS, not through IB Gateway, and only a limit order for the day for a stock, an ETF or a single option contract: no spreads, stops or changes to an order. IBKR's connector shows its drafts in the AI Instructions tab of an IBKR platform.
- **You have an IBKR Lite account** Canary needs the TWS API, which IBKR Lite does not have.
- **You want a product IBKR supports** Canary is an independent project with no IBKR support behind it.

## Common questions

- **Can I use both?** Yes. IBKR's connector signs in through IBKR's servers, and Canary reads your local IB Gateway or TWS session. You can keep the daily risk review on Canary and use IBKR's connector for a look from your phone.
- **Is Canary an official Interactive Brokers product?** No. Canary is an independent open-source project. Interactive Brokers does not build, endorse or support it.
- **Can Canary place trades through an assistant?** No. The assistant can stage a limit order for a stock, an ETF or a single option contract in TWS, and nothing is sent until you press Transmit there. It has no tool that sends, changes or cancels an order. A separate trading version of Canary places orders from its command line or the phone app, behind its own gates. An assistant that can run commands on your computer can use that command line too. See the [order guide](https://osauer.dev/canary/docs/operate/orders.html).
- **Does my account data stay on my machine?** Not all of it. The broker connection and Canary's database stay on your machine. What the assistant reads through a tool goes to the AI provider you chose, as it does with any connector. Canary also sends tickers and bond identifiers you hold, without quantities, to public sources. See the row on other parties in the table.

## Sources

- IBKR AI integrations, read on 2026-12-15: https://investors.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR connector listing for Claude, read on 2026-12-15: https://claude.com/connectors/interactive-brokers
- Canary security policy: https://github.com/osauer/canary/blob/main/SECURITY.md
- Canary privacy notice: https://github.com/osauer/canary/blob/main/PRIVACY.md

Independent third-party project. Interactive Brokers, IBKR, TWS and IB Gateway are trademarks of Interactive Brokers Group, Inc. or its affiliates. Canary is not built, endorsed or supported by Interactive Brokers. Not financial advice.
