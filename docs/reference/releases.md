# Releases and support

Updated: 2026-12-30 09:34 CET

Each Canary GitHub release ([releases](https://github.com/osauer/canary/releases))
publishes two compiled binaries per platform (`darwin-arm64`, `darwin-amd64`,
`linux-amd64`, `linux-arm64`; Windows runs via WSL because the daemon uses
`setsid`, `flock` and `AF_UNIX` sockets). The difference is set at compile time
by the archive you download ([Updating](../start/updating.md) covers upgrades;
[Packaging](../internals/packaging.md) covers bundle manifests).

## What a release publishes

| Asset | Contents |
|---|---|
| `canary-vX.Y.Z-<os>-<arch>.tar.gz` | Standard build (`canary`, `LICENSE`, `README.md`; `install.sh` rejects extra files; order transmission compiled out). |
| `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` | Opt-in broker-write build (`canary`, `LICENSE`, `README.md`, `TRADING-WARNING.md`). |
| `canary-vX.Y.Z.mcpb` / `canary.mcpb` | Claude Desktop Model Context Protocol (MCP) Bundle (versioned and latest-alias copies, built from standard binaries). |
| `SHA256SUMS` | SHA-256 digests covering all 8 tarballs and both `.mcpb` files. |
| `SHA256SUMS.asc` / `SHA256SUMS.ed25519` | Detached PGP and compact Ed25519 signatures over `SHA256SUMS`. |

## Standard build vs trading build

- Standard build (`canary settings show` -> `Build: stable`): selected by
  `install.sh`, Homebrew, `@osauer/canary-mcp`, `canary update`, `.mcpb`
  bundles and `go install github.com/osauer/canary/v5/cmd/canary@latest`
  (unsigned local build). Supports all reads, non-transmitting Interactive
  Brokers (IBKR) WhatIf previews, and untransmitted Trader Workstation (TWS)
  limit day draft staging for stocks, ETFs, single-leg options and debit rolls
  of held long options into a later expiry
  ([Staged orders](../operate/orders.md#staged-orders)); refuses every
  order-transmitting `place`, `modify`, `cancel`, `exercise` and `submit`.
- Trading build (`Build: experimental-trading`, provided as-is): executes the
  gated orders in [Gated orders and the trading build](../operate/orders.md).
  In both builds, `canary mcp` exposes no order-transmitting tool.

## Verifying a download

Signatures authenticate `SHA256SUMS`, which in turn authenticates every tarball
and `.mcpb` bundle (defending against compromised release hosting, though not
signing-key theft or build-time dependency compromise;
[SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md#release-integrity-v100)):

| Install path | Automatic check |
|---|---|
| `install.sh` | PGP signature (`SHA256SUMS.asc`) + archive SHA-256. |
| `canary update` & `npx -y @osauer/canary-mcp` | Ed25519 signature (`SHA256SUMS.ed25519`, PKIX public-key SHA-256 `c9a8685a83c8d8584c1469f6f03973943e439f4aa2485468ffcda5a5db8c5578` at `internal/update/release-signing-key.ed25519.pem`, no bypass or PGP fallback) + archive SHA-256. |
| Homebrew | Formula SHA-256 (does not check detached signatures). |
| Manual tarball or `canary.mcpb` | None automatic (`.mcpb` is not code-signed unless `mcpb verify` passes); verify manually below. |

Manual PGP verification (substitute `canary.mcpb` for the tarball when checking
the Claude Desktop extension, and `sha256sum` for `shasum -a 256` on Linux):

```sh
curl -fsSL https://github.com/osauer.gpg | gpg --import
gpg --fingerprint D98426D48FED85EFA33904694D922A4F922B7D7D

VERSION=vX.Y.Z
PLAT=darwin-arm64
BASE=https://github.com/osauer/canary/releases/download/$VERSION
curl -fLO $BASE/canary-$VERSION-$PLAT.tar.gz
curl -fLO $BASE/SHA256SUMS
curl -fLO $BASE/SHA256SUMS.asc

gpg --verify SHA256SUMS.asc SHA256SUMS
shasum -a 256 -c SHA256SUMS --ignore-missing
```

Abort unless the fingerprint reads
`D984 26D4 8FED 85EF A339  0469 4D92 2A4F 922B 7D7D` (also checked into
`internal/update/release-signing-key.asc`), `gpg --verify` reports a good
signature, and the SHA-256 check prints `OK`.

## Version numbers

One [Semantic Versioning](https://semver.org/spec/v2.0.0.html) tag versions all
binaries, bundles, plugins, CLI/MCP contracts and Go module releases
(`github.com/osauer/canary/v3` from `v3.38.0`, `/v4` for v4.x, `/v5` from
`v5.0.0`; `/v2` ended at `v2.8.5`). `canary version` prints version, commit,
build timestamp, Go runtime and `Trust` stamp.

## Moving from v4 to v5

CLI commands, flags, MCP tool names, config and policy files carry over in
place ([Updating](../start/updating.md#moving-to-a-new-major-version)); v5.1.0+
performs a one-way `daemon.db` upgrade on first start. Script and MCP contract
changes:

- Omitted IBKR account amounts in `canary account --json` and `canary_account`
  now emit `null` instead of `0` (confirmed zeros stay `0`).
- `--json` failures write structured JSON on `stderr` across all commands
  except `canary app` (exit `1` runtime, `2` usage;
  [Failures with `--json`](cli.md#failures-with---json)).
- MCP tools reject undocumented arguments (preventing typos like a misspelt
  `review_only` from staging).
- Rejected order modifications transition working orders to
  `unknown_reconcile_required` rather than `rejected` until IBKR confirms state.
- `canary order tws-modify` enforces `order_risk_limit` whenever an edit raises
  remaining notional.
- Direct HTTP scripts calling local `canary app` control routes must address
  `localhost` or an IP literal rather than the machine hostname.

### Go programs (`v4` -> `v5`)

Upgrade the binary first so the daemon matches `canary version`, then rewrite
module imports from `/v4` to `/v5`:

```sh
git ls-files -z '*.go' | xargs -0 perl -pi -e 's{github\.com/osauer/canary/v4/}{github.com/osauer/canary/v5/}g'
go get github.com/osauer/canary/v5@v5.0.0
go mod tidy
```

| Package | v4 declaration | v5 replacement |
| --- | --- | --- |
| `pkg/ibkr` | `ConnectorConfig.ServiceName`, `RateLimitedRequest`, `Connection.SetSystemNoticeHandler*` | Removed (no-op or internal-only). |
| `pkg/ibkr/twssim` | `LiveAPIPorts` slice var | `LiveAPIPorts()` returning a defensive copy. |
| `pkg/ibkr/twssim`, `pkg/futu/futusim` | `Start(testing.TB, ...)` | `Start(TestingT, ...)` (`*testing.T` and `*testing.B` still satisfy it). |
| `pkg/futu` | `Limits`, `SubscriptionQuotaTiers` vars; `EncodeFrame(Frame) []byte`; string bounds on `HistoryOrders`/`HistoryFills` | `DefaultLimits()`, `SubscriptionQuotaTiers()` copy funcs; `EncodeFrame(Frame) ([]byte, error)`; `time.Time` bounds. |

Runtime behaviour changes: `PaperOrderGate` now verifies that every account on
the connected login is a `DU*` paper account including the gate's target;
`canary.Error` adds `Reason` and `Blockers` alongside `CodeTradingDisabled`;
and refused history/contract/calendar calls unwrap `*ibkr.BrokerError` (or
`ibkr.ErrSessionChanged` on disconnect).

## Moving a Go program from v3 to v4

v4.0.0 requires Go 1.27.5+, moves the module to `github.com/osauer/canary/v4`,
and relocates the root daemon client to `pkg/canary` (declaring type aliases
over `pkg/canaryrpc`, so code compiles unchanged while `%T` prints
`canaryrpc.*`). It also replaces unimportable simulator types
(`twssim.CalendarMarkets` -> `map[string]string`; `futusim` `ProgramStatus` and
`GatewayEvent` own types) and moves repository-only `cmd/{opend-sim,wire-assert}`,
`scripts/*` and `web/app` packages under `internal/`:

| v3 import | v4 import |
| --- | --- |
| `github.com/osauer/canary/v3` | `github.com/osauer/canary/v4/pkg/canary` |
| `github.com/osauer/canary/v3/canarytest` (`/policyfile`) | `github.com/osauer/canary/v4/pkg/canarytest` (`/policyfile`) |
| `github.com/osauer/canary/v3/{cmd/canary,cmd/canary-sim,pkg/futu,pkg/futu/futusim,pkg/ibkr,pkg/ibkr/twssim}` | `github.com/osauer/canary/v4/{...}` (same subpath) |

Upgrade the installed `canary` binary first, stage new `.go` files in Git, run
the import rewriter, then inspect `git grep -n 'osauer/canary/v3'` for
Makefiles, Dockerfiles, `go.mod` `replace` lines or literal module strings:

```sh
git ls-files -z '*.go' | xargs -0 -r perl -pi -e 's{github\.com/osauer/canary/v3/canarytest/policyfile\b}{github.com/osauer/canary/v4/pkg/canarytest/policyfile}g; s{github\.com/osauer/canary/v3/canarytest\b}{github.com/osauer/canary/v4/pkg/canarytest}g; $i = 1 if m{^import\s*\(\s*(?://.*|/\*.*)?$}; $i = 0 if /^\)/; s{^(\s*(?:import\s*\(?\s*)?(?:[\w.]+\s+)?)(["`])github\.com/osauer/canary/v3\2(?=\s*\)?\s*(?://.*|/\*.*)?$)}{$1$2github.com/osauer/canary/v4/pkg/canary$2} if $i || /^\s*import\b/; s{github\.com/osauer/canary/v3/}{github.com/osauer/canary/v4/}g; $i = 0 if eof'
go get github.com/osauer/canary/v4@v4.0.0
go mod tidy
```

## Upgrade milestones across v3

Review [CHANGELOG.md](https://github.com/osauer/canary/blob/main/CHANGELOG.md),
`canary policy ensure --dry-run` and `canary policy check` when crossing older
releases:

| Crossing | Automatic behaviour change |
|---|---|
| [v3.18.1](https://github.com/osauer/canary/releases/tag/v3.18.1) | Fixed order cap becomes net-liquidation-value (NLV) scaled `[floor, ceiling]`; existing sweeps gain `bills_exempt_from_trading_max_notional = true`. |
| [v3.22.0](https://github.com/osauer/canary/releases/tag/v3.22.0) | Daily option-chain recorder enables by default (`canary settings set chains.recorder.enabled=false` disables). |
| [v3.25.0](https://github.com/osauer/canary/releases/tag/v3.25.0) | Strategies with `stage = "live"` execute live and block manual buys of their fund. |
| [v3.26.3](https://github.com/osauer/canary/releases/tag/v3.26.3) | From `<= v3.26.2` with spaces in app paths or custom `HOME`/XDG: run `canary update --no-restart`, then `canary restart`. |
| [v3.28.0](https://github.com/osauer/canary/releases/tag/v3.28.0) | Active `[mandate]` tables enforce `option_name_act_pct` (seeded at `15`) on option buys. |
| [v3.34.0](https://github.com/osauer/canary/releases/tag/v3.34.0) | Pre-authorised buckets pause until a paired-device standing authority is signed. |

## Which versions are supported

`v5` is the active release line; `v4`, `v3` and `v2` receive safety, security,
data-loss and broker-compatibility backports (`canary update` stays within your
installed major line; [Updating](../start/updating.md#moving-to-a-new-major-version)).

## Reporting a security problem

Report vulnerabilities privately via
[GitHub Private Vulnerability Reporting](https://github.com/osauer/canary/security/advisories/new),
never in public issues ([SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md)
lists scope, response targets and non-GitHub contact options).
