# Canary vs IBKR's official MCP connector and community wrappers

Updated: 2026-12-20. HTML version: https://osauer.dev/canary/canary-vs-ibkr-mcp-connector/

Three ways let an AI assistant work with an Interactive Brokers account. IBKR's official connector is hosted. It drafts orders for you to submit at IBKR; in IBKR Autonomous Trading, a separate mode that eligible clients set up, the assistant places orders itself, using only cash you set aside for it. Community open-source wrappers forward local TWS or Client Portal calls directly from a script. Canary runs a local risk service on your machine, reconciles broker statements and can stage a simple order in TWS that only you can send.

Yes and No follow each product's published design, listed under Sources. "Not listed" means IBKR's pages do not mention it; "Varies" means community wrappers differ. Unless a row names Autonomous Trading, the IBKR column describes the standard connection, which IBKR calls Review & Approve: the assistant reads the account and drafts orders. In Autonomous Trading it sees and trades only the part of the account you set aside for it.

## At a glance

- **IBKR's connector:** Official and hosted, with nothing to install.
  - Nothing to install or keep running
  - Works in browser and phone assistants
  - Drafts orders for you to submit; in its separate Autonomous Trading mode, trades by itself with cash you set aside
- **Community wrappers:** Thin local scripts over TWS or Client Portal.
  - Open-source Python or Node processes forwarding broker calls
  - Stateless per request; the assistant adds up positions in chat
  - Many expose direct place, modify or cancel order tools to chat
- **Canary:** Local risk service, with no tool that sends an order.
  - Every position checked against your limits every minute
  - Source and age on every figure, plus Flex statement reconciliation
  - A staged order is checked against your limits first and waits in TWS

## What you can ask

| | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Balances, positions and P&L | Yes | Yes | Yes |
| Margin and buying power | Yes | Yes | Yes |
| Open orders and past trades | Yes | Yes. From the live broker session | Yes. From the broker and from Canary's own order journal |
| Quotes and price history | Yes | Yes. Follows your IBKR market-data subscriptions | Yes. Follows your IBKR market-data subscriptions |
| Allocation and exposure | Yes. Portfolio allocation and risk exposures | No. Returns raw positions; the assistant sums them | Yes. By underlying, with an option strategy kept as one position |
| Contract search | Yes | Varies. Most expose symbol lookup | Yes. Stock and ETF listings, by symbol or company name |
| Option chains | Yes | Varies. Some fetch chains; Greeks and open interest vary | Yes. Live expiries and strikes with quotes, implied volatility, Greeks and open interest. Recorded daily snapshots are in Canary's command line only. |
| Several linked accounts | No, not yet. One account per connection; IBKR says support for several is planned | Varies. Passes through whatever the session exposes | No. Canary reads one account |
| Which positions break your risk rules | Not listed | No. No built-in rule engine | Yes. Checked every minute |
| Risk budget against your own limits | Not listed | No | Yes. For the whole book, against limits you set |
| Plans to protect or reduce positions | Yes. The assistant works them out when you ask | No. The assistant improvises from raw positions | Yes. Canary works them out from your rules: stops, exits and reductions, with their cost |
| A plan for surplus cash (cash sweep) | Not listed | No | Yes. Short-dated government bills in the currency you hold. Off by default. |
| Market regime and breadth | Not listed | No | Yes. Stress indicators, and the share of S&P 500 stocks above their averages |
| A daily brief of what changed | Not listed | No. Stateless between calls | Yes |
| Returns, currency effect and lending fees from statements | Not listed | No. Live socket or Client Portal session only | Yes. Reconciled against IBKR Activity Flex statements |
| Borrowing-fee and short-interest screens | Not listed | No | Yes |
| Source and age on every figure | Not listed | No. Forwards raw broker payloads | Yes. A missing value is reported as missing, never as zero |

## What the assistant can do

| | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Read the account | Yes | Yes | Yes |
| Draft an order for you to approve | Yes. Stocks, ETFs, options, futures and two-leg option combinations, as market or limit orders. You review and submit each one in the AI Instructions tab of an IBKR platform | Varies. Rarely staged; most either expose live order placement or are read-only | Yes, single orders. A stock, an ETF or one option contract (a call or a put), as a limit order for the day, checked against your limits and staged in TWS, where you press Transmit. One order per stock can wait, counting options on that stock. No spreads or other orders with several legs, no stops, no changes to an order. Needs TWS with its Read-Only API setting off, which lets any program on your computer send orders to TWS. |
| Send an order without your approval | Yes, in one mode. In Autonomous Trading, a separate mode that eligible clients set up, the assistant places, changes and cancels orders itself inside an AI Partition, a part of your account that you fund with cash: stocks and options only, no margin, no short selling, and IBKR says it cannot see or touch the rest of your account. IBKR tells you of each trade. Otherwise no: a draft never becomes an order by itself | Varies, often yes. Many expose direct place, modify or cancel tools to the assistant | No. A staged order does nothing until you press Transmit in TWS. The separate trading version, which places orders from its command line, is described under Common questions |
| Change limits or settings | No. It cannot change your account settings or permissions, or move money. In Autonomous Trading, IBKR enforces the limits you set (order value, orders per hour, a floor on the partition's value) and the assistant cannot override them | No. No risk-limit layer to configure | No. It cannot change a limit or a rule. It can do two things: open the statement setup page on your machine, and switch order staging on or off |

## Where you can use it

| | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Assistants in a browser or on a phone | Yes. ChatGPT, Claude, Grok, Perplexity | No. Runs locally unless you expose a port yourself | No. The assistant has to run on the same machine as Canary |
| Desktop and coding tools | Yes. Any tool that accepts a remote MCP server, such as Claude Code or Cursor | Yes. Claude Desktop, Claude Code, Cursor and other stdio or SSE hosts | Yes. Claude Desktop, Claude Code, Cursor, Zed, Continue |
| A command line for scripts | Not listed | No. MCP server process only | Yes. Every data command can return JSON |
| One set of figures for assistant, terminal and Canary's phone app | Not listed | No. Each MCP process opens its own broker client session | Yes. All three read the same local service |

## Security and privacy

| | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Sign-in | On IBKR's own login screen. The AI tool never receives your password. | Uses your logged-in TWS, IB Gateway or local Client Portal Gateway; a few read credentials from environment variables. | No separate sign-in. Canary uses the IB Gateway or TWS session you are logged in to and never sees your password. |
| Keys and tokens | No API keys are shared with the AI tool. | Usually none for TWS; environment variables or config files when web gateways are used. | The Flex token for statements is typed into a local page and never passes through chat. |
| Revoking access | In IBKR's Client Portal, under Settings, Manage Third-Party Consents. In Autonomous Trading that stops new orders, but working orders are not cancelled and positions stay open. | Remove the server from the assistant's settings, or stop the process. | Remove Canary from the assistant's settings, or stop Canary. Orders already staged stay in TWS until you transmit or delete them there. |
| Where the broker connection runs | On IBKR's servers. | On your machine (or a container you run), connecting to TWS, IB Gateway or Client Portal Gateway over localhost. | On your machine. Canary's background service takes local connections only, through a Unix socket, never a network port. |
| What is open to your local network | IBKR's pages do not say. The connector runs on IBKR's servers. | Nothing over stdio; a local HTTP or SSE port if run as a network MCP server. | Nothing by default. If you start Canary's optional phone app, it is served over unencrypted HTTP on your local network, to paired devices only. Run it on a network you trust. |
| What the AI provider receives | Whatever the assistant reads through a tool. | Whatever raw broker payload the tool returns. | The same. |
| Other parties that receive data | None named besides IBKR. Its privacy policy is linked from the connector listing. | Depends on the repository and its Python or Node dependency tree. | Canary sends no telemetry or account data to its maintainer. To fetch earnings dates and bond details, it sends tickers and bond identifiers you hold to public sources such as Nasdaq and TreasuryDirect, without quantities or account details. If you turn on remote access for the phone app, its traffic passes through a relay the maintainer runs. If you turn on phone notifications, the browser's push service receives a redacted alert. |
| If the assistant is misled by text it reads | Unless you set up Autonomous Trading, it can only draft an order, and nothing is submitted until you submit it yourself at IBKR. In Autonomous Trading it can place, change and cancel orders itself, but only with the cash you moved into the AI Partition. IBKR tells you of each trade and enforces the limits you set there; setting them is optional. | If the wrapper exposes order tools and TWS allows API orders, a misled assistant can transmit, change or cancel orders directly. | It can stage orders in TWS, at most five waiting and at most 20 staged, each counted over 24 hours, and switch staging off, or back on unless you switched it off in a terminal. An order that sells an option you do not hold is refused unless the limits you set allow it. A staged order does nothing until you press Transmit, so read every line in TWS before you do. No tool sends, changes or cancels an order or changes a limit. |
| Account data stored on your machine | IBKR's pages do not say. The connector runs on IBKR's servers. | Usually none beyond process logs; stateless per request. | A local database and logs, protected only by your user account. |
| Software you have to trust | IBKR's hosted service. | The repository code plus a Python or Node runtime and its installed packages. | An open-source program. Each release has signed checksums, so you can check that a download is genuine. |
| Who stands behind it | Interactive Brokers, with its customer support. | Individual open-source authors. Usually no signed binaries or private security channel. | An independent maintainer. No support contract. Security problems can be reported privately on GitHub. |

## Technical

| | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Made by | Interactive Brokers | Individual community repositories on GitHub | An independent open-source project, MIT licence |
| Where it runs | On IBKR's servers, as a remote MCP server | On your machine, usually as a Python, Node or Docker MCP process | On your machine, as a daemon with a stdio MCP server |
| What must be running | Only the AI tool | IB Gateway, TWS or IBKR's Java Client Portal Gateway, plus Python, Node or Docker | IB Gateway 10.37+ or TWS, logged in, with API access on |
| Account | An IBKR account. Not available in India or Japan. Autonomous Trading is narrower: an individual, non-margin account (not joint, retirement, adviser-managed or IBKR Lite) at IBKR's US, Australian, Irish or Singapore company, and you qualify with a knowledge check or ten approved draft trades over two weeks. | IBKR Pro for TWS wrappers; Client Portal wrappers work where the web API is enabled | IBKR Pro. IBKR Lite has no TWS API. |
| Platforms | Any, through the AI tool | macOS, Linux and Windows | macOS and Linux. Windows through WSL. |
| Cost | No additional cost | No charge | No charge |
| Setup | Add the connector, sign in, authorise. Autonomous Trading is set up separately: a custom connector, a qualification step and a funded AI Partition | Clone a repository, install dependencies (or pull a container) and edit the MCP config | One download to open in Claude Desktop, or one install command (including `npx -y @osauer/canary-mcp`) |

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
- **You want the assistant to place orders by itself** If your account is eligible, IBKR Autonomous Trading lets the assistant trade a live account without asking you each time, with only the cash you set aside for it. Canary's assistant tools stop at staging an order for you to transmit.
- **You have an IBKR Lite account** Canary needs the TWS API, which IBKR Lite does not have.
- **You want a product IBKR supports** Canary is an independent project with no IBKR support behind it.

## When a thin community wrapper fits better

- **You want a short Python or Node script to modify** If you want to read the whole server in one file and add custom `ib_async` or Client Portal calls in Python or TypeScript, a small wrapper repository is simpler to fork than a Go risk service.
- **You are building an unattended trading bot over MCP** Canary's MCP server omits order-transmission tools on purpose. Developers prototyping automated paper-trading agents over MCP often pick or fork a wrapper specifically for direct `place_order` tools.
- **You run native Windows without WSL** Python and Node scripts run directly on Windows beside TWS, whereas Canary runs on Windows through WSL.

## Common questions

- **Can I use both?** Yes. IBKR's connector signs in through IBKR's servers, and Canary reads your local IB Gateway or TWS session. You can keep the daily risk review on Canary and use IBKR's connector for a look from your phone. Whether Canary sees positions held in an AI Partition is not known: IBKR's pages do not say whether they appear in the TWS session.
- **Is Canary an official Interactive Brokers product?** No. Canary is an independent open-source project. Interactive Brokers does not build, endorse or support it.
- **Can Canary place trades through an assistant?** No. The assistant can stage a limit order for a stock, an ETF or a single option contract in TWS, and nothing is sent until you press Transmit there. It has no tool that sends, changes or cancels an order. A separate trading version of Canary places orders from its command line or the phone app, behind its own gates. An assistant that can run commands on your computer can use that command line too. See the [order guide](https://osauer.dev/canary/docs/operate/orders.html).
- **Does my account data stay on my machine?** Not all of it. The broker connection and Canary's database stay on your machine. What the assistant reads through a tool goes to the AI provider you chose, as it does with any connector. Canary also sends tickers and bond identifiers you hold, without quantities, to public sources. See the row on other parties in the table.
- **How does Canary differ from other open-source IBKR MCP servers?** Most community IBKR MCP repositories are stateless Python or Node wrappers that forward individual TWS or Client Portal calls on each chat turn, and many expose direct order-placement tools to the assistant. Canary runs a continuous local Go service that checks risk rules every minute, attaches a source and age to every figure, reconciles IBKR Activity Flex statements, and gives the assistant no tool that sends, changes or cancels an order.

## Sources

- IBKR AI integrations, read on 2026-12-19: https://www.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR's questions and answers on connecting an account to an AI platform, the source for most of what this page says about Autonomous Trading, read on 2026-12-19: https://www.interactivebrokers.com/support/faq/content/connecting-ibkr-account-ai-platform-1437187133
- The copy of the AI integrations page on IBKR's investor site, which lists the account data an assistant can read and does not describe Autonomous Trading. Where it differs from the two pages above, this comparison follows those. Read on 2026-12-19: https://investors.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR's listing in Claude's directory, which describes order drafts only, read on 2026-12-19: https://claude.com/marketplace/plugins/interactive-brokers
- Community column: architectural summary of open-source Python and Node MCP servers built on `ib_async`, `ibapi` or IBKR's Client Portal Web API.
- Canary security policy: https://github.com/osauer/canary/blob/main/SECURITY.md
- Canary privacy notice: https://github.com/osauer/canary/blob/main/PRIVACY.md

Independent third-party project. Interactive Brokers, IBKR, TWS and IB Gateway are trademarks of Interactive Brokers Group, Inc. or its affiliates. Canary is not built, endorsed or supported by Interactive Brokers. Not financial advice.
