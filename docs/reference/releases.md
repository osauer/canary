# Releases and support

Updated: 2026-12-30 09:34 CET

Every release publishes two binaries per platform under two names. One reads.
The other can send orders to your broker. The difference is compiled in, not
configured, so the filename you download decides it. This page says what a
release contains, how to check a download is genuine, and which versions get
fixes. [Updating](../start/updating.md) covers installing a new version.

## What a release publishes

Assets hang off each tag on the [releases page](https://github.com/osauer/canary/releases).

| Asset | What it is |
|---|---|
| `canary-vX.Y.Z-<os>-<arch>.tar.gz` | Standard read-only build, one per platform. |
| `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz` | Broker-write capable build, same platforms. |
| `canary-vX.Y.Z.mcpb` | Claude Desktop MCP Bundle for that version. |
| `canary.mcpb` | The same bundle bytes under a stable latest-download name. |
| `SHA256SUMS` | One SHA-256 line for every tarball and bundle above. |
| `SHA256SUMS.asc` | PGP detached signature over `SHA256SUMS`. |
| `SHA256SUMS.ed25519` | Compact Ed25519 signature over `SHA256SUMS` for current updaters. |

The platforms are `darwin-arm64`, `darwin-amd64`, `linux-amd64` and
`linux-arm64`. There is no Windows build, because the daemon uses `setsid`,
`flock` and AF_UNIX sockets. WSL works.

A standard tarball holds the `canary` binary, `LICENSE` and `README.md`, and
`install.sh` rejects an archive containing anything else. A trading tarball
adds `TRADING-WARNING.md`, which links to the security policy and the order
guide at that exact tag.

[Packaging and distribution](../internals/packaging.md) describes the bundle
and plugin formats.

## The standard build and the trading build

**Standard build.** Broker-write handlers are not compiled in. Order, proposal
and opportunity reads work, and so do previews: a preview runs the broker
WhatIf, which creates no order, and mints a token this build cannot submit.
Every action that would place, change, cancel or exercise an order is refused
before anything is sent.

**Trading build.** This binary can place, modify, cancel or exercise the
orders listed in [Gated orders](../operate/orders.md), each after its checks
pass. Trading builds are experimental and provided as-is. [Gated orders and the trading build](../operate/orders.md) has the
configuration and the gates in full.

The MCP server has no tool that previews for submission or sends an order in
either build. Both builds can stage an order in TWS for you to transmit
there ([Staged orders](../operate/orders.md#staged-orders)).

`canary settings show` prints a `Build` row reading `stable` or
`experimental-trading`.

The normal install paths land on the standard build:

- `install.sh` downloads `canary-<version>-<platform>.tar.gz` and nothing else.
- `canary update` matches that exact filename, so it cannot install a trading
  build over your binary.
- The MCP Bundles are assembled from the standard tarballs' binaries.
- `go install github.com/osauer/canary/v5/cmd/canary@latest` builds an
  unsigned, unstamped standard build from source, without the trading
  capability.

## Verifying a download

A checksum is a short code computed from a file; change the file and the code
changes. The signatures are on `SHA256SUMS`, the list of checksums, not on each
file, and show that the list came from the holder of Canary's signing key.
The list covers every archive, standard and trading, and both `.mcpb` names, so
a file whose SHA-256 matches a line of the signed list is the one that was
released.

| How you install | What is checked for you |
|---|---|
| `install.sh` | The PGP signature on `SHA256SUMS`, then the archive's SHA-256. |
| `canary update`, current versions | The Ed25519 signature on `SHA256SUMS`, then the archive's SHA-256. It never falls back to PGP; there is no override flag. |
| `npx -y @osauer/canary-mcp` | The Ed25519 signature on `SHA256SUMS`, then the archive's SHA-256. |
| Homebrew | The archive's SHA-256, as written in the formula. Homebrew does not check the signature. |
| `canary.mcpb`, or an archive you download | Nothing by Canary. Check it by hand, as below. |

The PGP path is the simplest check by hand. The commands check an archive; for
the Claude Desktop extension, download `canary.mcpb` in its place, from the
same release.

```sh
# 1. Import the signing key and print its fingerprint.
curl -fsSL https://github.com/osauer.gpg | gpg --import
gpg --fingerprint D98426D48FED85EFA33904694D922A4F922B7D7D

# 2. Download the tarball for your platform and both checksum files.
VERSION=vX.Y.Z
PLAT=darwin-arm64
BASE=https://github.com/osauer/canary/releases/download/$VERSION
curl -fLO $BASE/canary-$VERSION-$PLAT.tar.gz
curl -fLO $BASE/SHA256SUMS
curl -fLO $BASE/SHA256SUMS.asc

# 3. Verify the signature over SHA256SUMS, then the tarball's hash against it.
gpg --verify SHA256SUMS.asc SHA256SUMS
shasum -a 256 -c SHA256SUMS --ignore-missing
```

The fingerprint must read `D984 26D4 8FED 85EF A339  0469 4D92 2A4F 922B 7D7D`.
If it does not, you have the wrong key; stop. The key is also in the
repository at `internal/update/release-signing-key.asc`. On Linux, use
`sha256sum` in place of `shasum -a 256`. The `gpg --verify` command must
report a good signature and the hash check must print `OK`. If either fails,
the release is corrupted or tampered with.

### Release-signing keys

The PGP key has the fingerprint above. The updater embeds a separate
compact-signature key at `internal/update/release-signing-key.ed25519.pem`;
its PKIX public-key SHA-256 is
`c9a8685a83c8d8584c1469f6f03973943e439f4aa2485468ffcda5a5db8c5578`. A binary
checks the next release against the key it carries. Release assets keep both
signatures, so an older binary that carries the PGP key can still update.

The signatures defend against an attacker who takes over the GitHub account
and swaps the tarball and `SHA256SUMS` together. They do not defend against
theft of a signing private key, or against a compromised dependency at build
time.

The `.mcpb` file itself is not code-signed. It carries no signature that names
its maker, and a Claude Desktop set up to require signed extensions rejects it.
Check it against the signed list, as above, unless
`mcpb verify canary-vX.Y.Z.mcpb` succeeds. The
[security policy](https://github.com/osauer/canary/blob/main/SECURITY.md#release-integrity-v100) has the full
statement and the key rotation rule.

## Version numbers

Releases follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

- **Patch** (`v3.34.0` to `v3.34.1`): fixes and internal changes.
- **Minor** (`v3.33.1` to `v3.34.0`): new commands, tools or fields, backward
  compatible.
- **Major**: a breaking change to a published contract.

One number versions the binaries, the MCP Bundle, the plugin, the app,
the CLI and the MCP surface. From v3.38.0 it is also the version of the Go
module: `github.com/osauer/canary/v3` for every v3 release from v3.38.0,
`github.com/osauer/canary/v4` for every v4 release and
`github.com/osauer/canary/v5` from v5.0.0. The `/v2` module path ends at v2.8.5.

`canary version` prints the version, commit, build date and runtime, and a
`Trust` row saying whether the binary is a stamped release build or compiled
locally.

## Moving from v4 to v5

The installed program moves without changes from you: commands, flags, MCP
tool names, configuration, policy files and stored state keep their names and
places. [Updating](../start/updating.md#moving-to-a-new-major-version) has the
steps. From v5.1.0 the first start upgrades the stored state, and there is no
way back to v4.

These changes can affect a script or an AI assistant:

- **Account amounts can be `null`.** `canary account --json` and the MCP tool
  `canary_account` wrote `0` for an amount IBKR did not send. They now write
  `null`; a real zero is still `0`.
- **Errors under `--json` are JSON.** A command run with `--json` writes a
  failure as one JSON object on stderr, usage errors included; only
  `canary app` still reports failures as text. The exit codes are what they
  were: 1 for a failure, 2 for wrong usage.
  [Failures with `--json`](cli.md#failures-with---json) lists the fields.
- **MCP tools refuse arguments they do not document.** Unknown arguments were
  ignored; a misspelt `review_only` therefore staged the order. The refusal
  names the argument and the accepted ones.

- **A refused change leaves the order open.** Where v4 could show a working
  order as `rejected` after IBKR refused a change to it, v5 shows
  `unknown_reconcile_required` until IBKR reports the order's state.
- **Raising a TWS order is held to your limits.** `canary order tws-modify`
  can now be refused with `order_risk_limit` when the change raises the value
  left to fill.
- **The app's local controls want a local address.** A script that calls the
  app host itself, for example to start a pairing, must address it as
  `localhost` or by IP address, not by the machine's name.

### Go programs

v5.0.0 moves the Go module to `github.com/osauer/canary/v5`. Every package
keeps its place below that path. From the program's module root:

```sh
git ls-files -z '*.go' | xargs -0 perl -pi -e 's{github\.com/osauer/canary/v4/}{github.com/osauer/canary/v5/}g'
go get github.com/osauer/canary/v5@v5.0.0
go mod tidy
```

A daemon can refuse a newer client, so move the installed binary first and
keep the module at the version `canary version` prints.

These declarations changed, and the compiler finds each use:

| Package | v4 | v5 |
| --- | --- | --- |
| `pkg/ibkr` | `ConnectorConfig.ServiceName` | removed; it had no effect |
| `pkg/ibkr` | `RateLimitedRequest`, `Connection.SetSystemNoticeHandler`, `SetSystemNoticeHandlerAtEpoch`, `SetSystemNoticeHandlerAtEpochWithPostAction` | removed; no other package could use them |
| `pkg/ibkr/twssim` | variable `LiveAPIPorts` | function `LiveAPIPorts()`, which returns a copy |
| `pkg/ibkr/twssim`, `pkg/futu/futusim` | `Start(testing.TB, …)` | `Start(TestingT, …)`; a `*testing.T` or `*testing.B` still fits |
| `pkg/futu` | variables `Limits`, `SubscriptionQuotaTiers` | functions `DefaultLimits()`, `SubscriptionQuotaTiers()`, which return copies |
| `pkg/futu` | `EncodeFrame(Frame) []byte`, which panicked on a body that is too large | `EncodeFrame(Frame) ([]byte, error)` |
| `pkg/futu` | `HistoryOrders` and `HistoryFills` with string times | `time.Time` bounds |

Some behaviour changed without a new declaration:

- **Paper orders need a paper login.** The `pkg/ibkr` methods that take a
  `PaperOrderGate` now also check the accounts the connected login reports.
  They send nothing unless all of them are paper accounts and the gate names
  one of them.
- **Refusals carry a reason.** `canary.Error` has the new fields `Reason` and
  `Blockers`. `CodeTradingDisabled` still marks every refused order; `Reason`
  says why, for example `preview_token_expired`.
- **Broker errors share one form.** `errors.As` with a `*ibkr.BrokerError`
  reads the code and message of a refused history, contract-details or
  calendar request. `ibkr.ErrSessionChanged` marks a request whose broker
  session ended before it finished.

## Moving a Go program from v3 to v4

v4.0.0 moves the Go module to `github.com/osauer/canary/v4` and the daemon
client from the module root to `pkg/canary`. It needs Go 1.27.5 or later. A
program that imports Canary changes its import paths; its code keeps
compiling, because every exported name stays in the package it was in.
Four declarations in the two simulators used types from packages a program
could not import, and now use types of their own: `twssim.CalendarMarkets`
returns `map[string]string`, the field `futusim.Options.ProgramStatus` and
`futusim.Server.SetProgramStatus` take a `futusim.ProgramStatus`, and
`futusim.Server.PushGatewayEvent` takes a `futusim.GatewayEvent`. The values
are the same, so code that passes a number, or converts a `CalendarMarkets`
value with `string`, compiles unchanged; code that calls a method of the old
type, such as `String`, does not, and `%v` prints the number where v3 printed
the name.

The client talks to the daemon on the same machine, and a daemon can refuse
a newer client, so move the installed binary first, as
[Updating](../start/updating.md#moving-to-a-new-major-version) describes, and
keep the module version equal to what `canary version` prints there. Then
move the program:

| v3 import path | v4 import path |
| --- | --- |
| `github.com/osauer/canary/v3` | `github.com/osauer/canary/v4/pkg/canary` |
| `github.com/osauer/canary/v3/canarytest` | `github.com/osauer/canary/v4/pkg/canarytest` |
| `github.com/osauer/canary/v3/canarytest/policyfile` | `github.com/osauer/canary/v4/pkg/canarytest/policyfile` |
| `github.com/osauer/canary/v3/cmd/canary` | `github.com/osauer/canary/v4/cmd/canary` |
| `github.com/osauer/canary/v3/cmd/canary-sim` | `github.com/osauer/canary/v4/cmd/canary-sim` |
| `github.com/osauer/canary/v3/pkg/futu` | `github.com/osauer/canary/v4/pkg/futu` |
| `github.com/osauer/canary/v3/pkg/futu/futusim` | `github.com/osauer/canary/v4/pkg/futu/futusim` |
| `github.com/osauer/canary/v3/pkg/ibkr` | `github.com/osauer/canary/v4/pkg/ibkr` |
| `github.com/osauer/canary/v3/pkg/ibkr/twssim` | `github.com/osauer/canary/v4/pkg/ibkr/twssim` |

These packages of the v3 module moved under `internal/` and have no v4
import path (each below `github.com/osauer/canary/v3/`): `cmd/opend-sim`, `cmd/wire-assert`, `scripts/account-data`, `scripts/app-log-audit`, `scripts/check-mcp-server-card`, `scripts/docgen/broker-coverage`, `scripts/docgen/cli-ref`, `scripts/docgen/config-ref`, `scripts/docgen/edge-flex`, `scripts/docgen/mcp-tools`, `scripts/go-doc-audit`, `scripts/log-monitor`, `scripts/refresh-fund-sectors`, `scripts/refresh-spx-members`, `scripts/release-ci-wait`, `scripts/release-registry-server`, `scripts/release-sign-ed25519`, `scripts/store-compat`, `web/app`.

To rewrite a program's imports, run this from its module root, then build
it and run its tests. The command rewrites every import path under
`github.com/osauer/canary/v3/` wherever it appears in a Go file, comments
and strings included, to the path this table gives it, or, for the packages
above, to a v4 path that does not exist. It rewrites the bare
`github.com/osauer/canary/v3` only in import lines.

```sh
git ls-files -z '*.go' | xargs -0 -r perl -pi -e 's{github\.com/osauer/canary/v3/canarytest/policyfile\b}{github.com/osauer/canary/v4/pkg/canarytest/policyfile}g; s{github\.com/osauer/canary/v3/canarytest\b}{github.com/osauer/canary/v4/pkg/canarytest}g; $i = 1 if m{^import\s*\(\s*(?://.*|/\*.*)?$}; $i = 0 if /^\)/; s{^(\s*(?:import\s*\(?\s*)?(?:[\w.]+\s+)?)(["`])github\.com/osauer/canary/v3\2(?=\s*\)?\s*(?://.*|/\*.*)?$)}{$1$2github.com/osauer/canary/v4/pkg/canary$2} if $i || /^\s*import\b/; s{github\.com/osauer/canary/v3/}{github.com/osauer/canary/v4/}g; $i = 0 if eof'
go get github.com/osauer/canary/v4@v4.0.0
go mod tidy
```

The command needs git, perl, xargs and a POSIX shell (on Windows, Git Bash
or WSL), and rewrites only the Go files Git tracks, so add new files first. Afterwards
`git grep -n 'osauer/canary/v3'` should list only the strings you mean to
keep; an import it still lists was written in a form the command does not
know, and Go would otherwise build the program against both versions. Change any
other v3 path by hand: a `go install` line in a Makefile, a CI job, a
Dockerfile or a script, a `replace` in `go.mod`, and a string in Go code that
names the module itself, such as an argument to `go list -m` or a pattern
that matches the `go.mod` line, which the command leaves as it is. A program
or script that built or imported one of the packages that moved under
`internal/` no longer does: they were this repository's own tools, and v4 has
no package in their place.

To build the binary from source:
`go install github.com/osauer/canary/v4/cmd/canary@v4.0.0`.

One difference shows at run time. The client's request and result types, and
the types they are built from, are declared in
`github.com/osauer/canary/v4/pkg/canaryrpc`. `pkg/canary` declares a type
alias for each of them that the v3 root package named, so code that writes
`canary.CashPolicySnapshot` compiles unchanged while `%T` and reflection
print `canaryrpc.CashPolicySnapshot` where v3 printed
`rpc.CashPolicySnapshot`. The other types in `pkg/canaryrpc`, such as
`canaryrpc.OrderDraft`, were internal in v3; a program can now name them
there.

Nothing else needs moving: a program need not import `pkg/canaryrpc` or
rename an identifier. For the installed binary, the `canary` commands and
their flags, the MCP tool names, the configuration and policy files and the
daemon's state keep their names and places, and the Claude Code plugin keeps
its path and marketplace.

## Before you upgrade

[CHANGELOG.md](https://github.com/osauer/canary/blob/main/CHANGELOG.md) holds the notes for every version; each
entry opens with a "What's new" summary. Read the entries between your version
and the one you install.

Crossing one of these versions changes what Canary does without a further
step from you:

| Upgrading from before | What changes |
|---|---|
| [3.18.1](https://github.com/osauer/canary/releases/tag/v3.18.1) | The fixed order cap becomes a floor, a share of net liquidation value and a ceiling, so the cap in force can rise. An existing cash sweep gains `bills_exempt_from_trading_max_notional = true`, which lets a bill order exceed the order cap up to the sweep's own cap. |
| [3.22.0](https://github.com/osauer/canary/releases/tag/v3.22.0) | The daily option-chain recorder runs without a switch. `canary settings set chains.recorder.enabled=false` stops it. |
| [3.25.0](https://github.com/osauer/canary/releases/tag/v3.25.0) | A strategy entry written `stage = "live"` runs live, and a buy by hand of its fund is refused while it is. |
| [3.26.3](https://github.com/osauer/canary/releases/tag/v3.26.3) | From 3.26.2 or earlier, with spaces in the app's paths or separate HOME or XDG profiles: run `canary update --no-restart`, then the newly installed `canary restart` from the original profile. |
| [3.28.0](https://github.com/osauer/canary/releases/tag/v3.28.0) | Once the risk policy has a `[mandate]` table, an option buy that takes the premium at risk on one underlying past `option_name_act_pct` (written as 15) is refused. |
| [3.34.0](https://github.com/osauer/canary/releases/tag/v3.34.0) | Pre-authorised buckets you listed stop sending until a standing authority is confirmed on a paired device. |

A new version can migrate your policy files at its daemon's first start.
`canary policy ensure --dry-run` previews what the daemon migrates at its next
start and writes nothing, and `canary policy check` reads the result against
the account afterwards.

## Which versions are supported

v5 is the current line. v4, v3 and v2 receive safety, security, data-loss and
broker-compatibility fixes. `canary update` selects the newest stable release
on the installed major version and never moves an install to a newer major
version; [Updating](../start/updating.md#moving-to-a-new-major-version)
describes that move.

## Reporting a security problem

Report privately through
[GitHub Private Vulnerability Reporting](https://github.com/osauer/canary/security/advisories/new),
never in a public issue. The [security policy](https://github.com/osauer/canary/blob/main/SECURITY.md) has the
scope, the response times and the route for reporters without a GitHub
account.
