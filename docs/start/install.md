# Install and first run

Updated: 2026-12-30 09:30 CET

After this page Canary is installed, connected to your own IB Gateway or TWS session, and you can read `canary status`. `canary` is one binary: the terminal CLI, a local MCP server for AI assistants, and the background daemon that holds the broker connection. Nothing is hosted.

## Before you start

- **IB Gateway 10.37 or newer, or TWS, running and logged in.** Paper and live both work.
- **API socket access enabled** in that app, under Global Configuration → API → Settings. In TWS the setting is called `Enable ActiveX and Socket Clients`. Without it the port accepts a connection and never answers.
- **An IBKR Pro account.** IBKR Lite has no TWS API access. The IBKR entity that holds the account does not matter; [Hong Kong and Singapore accounts](ibkr-hong-kong-singapore.md) covers base currency and exchange calendars.
- **macOS or Linux, on arm64 or amd64.** There is no Windows build; on Windows, install inside WSL as on Linux.
- **The same machine as the gateway.** Canary looks for the gateway on this machine only. For a gateway elsewhere, set `[gateway].host` in `~/.config/ibkr/config.toml`.

## Pick an install path

| Path | How | Use it when |
| --- | --- | --- |
| Shell installer | `curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh \| sh` | You want one binary in `~/.local/bin` for the terminal and every MCP host, checked against the PGP-signed checksums. |
| Homebrew | `brew install osauer/tap/canary` | You manage macOS or Linux CLI binaries with Homebrew. Installs the standard binary (never `canary-trading`), verified by the SHA-256 in the formula, not by signature. |
| Claude Desktop extension | Open [`canary.mcpb`](https://github.com/osauer/canary/releases/latest/download/canary.mcpb) with Claude Desktop | You use only Claude Desktop and no terminal, or Claude Desktop on Linux (beta). It contains its own copy of Canary and does not update itself; see [how to update it](hosts.md#without-a-terminal). The file is not code-signed; check it by hand against the signed `SHA256SUMS`. |
| npx (MCP hosts) | `npx -y @osauer/canary-mcp` | You configure a stdio MCP host directly with Node 20 or newer. Downloads the standard binary (never `canary-trading`), checks it against the Ed25519-signed checksums and caches it, on macOS, Linux and WSL. |
| Release tarball | Download `canary-vX.Y.Z-<os>-<arch>.tar.gz` from the [latest release](https://github.com/osauer/canary/releases/latest) and verify it against the signed `SHA256SUMS` | You verify downloads by hand. |
| Go source build | `go install github.com/osauer/canary/v5/cmd/canary@latest` | You want the CLI built from source. It is unsigned and cannot send orders. |

**For Claude Desktop on macOS,** install with the shell installer or Homebrew, then run `canary setup claude-desktop`. Claude Desktop then starts the Canary you installed, and an update to it covers Claude Desktop too. [Connect an MCP host](hosts.md#claude-desktop) has the steps.

The shell installer needs `gpg`. It downloads the release and its signature, checks the signature against the release key with fingerprint `D98426D48FED85EFA33904694D922A4F922B7D7D`, checks the SHA-256 checksum, and stops on any mismatch. It installs to `~/.local/bin`, or to `CANARY_INSTALL_DIR` when you set it, and adds that directory to your shell's `PATH` if it is missing. Open a new terminal afterwards.

[Verifying a download](../reference/releases.md#verifying-a-download) lists what the signed checksums cover and has the commands to check a file by hand, the Claude Desktop extension included.

To read the installer before running it:

```sh
curl -fsSL https://raw.githubusercontent.com/osauer/canary/main/install.sh -o install.sh
less install.sh
sh install.sh
```

`canary --help` shows the commands your installed version has.

## Check it worked: `canary status`

The Claude Desktop extension does not install the `canary` command. With it, ask Claude for Canary's status instead.

```sh
canary status
```

No config file is needed. Canary tries ports `4001` (Gateway live), `4002` (Gateway paper), `7496` (TWS live) and `7497` (TWS paper) on this machine, takes the first that answers in that order, reads the account from the gateway and connects as API client `15`. A healthy install prints something close to this, with synthetic values:

```text
Canary  READY
Trading        disabled

Broker
  Session        DU0000000 (PAPER) via 127.0.0.1:4002, client 15
  Market data    Live
  Gateway setup  as expected · read 09:02

Trading
  Executions     other-client fills not yet observed · required TWS Master API
                 client ID: 15

Canary
  Version        v3.42.0, up 30m42s
  Services       all 3 ready
  Data health    12 of 12 sources current
```

- **First line.** `READY`, `STARTING`, `ATTENTION` or `OFFLINE`. When it is not `READY`, a `Reason` row below names the cause, and [Troubleshooting](troubleshooting.md) explains each message. The command exits 1 while the gateway is not connected.
- **Trading.** `disabled` is the default: Canary reads your account and sends no orders. It changes only when you install the trading build and set `[trading].mode`; see [Gated orders and the trading build](../operate/orders.md).
- **Session.** The account, whether it is paper or live, and the port. Check that this is the account you meant.
- **Gateway setup.** `as expected`, or one sentence per TWS or Gateway setting that Canary needs changed. Canary never changes a setting itself.
- **Executions.** TWS reports orders you enter by hand, and their fills, only to its master API client. Until you set Global Configuration → API → Settings → Master API client ID to Canary's client ID, Canary's execution reports miss those fills. The row reads `all clients (proven HH:MM)` once one has been seen.
- **Market access.** Appears when IBKR refused data your account is not subscribed to (IBKR code 354), and names the symbol. Subscriptions are managed in IBKR Client Portal.
- **Broker statements.** On a fresh install before IBKR Flex reporting is configured, `canary status` shows `Broker statements: Not set up · run canary setup reporting`. Live account, positions, regime, stress and rulebook checks work without it; [Set up broker reporting](reporting.md) enables statement performance, reconciliation, Canary Edge, FX contribution and broker cash interest rates.

`canary status --details` adds the broker's API settings and says whether the port was `discovered` or `pinned` in your config. `canary status --json` carries the same verdict for scripts.

## What to expect in the first hour

- **The daemon starts by itself.** The first command that needs the broker starts it, and one daemon serves the CLI and every MCP host. It exits after 15 minutes with no client and no background work; `[daemon].idle_timeout` changes that.
- **On macOS the daemon runs under launchd** after the first `canary restart` or `canary update`, so it survives the app that started it and restarts after a crash. It appears in System Settings as a background item (`com.osauer.canary-daemon`) and starts at login. `canary stop` still stops it, and it stays stopped until `canary restart`. To remove the launchd entry, run `canary stop`, then `canary daemon --remove-agent`.
- **S&P 500 breadth takes over an hour to build the first time.** Canary computes it from each member's daily bars, and IBKR limits how fast those can be requested. Until then `canary status` shows `breadth:computing`. Nothing is broken, and later refreshes are quick.

## Where things land

| Path | Contents |
| --- | --- |
| `~/.local/bin/canary` | The binary |
| `~/.config/ibkr/config.toml` | Optional settings; absent by default. Every key is in the [configuration reference](../reference/config.md) |
| `~/.config/ibkr/policies/` | Your policy files. Canary writes them with its own defaults, each headed `Canary defaults, not yet reviewed`. An update never replaces them. [Trading policy](../understand/policy.md#policy-files-canary-writes-for-you) explains each file |
| `~/.local/state/ibkr/daemon.db` | Canary's stored state |
| `~/.local/state/ibkr/ibkr-daemon.log` | The daemon log: the first place to look when something will not start |

`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `XDG_CACHE_HOME` move these directories; the [configuration reference](../reference/config.md) lists the `CANARY_*` variables that move single files.

## Next

1. [Set up broker reporting](reporting.md), which reconciliation, statement equity and Canary Edge need.
2. [Connect an MCP host](hosts.md) to use Canary from an AI assistant.
3. [Your first session](first-session.md) walks through the read commands.
4. [Updating](updating.md) keeps the binary current.
5. Read [Gated orders and the trading build](../operate/orders.md) before assuming anything about what Canary can send to the broker.
