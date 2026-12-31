# Canary vs IBKR's official MCP connector and community wrappers

Updated: 2026-12-20 12:00 CET

Three architectures connect an AI assistant to an Interactive Brokers (IBKR)
account over the Model Context Protocol (MCP):

- IBKR's official connector runs on IBKR's servers. In standard Review &
  Approve mode it queries the account and drafts orders for you to submit at
  IBKR; in its separate Autonomous Trading mode (for eligible accounts), it
  places, modifies and cancels orders inside a cash-funded AI Partition.
- Community open-source wrappers run stateless Python or Node scripts over
  local Trader Workstation (TWS), IB Gateway or Client Portal sockets, often
  exposing direct order-placement tools to chat.
- Canary runs a persistent local Go daemon beside IB Gateway or TWS. It checks
  risk rules every minute, reconciles Activity Flex statements, labels missing
  or delayed data, and exposes no MCP tool that transmits an order (it can
  stage a draft in TWS for manual transmission).

In the tables below, "Not listed" means IBKR's published pages (under
[Sources](#sources)) do not state a capability; "Varies" means community
repositories differ. Unless a cell names Autonomous Trading, the IBKR column
describes standard Review & Approve mode.

## What you can ask

| Capability | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Balances, positions, P&L, margin and buying power | Yes | Yes | Yes |
| Open orders and executions | Yes | Yes (live broker session) | Yes (broker session plus Canary's local order journal) |
| Quotes and price history | Yes | Yes (follows IBKR subscriptions) | Yes (follows IBKR subscriptions) |
| Allocation and exposure | Yes (portfolio allocation and risk exposures) | No (returns raw positions for the model to sum) | Yes (grouped by underlying, keeping multi-leg option strategies together) |
| Contract search | Yes | Varies | Yes (stock and ETF lookup by symbol or company name) |
| Option chains | Yes | Varies (Greeks and open interest vary) | Yes (live expiries, strikes, quotes, IV, Greeks and open interest; daily recorded snapshots via CLI) |
| Multiple linked accounts | No (one account per connection; multi-account planned) | Varies | No (single account per daemon) |
| Continuous risk-rule checks and whole-book risk budget | Not listed | No | Yes (20-rule engine and risk budget checked every minute) |
| Protective stop, exit and reduction plans | Yes (computed ad hoc by the assistant on prompt) | No (improvised in chat) | Yes (computed deterministically by the daemon with spread/cost bounds) |
| Surplus-cash bill sweep plan | Not listed | No | Yes (short-dated government bills per currency; off by default) |
| Market regime, stress and S&P 500 breadth | Not listed | No | Yes (eight regime rows, portfolio stress and S&P 500 50/200-day breadth) |
| Daily brief of state changes | Not listed | No (stateless across turns) | Yes |
| Statement returns, FX attribution and lending fees | Not listed | No (live session only) | Yes (reconciled against IBKR Activity Flex statements) |
| Borrow-fee and US FINRA short-interest screens | Not listed | No | Yes |
| Provenance and age on every figure | Not listed | No (raw broker payloads) | Yes (missing values stay `null`, never `0`) |

## What the assistant can do

| Action | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Read account state | Yes | Yes | Yes |
| Draft an order for human approval | Yes (stocks, ETFs, options, futures and two-leg combos as market or limit drafts in IBKR's AI Instructions tab) | Varies (rarely staged; usually direct live placement or read-only) | Yes, in TWS only (stock, ETF, single option contract or debit roll of a held long option into a later expiry, as a limit day draft; max one waiting draft per underlying; no other combos, stops, edits or cancels; requires TWS `Read-Only API` unticked) |
| Transmit an order without human approval per trade | Yes, only in Autonomous Trading (trades stocks and options inside a cash-only AI Partition with no margin or shorting) | Often yes (where `place_order`, `modify` or `cancel` tools are exposed) | No over MCP (staged drafts wait in TWS until you press Transmit; the separate `canary-trading` CLI/app binary is covered in [orders](../operate/orders.md)) |
| Modify risk limits or account settings | No (cannot alter account permissions or move cash; Autonomous Trading enforces optional partition caps) | No (no risk-limit layer) | No (MCP can only open the `127.0.0.1` Flex setup page or toggle order staging; terminal `canary staging off` locks MCP out) |

## Where you can use it

| Surface | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Browser and mobile AI apps | Yes (ChatGPT, Claude, Grok, Perplexity) | No (local unless you expose a network port) | No (MCP host must run on the same machine as Canary) |
| Desktop and coding MCP hosts | Yes (any remote-MCP client) | Yes (Claude Desktop, Claude Code, Cursor, stdio/SSE hosts) | Yes (Claude Desktop, Claude Code, Claude Cowork, Cursor, Zed, Continue) |
| Scriptable `--json` CLI and shared daemon | Not listed | No (standalone MCP process per client) | Yes (one local daemon serves identical figures to MCP, `--json` CLI, paired phone app and Go client) |

## Security and privacy

| Aspect | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Authentication and credentials | OAuth sign-in on IBKR's screen; AI host sees no password or API key | Reuses local TWS/Gateway/Client Portal session (some read env credentials) | Reuses local IB Gateway or TWS session (never sees your password); Flex token is entered on a `127.0.0.1` page, never in chat |
| Revoking access | IBKR Client Portal -> Settings -> Manage Third-Party Consents (working Autonomous Trading orders and positions stay open) | Remove MCP server config or kill the process | Remove MCP config or `canary stop`; untransmitted drafts already in TWS stay until deleted or transmitted there |
| Network exposure | Hosted on IBKR's servers | Localhost socket over stdio; local HTTP/SSE port if run as network MCP | Unix domain socket only (`canary app` optionally serves paired devices on LAN HTTP or via an outbound relay) |
| Data reaching third parties | Tool outputs go to your chosen AI provider; IBKR hosts the connector | Tool outputs go to your AI provider; Python/Node dependency tree varies | Tool outputs go to your AI provider; zero maintainer telemetry; held tickers/ISINs query public sources (such as Nasdaq and TreasuryDirect) without quantities ([PRIVACY.md](https://github.com/osauer/canary/blob/main/PRIVACY.md)) |
| Prompt-injection blast radius | Review & Approve: drafts only. Autonomous Trading: live stock/option trades inside the funded AI Partition (partition limits are optional) | Direct order placement, modification or cancellation if order tools and TWS API writes are enabled | At most 5 waiting and 20 daily untransmitted TWS drafts (`[order_limits]`), refusing uncovered short options unless permitted; no MCP tool transmits, modifies or cancels an order or alters a limit |
| Local storage and supply chain | Hosted service operated by Interactive Brokers | Stateless process logs; unverified source repo plus Python/Node package tree | Local SQLite database and logs under your OS user; single open-source Go binary with PGP- and Ed25519-signed release checksums ([SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md)) |

## Technical

| Requirement | IBKR's connector | Community wrappers | Canary |
|---|---|---|---|
| Maintainer and licence | Interactive Brokers (proprietary, official support) | Community GitHub authors | Independent open-source project, MIT licence (no support contract) |
| Runtime prerequisites | AI client only | IB Gateway, TWS or Client Portal Gateway plus Python, Node or Docker | IB Gateway 10.37+ or TWS with API socket access enabled |
| Eligible accounts | IBKR accounts outside India and Japan. Autonomous Trading requires an eligible individual non-margin account (US, AU, IE or SG entities, not Lite/joint/retirement/adviser) plus qualification and a funded AI Partition | IBKR Pro for TWS wrappers; Client Portal wrappers where web API is available | IBKR Pro (paper or live; IBKR Lite has no TWS API) |
| OS support | Any platform running the AI client | macOS, Linux, native Windows | macOS, Linux, Windows via WSL |

## Choosing the right tool

Choose IBKR's official connector when you do not want IB Gateway or TWS running
locally, use browser or mobile AI apps, hold an IBKR Lite account, or want
vendor support. It also fits multi-asset drafts in IBKR's AI Instructions tab
and Autonomous Trading inside a ring-fenced cash partition.

Choose a thin community wrapper when you want a single-file Python or Node
script to customise directly, want native Windows without WSL, or are
prototyping an unattended paper-trading bot that places orders directly over
MCP.

Choose Canary when you want deterministic risk rules, mandate budgeting, regime
and breadth sensors, statement reconciliation and Canary Edge running locally on
one TWS/Gateway socket across MCP, a `--json` CLI, a paired phone app and Go,
with no MCP order-transmission path.

## Common questions

IBKR's connector and Canary can run side by side: IBKR's connector authenticates
on IBKR's servers while Canary reads your local IB Gateway or TWS socket, so you
can run Canary on your desk and check IBKR's connector from a phone. IBKR's
documentation does not state whether positions held inside an Autonomous Trading
AI Partition appear on the standard TWS socket.

Outside MCP, a shell-capable assistant can place orders through Canary only when
you install the separate `canary-trading` binary, configure account and mode
pins, and grant that assistant access to the gated CLI
([Gated orders and the trading build](../operate/orders.md)).

## Sources

- IBKR AI integrations (read 2026-12-19): https://www.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR FAQ on connecting an account and Autonomous Trading (read 2026-12-19): https://www.interactivebrokers.com/support/faq/content/connecting-ibkr-account-ai-platform-1437187133
- IBKR investor-site AI integrations page (read 2026-12-19): https://investors.interactivebrokers.com/en/trading/ai-integrations.php
- IBKR Claude directory listing (read 2026-12-19): https://claude.com/marketplace/plugins/interactive-brokers
- Canary security and privacy policies: https://github.com/osauer/canary/blob/main/SECURITY.md · https://github.com/osauer/canary/blob/main/PRIVACY.md

Independent third-party project. Interactive Brokers, IBKR, TWS and IB Gateway are trademarks of Interactive Brokers Group, Inc. or its affiliates. Canary is not built, endorsed or supported by Interactive Brokers. Not financial advice.
