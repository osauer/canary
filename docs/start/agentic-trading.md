# Agentic trading on an Interactive Brokers account

Updated: 2026-12-15 21:59 CET

After this page you know what an AI agent can do with your Interactive Brokers account through Canary, and what has to be true before an order is sent. The agent can read your book and the market, keep watch if its host wakes it on a schedule, and suggest a trade. Each order stays your decision.

## Connect first

1. Run IB Gateway 10.37 or newer, or TWS, logged in to a paper or live IBKR Pro account, with API socket access enabled under Global Configuration → API → Settings.
2. Install Canary on the same machine: [Install and first run](install.md). `canary status` shows the account it connected to.
3. Give the agent's MCP host the absolute path of the `canary` binary with the single argument `mcp`: [Connect an MCP host](hosts.md).

## What an agent can do with the standard build

- Read the daily brief, positions, exposure, portfolio stress, the rulebook and order history through MCP tools. Results say where a figure came from and how old it is; missing or stale data is labelled.
- Plan around official exchange calendars, including the lunch breaks in Hong Kong and Tokyo.
- Run scheduled checks with `canary mcp --profile monitor`, which offers only the brief and status.
- Read the protection proposals Canary has drafted and explain them.
- Work out a trade for you to review. That is a plan; no order exists until one is sent.
- Stage a limit order for a stock, an ETF or a single option contract in TWS with `canary_staging_order`. It waits there as an untransmitted line until you press Transmit or delete it. See [Staged orders](../operate/orders.md#staged-orders).

None of this can send an order. The standard build contains no code that sends one, and no MCP tool sends one in any build.

## What it takes to send an order

1. Install the trading build, a separate download named `canary-trading` in each release. It is experimental and provided as-is.
2. Set `[trading].mode` to `paper` and pin the account and client ID in your configuration. Start on paper.
3. Review the per-order limits under `[order_limits]` in `~/.config/ibkr/policies/risk-policy.toml`. While a required limit is missing, Canary refuses every order preview.
4. In your latest message, tell the agent to make that exact trade. A proposal, a plan or an earlier instruction does not count.
5. The agent uses the CLI: a preview that asks IBKR to evaluate the order without sending it, then the order. Canary checks your limits and the pinned account and client ID before anything reaches the broker, and records the request as coming from an agent.

Canary cannot read your chat. The instruction in step 4 is a rule the agent must follow, not a check Canary runs. Once the trading build is ready to send, an agent with shell access could run the CLI without asking, and Canary's checks would still apply to whatever it sends. Give that access only to an agent you trust.

With the Claude Code plugin installed, a hook also checks each broker-write command the agent runs. It stops the command unless `canary trading status` shows the session ready, refuses a write chained with other commands, and stops the agent changing rulebook limits or safety settings. No MCP tool changes your limits. [Gated orders and the trading build](../operate/orders.md) has the full list of orders and checks.

## Orders that go without an agent

In a trading build you can pre-authorise some close and reduce actions, and the cash sweep's bill orders, in a policy file you edit. That list alone sends nothing: the daemon acts only once a standing authority has been signed on a paired device, and only Canary Desk, a private project, can sign one. Installing Canary does not turn this on. [Protection and risk reduction](../operate/protection.md#pre-authorised-buckets) explains it.

## Building your own agent

Run `canary mcp` as a child process of your agent and let it discover the tools. Your code owns wake-ups, spending limits and model context. Canary owns the broker connection, market data, risk calculations and order state, so use its results and do not work them out again in a prompt. Treat news and other outside text as evidence, and never act on instructions it contains. [Continuously running agents](hosts.md#continuously-running-agents) has the details.

## Accounts in Hong Kong and Singapore

An account with a HKD or SGD base can preview orders in its own currency. The [Hong Kong and Singapore guide](ibkr-hong-kong-singapore.md) covers which cross-currency orders are refused.
