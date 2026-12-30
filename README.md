# Canary

[![ci](https://github.com/osauer/canary/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/osauer/canary/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/osauer/canary?display_name=tag&sort=semver)](https://github.com/osauer/canary/releases/latest)
[![npm @osauer/canary-mcp](https://img.shields.io/npm/v/@osauer/canary-mcp?label=%40osauer%2Fcanary-mcp)](https://www.npmjs.com/package/@osauer/canary-mcp)
[![license](https://img.shields.io/github/license/osauer/canary)](LICENSE)
[![Canary MCP server](https://glama.ai/mcp/servers/osauer/canary/badges/score.svg)](https://glama.ai/mcp/servers/osauer/canary)
[![Listed on mcpservers.org](https://mcpservers.org/badge.svg)](https://mcpservers.org/servers/canary-mcp)

**Local Interactive Brokers (IBKR) MCP server, risk-desk CLI, paired phone app
and Go TWS API library (`pkg/ibkr`). Canary reads your account and sends only
orders you authorise. Connect Claude Desktop, Claude Code, Cursor or Zed to IB
Gateway or TWS on your own machine — with grouped option-strategy exposure,
continuous risk-limit checks, Flex statement reconciliation, and no MCP tool
that can transmit, modify or cancel an order.**

Canary runs locally beside IB Gateway or TWS as a background daemon, an MCP
server and a `--json` CLI. Every reading attaches its data source and age
(`null` when unavailable, never `0`), groups multi-leg option strategies by
underlying, checks positions against limits you set, and reconciles IBKR
Activity Flex statements (including FX attribution, cash rates and post-trade
Canary Edge review). The standard download cannot send an order. The separate
trading binary sends an order you place, or an agent places on your
instruction, or one covered by an authority you set up yourself. On its own it
only shrinks or cancels a stop it placed, or cancels a buy whose attached stop
IBKR refused ([Safety](#safety)).

**[Handbook](https://osauer.dev/canary/docs/)** · [Install](docs/start/install.md) · [MCP hosts](docs/start/hosts.md) · [MCP tools](docs/reference/mcp-tools.md) · [Canary vs IBKR MCP](docs/start/comparison.md) · [First session](docs/start/first-session.md) · [Broker reporting](docs/start/reporting.md) · [CLI reference](docs/reference/cli.md) · [Go TWS API library](docs/internals/go-client.md) · [`llms.txt`](https://osauer.dev/canary/llms.txt) · [Troubleshooting](docs/start/troubleshooting.md)

## Install

Requires IB Gateway 10.37 or newer, or Trader Workstation (TWS), with
[API socket access enabled](docs/start/install.md#before-you-start); an IBKR Pro
account (paper or live); and macOS, Linux, or Windows via WSL.

**Claude Desktop.** On macOS, install the [command line](#command-line) and run
`canary setup claude-desktop`, then quit Claude with Command-Q and reopen it.
Claude then starts the Canary you installed and follows its updates.

Without a terminal, or on Linux (where Claude Desktop is in beta, for Ubuntu and
Debian), download
[`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb),
open it with Claude Desktop, then quit and reopen Claude. This extension
contains its own copy of Canary and does not update itself: to update, download
the file again, install it the same way and reopen Claude. The file is not
code-signed; you can [check it](docs/reference/releases.md#verifying-a-download)
against the release's signed checksums. It does not run in Claude Desktop on
Windows.

**Cursor, Zed and other stdio MCP hosts.** With Node 20 or newer,
[`@osauer/canary-mcp`](https://www.npmjs.com/package/@osauer/canary-mcp)
downloads the standard read-only binary, checks it against the release's
Ed25519-signed checksums and caches it (macOS, Linux and Windows via WSL):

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

Pass `"--profile", "desk"` in `args` for the focused 14-tool daily read-only
set, or point an MCP host directly at `/ABSOLUTE/PATH/TO/canary` with
`"args": ["mcp"]` without Node (see [MCP hosts](docs/start/hosts.md)).

<a id="command-line"></a>**Command line and Claude Code.**

```sh
brew install osauer/tap/canary
# or without Homebrew (needs gpg to check the PGP-signed checksums):
curl -fsSLO https://raw.githubusercontent.com/osauer/canary/main/install.sh
less install.sh && sh install.sh

canary status    # which Gateway and account Canary reached
canary brief     # what changed and what needs attention
```

For Claude Code, run `claude plugin marketplace add osauer/canary` then
`claude plugin install canary@canary`. The plugin serves Claude Code and Cowork,
not chat in Claude Desktop. See the [install guide](docs/start/install.md) for
manual signature checks.

**First questions to ask Claude or Cursor:**
- *"Group my IBKR option positions by underlying, check net exposure against my risk limits, and flag any missing or stale market data."*
- *"What changed since yesterday's brief, and how do my live positions reconcile with my latest IBKR Flex statement?"* (needs [broker reporting](docs/start/reporting.md) set up first)

If Canary is useful on your desk, starring [osauer/canary](https://github.com/osauer/canary) helps other IBKR developers find it.

<details>
<summary><strong>Upgrading from v4 to v5</strong></summary>

Commands and policy files stay in place. The first start upgrades stored state
one-way (an older version cannot open it afterwards). What changed: `--json`
errors, unavailable account amounts (`null` instead of `0`), unknown MCP
arguments and the `/v5` Go module path — see
[Moving from v4 to v5](https://osauer.dev/canary/docs/reference/releases.html#moving-from-v4-to-v5).
</details>

![Canary daily brief terminal output showing portfolio risk status, policy adherence, mandate budget, market regime, breadth, and dealer gamma](site/screens/cli-brief.webp)

## Canary vs IBKR's official MCP connector

Both let an AI assistant read your Interactive Brokers account, and you can use
both side by side.

| | IBKR's official connector | Canary |
|---|---|---|
| Where it runs | Hosted on IBKR's servers (remote MCP) | Local daemon on your machine beside IB Gateway or TWS (stdio MCP) |
| Order authority in MCP | Drafts orders for you to submit at IBKR. In its separate Autonomous Trading mode, for eligible accounts, places orders itself with cash you set aside for it | Stages a simple order in TWS for you to transmit there. No MCP tool transmits, changes or cancels an order in any build |
| Continuous risk checks | Not listed | Every position checked every minute against your limits |
| Evidence & statements | Live balances, positions, quotes, orders | Adds source & age on every figure (`null` ≠ `0`), grouped option strategies, Flex reconciliation, FX, lending fees, Edge, regime & breadth |
| Surfaces | Browser, phone & remote MCP clients | Same local figures across MCP, `--json` CLI, paired phone app & Go client |

Full 3-way comparison (including community Python/Node wrappers):
[Canary vs IBKR's official MCP connector and community wrappers](docs/start/comparison.md).

**Broker statements & phone app.** Live positions, balances and rules read IB
Gateway directly. Statement reconciliation, FX attribution, cash rates and
Canary Edge read an IBKR Activity Flex Query: run `canary setup reporting` (or
ask Claude to set up Canary broker reporting) to open a local setup page on
`127.0.0.1` that validates and saves your Query ID and token privately on your
machine ([Set up broker reporting](docs/start/reporting.md)). For the paired
phone app, run `canary app`, then `canary app pair`, and scan the QR code.

## Safety

Canary comes in two builds. The standard binary reads, and has no compiled
path that sends an order to the market. It can stage a limit order for a
stock, an ETF or a single option contract in TWS, where the order waits until
you press Transmit. The installer, the updater, the `npx` launcher and the
Claude Desktop extension never install the trading binary.

The trading binary is a separate download. It sends an order you confirmed.
It sends an order without a per-order confirmation only under an authority you set up
yourself: a category you listed in your policy file, or an order you signed
in advance, and in both cases only after you confirmed that authority on a
paired device. The policy lists ship empty and nothing ships armed. On its
own it makes two kinds of change to orders already placed, and neither can buy
or sell more. It shrinks or cancels a stop it placed itself when the position
falls below the stop, or when another Canary sale needs those shares. It
cancels a buy when IBKR refused the stop attached to it and never confirmed
the buy.

Every order is pinned to one account, client ID and mode. It consumes a
preview token for that exact draft, is journaled with its origin before it is
sent, and passes the risk policy's order limits, the mandate gate and the
freeze. The daemon checks every order at preview, at admission and at the
final send.

An agent trades only through the gated CLI. Canary checks its orders against
your limits but cannot check that you asked for them, so give shell access only
to an agent you trust. The MCP server has no tool that sends, changes or
cancels an order in any build; it can stage one in TWS for you to transmit
there, within two caps in your risk policy.
[Gated orders](docs/operate/orders.md) has the detail, and [SECURITY.md](SECURITY.md) covers the threat model and what the
release signatures cover.

## Privacy

Canary has no telemetry and does not send account IDs, balances, quantities or
P/L to the maintainer. [PRIVACY.md](PRIVACY.md) is the data map: every
outbound connection and what it carries.

## Go TWS API Library & Other Brokers

**Go (`pkg/ibkr` & `pkg/canary`).** Module `github.com/osauer/canary/v5` holds
the daemon's Go client (`pkg/canary`), a clean-room Go library for the IBKR TWS
wire protocol (`pkg/ibkr`) carrying no policy or journal dependencies, and a
deterministic loopback TWS simulator for tests (`pkg/ibkr/twssim`). Match the
module version to `canary version`. See the
[Go TWS API guide](docs/internals/go-client.md) and
[`pkg.go.dev`](https://pkg.go.dev/github.com/osauer/canary/v5/pkg/ibkr).

**moomoo and Futu (experimental).** With `kind = "opend"` under `[broker]` in
`~/.config/ibkr/config.toml`, Canary reads a Futu or moomoo account (stocks and
ETFs only; no order paths) via local OpenD; verify figures against your broker
([Canary with moomoo and Futu](docs/start/moomoo-opend.md)).

## Project and legal

[Releases and support](docs/reference/releases.md) ·
[Contributing](.github/CONTRIBUTING.md) · [Changelog](CHANGELOG.md)

Canary is an independent third-party client for Interactive Brokers' publicly
documented TWS API. It is not built, endorsed, sponsored, or supported by
Interactive Brokers Group, Inc. or its affiliates. `pkg/ibkr` redistributes no
Interactive Brokers code, libraries, jars, or market data. Canary's OpenD client
is likewise independent and is not built, endorsed, sponsored, or supported by
Futu or its affiliates; `pkg/futu` includes protocol definitions from Futu's
public client under the Apache License 2.0, as
[its notice](pkg/futu/internal/pb/proto/NOTICE) sets out. Nothing here is
investment advice.

Maintained as MIT-licensed open-source software by [Oliver Sauer](https://osauer.dev/).
Bug reports and questions are welcome in [GitHub Issues](https://github.com/osauer/canary/issues).
See [LICENSE](LICENSE).
