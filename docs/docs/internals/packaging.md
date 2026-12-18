# Packaging and distribution

Updated: 2026-12-18 20:05 CET

Canary ships three ways: a separately installed binary, a Claude Code plugin,
and a Claude Desktop `.mcpb` bundle. This page says what each package contains and what
can be checked before trusting a download. It is for someone changing the
release scripts or a package manifest.

## What every package assumes

- IB Gateway 10.37 or newer, or TWS, runs on the same machine. The account is
  IBKR Pro; IBKR Lite has no TWS API access.
- Binaries exist for macOS and Linux. There is no Windows binary.
- The MCP server exposes the same tools in every package: no resources, no
  settings writes and nothing that sends, changes or cancels an order. Its
  tools read, apart from the statement setup launcher and order staging
  ([Staged orders](../operate/orders.md#staged-orders)).
- MCP tool results can contain balances, positions and P&L.
  [Privacy](../../../PRIVACY.md) covers where that data stays and
  [Security](../../../SECURITY.md) covers release integrity and reporting.

## Claude Code plugin

The plugin does not contain the binary; `canary` is installed separately.
The marketplace source, and the folder submitted to Anthropic's plugin
directory, is `claude-plugin/`.

- `.claude-plugin/marketplace.json` lists the plugin for the self-hosted
  marketplace, and `claude-plugin/.claude-plugin/plugin.json` describes it.
- `claude-plugin/.mcp.json` starts `scripts/canary-mcp.sh` directly, which
  finds the installed `canary` and runs `canary mcp`. It downloads nothing.
- `skills/canary/SKILL.md` teaches the assistant the read-first workflow.
- `hooks/hooks.json` runs a check before each shell command and a version
  check at session start. The check lets a broker-write command through only
  when `canary trading status` reports the session ready to write.
- `claude-plugin/README.md` is the directory listing's description.
- The directory does not follow symlinks, so `claude-plugin/` holds copies of
  the root `.claude-plugin/plugin.json`, `hooks/`, `skills/canary/` and
  `scripts/canary-mcp.sh`. The root files stay the sources; after editing one,
  or stamping a release version, run `make plugin-bundle`.
  `make plugin-listing-check` (in `make check`) fails on a copy that differs
  and on a breach of the directory's listing rules.
- `settings/canary.settings.json` is an optional allow and deny template.

## Claude Desktop bundle

Each release carries `canary-vX.Y.Z.mcpb` and a stable `canary.mcpb`, built
from the standard binaries by `scripts/build-mcpb.sh`. The manifest describes
the bundle as:

> Canary's local Interactive Brokers MCP server for account, market, reporting and decision review; it can stage an order in TWS for you to send.

- Platforms: `compatibility.platforms` is `darwin` and `linux`. The bundle does
  not serve Claude Desktop on Windows.
- Integrity: both bundle files are listed in the release's signed
  `SHA256SUMS`. The bundle itself is not code-signed unless
  `mcpb verify dist/canary-vX.Y.Z.mcpb` succeeds; a Claude Desktop
  configuration that requires signatures rejects an unsigned bundle.
- Registry: the release writes `dist/server.json` with
  `registryType: "mcpb"` and the bundle's `fileSha256` for the MCP Registry.
  Registry publication does not list a connector inside Claude products; the
  Claude Connectors Directory is a separate review.
- `glama.json` names the maintainer for the Glama directory.

## Trading build

A standard binary compiles out broker writes. The trading-capable build is a
separate artifact on every release, never a hidden mode of the standard one.

- Its archives are named `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` and carry
  a `TRADING-WARNING.md` that links the security policy and the order guide
  at that tag. `scripts/build-release-target.sh` fails the build when a
  trading archive lacks the warning or a standard archive contains it.
- `canary settings` reports the build as `experimental-trading`; the standard
  build reports `stable`.
- `canary update` matches the standard archive name exactly. It never installs
  a trading build and declines to replace one.
- The trading configuration template is `examples/config.toml.trading` in the
  repository; no archive carries it. It has no effect until its `[gateway]`
  and `[trading]` tables are in `~/.config/ibkr/config.toml`, the pinned
  values are checked, and the daemon is restarted.
- Trading builds are provided as-is and stay out of MCP marketplaces until
  their execution, approval and safety metadata have been reviewed for that
  channel.

[Gated orders and the trading build](../operate/orders.md) describes its gates.
