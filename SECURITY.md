# Security policy

## Reporting a vulnerability

Report security issues privately, not in a public GitHub issue.

Open a draft advisory via GitHub Private Vulnerability Reporting at
<https://github.com/osauer/canary/security/advisories/new>. Plain English is
fine; a proof-of-concept is appreciated but not required. GitHub will email
the maintainer privately and let you correspond in the advisory thread
without exposing details until the fix ships.

No GitHub account? Open a regular issue titled `security: request private
channel` (no details), and the maintainer will reply with a one-time
reporting address.

## Response

- Acknowledged within 7 days.
- Investigated and triaged within 30 days for most reports.
- Verified issues get a patched release before the advisory is made public. You will be credited in the advisory and in `CHANGELOG.md` under `### Security`, unless you prefer to stay anonymous.

Canary is a private project, not a funded program. Responses are best-effort, and reports are taken seriously.

## Supported versions

v5 is the current line and receives every fix. v4, v3 and v2 receive safety,
security, data-loss and broker-compatibility fixes; v2 maintenance releases
are cut from `release/2.x`, and every applicable fix is forward-ported to
`main`. The [release policy](docs/reference/releases.md#which-versions-are-supported)
states which lines are supported and how `canary update` stays on yours.

## Scope

**In scope:** the daemon, CLI, stdio MCP server, Claude Code plugin, the `pkg/ibkr` wire-protocol implementation, the install script, and the published release artifacts in this repository.

**Out of scope:** vulnerabilities in Interactive Brokers' TWS / IB Gateway software (please report those directly to IBKR), vulnerabilities in upstream Go modules (please notify the upstream maintainer; this project will re-release after the fix lands), and denial-of-service against the local daemon by a user who already has shell access on the same machine (the daemon is intended for single-user local use).

## Threat model

`canary` standard builds cannot send an order to the market. The order write
path is compiled only into the separate trading build; in a standard build the daemon
refuses every place, modify, cancel, exercise or submit request before anything
is sent. The standard build does serve previews: `canary order preview`, once
`[trading].mode` is paper or live, asks the gateway for a what-if evaluation,
which IBKR answers without creating an order, and journals the preview
locally; it and the proposal and opportunity previews mint tokens that only a
trading build can submit. MCP has no tool that mints a token a
trading build can submit, and no execution tool, in either build (see
[README, Safety](README.md#safety)).

Every build can stage an order: the daemon writes one reviewed limit day order for a stock, an ETF or a
single option contract (a call or a put) to TWS with
the transmit flag off, where it waits as an untransmitted line until a person
presses Transmit or deletes it in TWS. This is the only write to the broker a
standard build makes. It is reachable from the CLI (`canary staging order`)
and from two MCP tools, `canary_staging_order` and `canary_staging` (status,
on, off), so an assistant misled by text it has read can stage orders and
switch staging off, or back on after its own off. What bounds it:

- Staging that a person switched off in a terminal (`canary staging off`)
  stays off: the MCP switch refuses to turn it back on, and only
  `canary staging on` in a terminal does.

- The sender used for staging cannot encode a transmitting or what-if frame,
  and a second check refuses any frame that carries either field before it is
  written.
- A staging review mints a token of its own scope. No placing path accepts
  it, and a placing token cannot stage.
- The review is the one an order preview runs: account and route pins, the
  `[order_limits]` cap, the mandate gate, the broker's what-if evaluation.
  The freeze refuses staging.
- `[order_limits].max_staged_waiting` and `max_staged_per_day` in
  `risk-policy.toml` cap how many orders wait untransmitted and how many are
  staged, each within 24 hours. Canary writes 5 and 20. No MCP tool changes
  them.
- Staging is tied to one account: the one in `config.toml`, or else the one
  TWS was logged in to when the first order was staged. It is refused
  through IB Gateway and OpenD. While
  TWS is logged in to another account, staging is refused. Only a person at
  a terminal moves the tie (`canary staging on`); the MCP switch cannot.
- An order that sells an option the account does not hold (a sell to open)
  is refused unless the user's own policy turns on
  `allow_option_sell_to_open` (`[order_limits]` in `risk-policy.toml`).
- One order per underlying waits at a time: a stock order and an option on
  the same name count as one. An order that waits is not yet
  in the broker's reports, so a second review could not count it; a second
  order on the same underlying is refused until the first is transmitted or
  the person clears it (`canary staging clear`, terminal only).
- Staging needs TWS's `Read-Only API` setting off, and Canary refuses to
  stage while TWS reports it on. That setting is TWS's own block on every
  API order; with it off, any local program that can reach the TWS API port
  can send orders, whether or not Canary is installed.

Limits: TWS does not report an untransmitted order to the API. Canary
hears that one was deleted only while the connection that staged it is
still up, and cannot remove one itself. The person at TWS
is the control: read each staged line before pressing Transmit. Canary's
order views do not show a staged order while it waits; `canary staging`
does. Once a person transmits it, `canary staging` follows it to its fill.
A waiting line stops counting against the caps 24 hours after it was
staged, but stays in TWS until a person transmits or deletes it. Staging a
stock or ETF order and a single option contract has been driven on a paper
account and in the simulator. Nothing has been staged on a live account.

One further MCP tool that does not only read is a launcher, `canary_reporting_setup`. It takes no parameters and opens Canary's ephemeral local browser setup window (`canary setup reporting --web`) so desktop users can connect IBKR Flex reporting without Terminal or pasting secrets into chat. That helper binds strictly to `127.0.0.1` on an ephemeral port, requires a 256-bit one-time launch nonce exchanged for an `HttpOnly; SameSite=Strict` session cookie, rejects non-matching `Host`, `Origin`, or missing `X-Canary-Setup` headers, writes no broker state, and shuts down automatically after activation or 30 minutes idle. The daemon listens only on a Unix-domain
socket in the user's runtime directory, never on a TCP port. It speaks to a
locally-running IB Gateway or TWS over loopback. `canary app`, the server the
paired phone app talks to, is a separate process that runs only if you start it
or install it with `canary setup app`, and it does listen on the network: plain HTTP on every network interface at port 8765 by
default, so that a phone on the same network can reach it. Its data routes
answer only a paired device. Starting a pairing, listing or pruning devices,
reading the app's status and sending a test push need no paired device, so they
answer only on the machine it runs on, and only when asked at `localhost` or
one of its IP addresses, never at another host name. No route that changes
anything accepts a request from another website's page, including one served
from another port of the same machine. Any device on the network can still
reach the port, and the traffic is not encrypted: anyone who can observe that network
can read the account data it carries and reuse a paired session. Run it only on
a network you trust. `canary app --addr
127.0.0.1:8765` (or `CANARY_APP_ADDR`) keeps it to the machine itself, at the
cost that a phone can no longer reach it directly; an app installed with
`canary setup app` takes its address from that setup. The project sends no telemetry
or account data to the maintainer, but configured features do make outbound
requests: in particular, automatic earnings refresh can disclose held ticker
symbols to Nasdaq, and optional remote access carries app traffic through the
configured relay. [PRIVACY.md](PRIVACY.md#network-access) inventories the
destinations, triggers, and disclosed data classes.

Reports that demonstrate a deviation from those properties take priority: a successful place / modify / cancel / trade reaching the gateway from a standard build or an MCP tool, a staged order that transmits without a person pressing Transmit in TWS, a daemon listener on a non-loopback or non-Unix socket, or undocumented or broader-than-documented data egress.

### Agent-origin write gating (trading builds)

Builds with the `trading` tag accept broker writes behind a layered gate
(see `internal-docs/design/agent-origin-gating.md`). Every write request carries an
origin for audit and any origin-specific policy; agent-origin paper and live
writes use the same structural gates as human writes: a submit-eligible
preview token per write, pinned gateway/account/mode checked against the
connected session, a trading-capable build, a writable local journal, broker
WhatIf/eligibility checks where applicable, and the runtime `trading.freeze`
switch.

Limits of this interlock:

- It is a **safety interlock, not a security boundary**. Origin is asserted
  by the calling process; any same-uid process can forge it, call the daemon
  socket directly, or edit the config.
- **Cancel remains freeze-exempt** (refusing a cancel can strand a worse
  position), but note the asymmetry: cancelling a protective stop *removes*
  protection. Cancels journal their origin.
- A paired PWA request carries the `human-paired-device` origin; the daemon
  cannot distinguish a human click from browser automation. Pairing scopes
  user-driven app access, not agent submit authority. Repo agents keep browser
  QA read-only and use the agent-origin gated CLI for an explicitly requested
  write. App writes still require the preview token and server-validated
  account/mode confirmation fields.

### Opt-in daemon protection scheduling

Trading builds also recognize `daemon-preauthorised`, restricted to the running
scheduler's exact proposal grant and a bucket explicitly listed in the active
owner policy. The default list is empty. Agent-origin requests cannot obtain
that grant, and standard binaries still compile out broker submission. The
scheduler retains build, mode/account, freeze, evidence, preview and journal
gates. See [pre-authorised buckets](docs/operate/protection.md#pre-authorised-buckets)
for veto timing and the latched-brake exception.

A recorded daemon alert proves registry publication, not phone delivery, and a
push service accepting a Web Push request proves transport only. A push counts
as **witnessed** only when a paired device returns a receipt for that exact
notice: the app's service worker posts `displayed` after it shows the
notification and `opened` when it is tapped. Receipts reach the app host over
the authenticated `POST /api/push/ack` route, are bound to the session's own
device grant and to a journaled notice, and the host relays the latest receipts
to the daemon, where `canary status` shows them as Phone push. Service
acceptance is never a witness. Like origin, a receipt is evidence, not a
security boundary: a paired session can post one without showing anything, and
a same-uid process can report a proof to the daemon socket directly. The
consuming application's delivery channel remains a separate operational
boundary.

## Release integrity (v1.0.0+)

Every GitHub release from v1.0.0 onward ships signed checksums for the published install assets:

1. `canary-vX.Y.Z-<os>-<arch>.tar.gz` and `canary-trading-vX.Y.Z-<os>-<arch>.tar.gz`: the standard and trading binary tarballs.
2. `canary-vX.Y.Z.mcpb`: the versioned Claude Desktop MCP Bundle, when published.
3. `canary.mcpb`: stable latest-download alias for the same MCP Bundle bytes, when published.
4. `SHA256SUMS`: one line per tarball and MCPB asset with its SHA-256.
5. `SHA256SUMS.asc`: a PGP detached signature over `SHA256SUMS`, produced by the maintainer's release-signing key.
6. `SHA256SUMS.ed25519`: a compact Ed25519 signature over the same bytes, produced by a dedicated key held in macOS Keychain.

`install.sh` and older Canary binaries require the PGP signature. Current `canary update` binaries require the compact signature and never fall back to PGP. Both public keys are pinned locally; neither verifier bootstraps trust from the release download. A release whose required signature cannot be checked is treated as compromised.

The MCP Registry publish metadata for an MCPB release also includes the versioned bundle URL and `fileSha256`. That registry hash is a discovery/install integrity hint; the signed `SHA256SUMS` file remains the release-level trust anchor.

The MCPB container itself is not code-signed. Do not treat the `.mcpb` file as signed unless `mcpb verify canary-vX.Y.Z.mcpb` succeeds. Signed checksums and the MCP Registry hash are the integrity mechanisms for MCPB releases; self-signed bundles are not a trust upgrade.

### Release-signing keys

The PGP identity is published for manual verification and compatibility with older installers:

| | |
|---|---|
| Owner | Oliver Sauer (`oliver.sauer@gmail.com`) |
| Algorithm | Ed25519 |
| Fingerprint | `D984 26D4 8FED 85EF A339  0469 4D92 2A4F 922B 7D7D` |
| Compatibility | embedded in legacy binaries; retained at `internal/update/release-signing-key.asc` for `install.sh` and manual verification |
| Also published at | `https://github.com/osauer.gpg` (served by GitHub) |

The compact updater signature uses a separate raw Ed25519 key:

| | |
|---|---|
| Algorithm | Ed25519 |
| Public-key SHA-256 | `c9a8685a83c8d8584c1469f6f03973943e439f4aa2485468ffcda5a5db8c5578` |
| Embedded at | `internal/update/release-signing-key.ed25519.pem` |
| Private-key storage | macOS login Keychain; never stored in the repository |

### Verifying a release by hand

To verify a downloaded tarball without trusting `canary update`:

```sh
# 1. Get the maintainer's key (one of two equivalent paths).
curl -fsSL https://github.com/osauer.gpg | gpg --import
# or, from a cloned repo at a trusted commit:
gpg --import internal/update/release-signing-key.asc

# 2. Confirm the fingerprint matches the line in this file.
gpg --fingerprint oliver.sauer@gmail.com

# 3. Download the release artefacts for your platform.
VERSION=v1.0.0
PLAT=darwin-arm64
BASE=https://github.com/osauer/canary/releases/download/$VERSION
curl -fLO $BASE/canary-$VERSION-$PLAT.tar.gz
curl -fLO $BASE/SHA256SUMS
curl -fLO $BASE/SHA256SUMS.asc

# 4. Verify the signature over SHA256SUMS, then the tarball SHA.
gpg --verify SHA256SUMS.asc SHA256SUMS
shasum -a 256 -c SHA256SUMS --ignore-missing
```

The first command must report `Good signature` and the second `OK`. Either failing means the release is corrupted or tampered with.

### What this does and doesn't defend against

**Defends against**: a GitHub account compromise that swaps both the tarball and `SHA256SUMS`. The attacker does not have the maintainer's private key, so the `SHA256SUMS.asc` they produce does not verify. Also defends against interception past github.com's TLS.

**Does not defend against**: theft of either signing private key and supply-chain attacks on the Go module graph at build time (separate from release integrity; tracked by `govulncheck` in `make check`).

### Key rotation and revocation

The signing keys are long-lived trust identities. Rotating the compact key requires a transition release that carries the replacement public key before releases switch to it. The PGP revocation certificate is held offline; compromise or rotation of either identity will be announced here.

## Diagnostic data sensitivity

Opt-in environment variables write the raw IBKR wire protocol to disk. They are off by default and only active when explicitly set; none is on the autospawn path. Captured frames include account IDs, contract identifiers (symbol / conid / strike / expiry), order references, P&L numbers, and execution details: anything the gateway sends. Treat the resulting files as account-sensitive.

| Variable | Effect |
|---|---|
| `IBKR_WIRE_INTERCEPTOR=1` | Activates the in-process wire recorder. Frames are mirrored into a per-process ring buffer (in-memory). |
| `IBKR_WIRE_LOG_PATH=/path/to/wire.jsonl` | When set with `IBKR_WIRE_INTERCEPTOR=1`, every frame is also appended to this file as one JSON object per line. The parent directory is created `0700` and the file `0600`. |
| `IBKR_WIRE_RING_SIZE=N` | Bound on the in-memory ring (default 256 frames). |
| `IBKR_PACKET_LOG_TEMPLATE=/path/to/packets.bin` | Independent low-level packet logger writing raw bytes (length-prefixed). Same sensitivity as the wire log; lower-level shape. |

If you share a wire log for debugging, redact the `Symbol`, `ReqID`, and `Fields` columns where they carry account-level data. [Troubleshooting](docs/start/troubleshooting.md) has the user-facing steps; this entry is the security-side warning.
