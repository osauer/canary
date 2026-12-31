# Troubleshooting

Updated: 2026-12-15 13:05 CET

Start with `canary status` (`READY`, `STARTING`, `ATTENTION` or `OFFLINE`; when
offline, `Last attempt` quotes one of the errors below) and `canary data health`
for missing or stale sources.

## The `Gateway setup` row says a setting differs

After connecting, Canary reads Interactive Brokers (IBKR) Trader Workstation
(TWS) or IB Gateway API settings once and names any setting that differs from
expectations. Canary
never alters broker settings; update them under Global Configuration -> API ->
Settings (`Configure -> Settings -> API -> Settings` in IB Gateway), then verify
with `canary status --details`:

- `Read-Only API`: off when `[trading].mode` is `paper` or `live`, and off in
  TWS to [stage drafts](../operate/orders.md#staged-orders).
- `Master API client ID`: equal to Canary's client ID so fills from manual TWS
  or other API orders are delivered.
- `Download open orders on connection`: on.
- `Reject messages above maximum allowed message rate`: off.
- `Allow connections from localhost only`: on (or include `127.0.0.1` in
  Trusted IPs) so reconnects need no confirmation click.
- `Include market data in API log file`: off.
- Lock and Exit: `Auto restart` rather than `Auto log off`.

`not read yet` prints its reason; unreported settings are not flagged.

## The gateway connects, but reconciliation or Edge is empty

Socket data and Activity Flex statements are independent. Complete
[Set up broker reporting](reporting.md) and follow `canary reporting status`
(never place trades or move cash solely to populate an empty statement section).

## Every command prints a hint pointing at `canary status`

The daemon is up while the broker session behind it is `STARTING` (wait a few
seconds) or `OFFLINE` (inspect `Last attempt` against the next three errors).

## `no IBKR listener found on 127.0.0.1 ports [4001 4002 7496 7497]`

No listener answered on the default ports: start IB Gateway or TWS (Canary
reconnects automatically), finish two-factor login and dismiss modal dialogs,
enable `Enable ActiveX and Socket Clients` in TWS, or pin a non-standard
`[gateway]` `host` / `port` in `~/.config/ibkr/config.toml`.

## `accepts connections on 127.0.0.1:4001 and resets them before the API handshake`

The TCP port accepted and dropped the connection: finish any pending login,
two-factor or existing-session dialog; clear any incoming-connection prompt in
TWS/Gateway; ensure Trusted IPs allows `127.0.0.1`; verify `Enable ActiveX and
Socket Clients` in TWS; and check macOS/OS firewall rules.

## `not responding to TWS handshake within 12s`

The TCP socket opened without an API greeting: enable `Enable ActiveX and
Socket Clients`, allow `127.0.0.1` in Trusted IPs, and complete login. If the
message reads `none of N discovered endpoint(s) completed TWS handshake`, quit
stale extra Gateway or TWS windows.

## `daemon socket did not appear within …` or `daemon pid N exited during startup`

Startup integrity verification scales with `daemon.db` size. Inspect
`~/.local/state/ibkr/ibkr-daemon.log` (the CLI error quotes its last line):
- If a stuck process `holds` the lock `but never opened the socket`, run the
  printed `kill` command.
- If a `start:` line names `daemon authority`, `daemon.db` or the preview key,
  a startup integrity check halted intentionally; follow
  [Recover from a failed startup check](../internals/storage.md#recover-from-a-failed-startup-check).

## The daemon stops at start with a config error

Errors naming `[gateway]` pins (`host`, `port`, `account`, `client_id`, `tls`)
or `[trading].mode` halt startup so Canary never acts on an ambiguous broker
target. Errors in other TOML sections degrade only that subsystem to defaults
(`config:degraded` in `canary status`; pre-authorised orders pause if
`[trading]`, `[auto_trade]` or `[rulebook]` is degraded). Fix
`~/.config/ibkr/config.toml` and run `canary restart`.

## A second daemon will not start

Expected: one daemon runs per socket (`Another daemon is already running`). Use
`canary restart` to replace a running daemon.

## `daemon authoritative storage reported lost_write; broker writes are blocked`

Canary detected a commit mismatch (`lost_write`) or external SQLite access
(`outside_opener`) and latched broker writes closed while keeping reads up
(`ATTENTION` in `canary status`):
1. Manage open broker orders directly in TWS or IB Gateway meanwhile.
2. Close any external viewer or script touching `daemon.db`.
3. Wait until `ibkr-daemon.log` records the forensic snapshot path under
   `~/.local/state/ibkr/damaged/` before restarting.
4. Run `canary restart` and `canary status`, and delete the `damaged/` copy
   once no longer needed (it contains account data).

## `database is locked` when another program opens `daemon.db`

Expected: the running daemon holds an exclusive lock on `daemon.db`. Query via
`canary <cmd> --json`, or stop the daemon first (`canary stop --daemon`) and
run `canary restart` afterwards.

## `CLI version X does not match daemon version Y`, or `bad_request` with `unknown field`

Run `canary restart` so the daemon matches the upgraded binary, and update any
Model Context Protocol (MCP) host or Claude Code plugin. In custom scripts, fix the named unknown JSON
field.

## Quotes say `delayed`, `frozen` or `delayed-frozen`

| Value | Meaning |
| --- | --- |
| `live` | Real-time streaming under an active IBKR market-data subscription. |
| `delayed` | 15-20 minute delayed feed (no live subscription, or competing live session). |
| `frozen` | Market closed; last recorded live quote. |
| `delayed-frozen` | Market closed without live subscription; prior close. |

Add missing subscriptions in IBKR Client Portal ([Market data](../understand/market-data.md)).

## A held name stopped updating after an overnight gateway reset

IBKR's nightly reset can transiently return `no security definition`, causing
Canary to suppress polling for symbols queried during that window. Run
`canary restart` to clear it.

## Breadth or gamma reads `cold` or `computing`

Both indicate normal lifecycle progress rather than errors: initial S&P 500
breadth takes roughly 75 minutes under IBKR history pacing, and dealer gamma
refreshes only during regular US options hours (`15m delayed` without live
SPX/SPY option subscriptions).

## Claude Desktop does not list the tools

Quit Claude Desktop with Command-Q and reopen it, re-run
`canary setup claude-desktop` on macOS (checks valid JSON and backs up
`~/Library/Application Support/Claude/claude_desktop_config.json`), and check
`~/Library/Logs/Claude/mcp-server-canary.log`. Note that `canary.mcpb` bundles
its own static binary ([Updating](updating.md), [Connect an MCP host](hosts.md)).

## Canary keeps the disk or the processor busy while nothing happens

`canary status --details` prints `Saved to disk` counts over 24 hours and 7
days (including writes while `US closed`) alongside orders, fills and statement
fetches. On macOS, an amber `Disk writes` row appears in `canary status` for 24
hours if macOS logged an excessive-disk-writes report. Each startup and 24-hour
interval also logs a structured summary (`event=worklist.daily`):

```text
time=2026-01-15T08:00:00.000+01:00 level=INFO msg="saved to disk, daily summary" event=worklist.daily window_hours=24 saves=5604 saves_us_closed=4271 est_bytes=534773760 orders_sent=1 fills=2 cpu_pct=4.6 database_bytes=629145600 top=type_a:3312,type_b:1776,type_c:432
```

For CPU or memory spikes, run `canary profile cpu` (30-second sample) or
`canary profile heap`; each writes an account-data-free pprof file under
`~/.local/state/ibkr/profiles/` and prints the `go tool pprof` command.

## Report a bug with `canary feedback`

Generate a redacted diagnostic report and pre-filled GitHub issue link:

```sh
canary feedback --surface cli --error "the message you saw"
```

`--surface` accepts `cli`, `mcp`, `app` or `install`, generating a redacted
diagnostic block (stripping account IDs, balances, holdings, order refs,
hostnames, usernames and home paths) and a pre-filled GitHub issue URL; nothing
is transmitted until you submit on GitHub. Errors ending with
``run `canary feedback` `` indicate a Canary bug. Send broker-sensitive details
via [private feedback](https://osauer.dev/canary/feedback/#private).

## Diagnostic files

- `~/.local/state/ibkr/ibkr-daemon.log`: daemon connection and error log (contains account data; read [SECURITY.md](https://github.com/osauer/canary/blob/main/SECURITY.md) before sharing).
- `~/Library/Logs/Claude/mcp-server-canary.log`: Claude Desktop stdio server log on macOS.
- `~/.local/state/ibkr/work-readings.jsonl` and `profiles/`: 8-day hourly write counters and the 8 newest pprof captures.
